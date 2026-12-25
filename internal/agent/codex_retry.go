package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"lightremote/internal/executil"
)

// codexTurnError 同时接受 v2 的 error 对象和旧协议的 error 字符串。
type codexTurnError struct {
	Message string
}

func (e *codexTurnError) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if raw[0] == '"' {
		return json.Unmarshal(raw, &e.Message)
	}
	var p struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	e.Message = p.Message
	return nil
}

type codexErrorNotification struct {
	Error        codexTurnError `json:"error"`
	Message      string         `json:"message"`
	WillRetry    *bool          `json:"willRetry"`
	OldWillRetry *bool          `json:"will_retry"`
	TurnID       string         `json:"turnId"`
	OldTurnID    string         `json:"turn_id"`
}

func (p codexErrorNotification) failure() codexTurnError {
	e := p.Error
	e.Message = firstNonEmpty(e.Message, p.Message)
	return e
}

func (p codexErrorNotification) retrying(defaultValue bool) bool {
	if p.WillRetry != nil {
		return *p.WillRetry
	}
	if p.OldWillRetry != nil {
		return *p.OldWillRetry
	}
	return defaultValue
}

// Native 重试只展示进度,保持 turnID/running,不能放行队列或打断计时。
func (d *codexDriver) handleCodexError(raw json.RawMessage, streamWarning bool) {
	var p codexErrorNotification
	if json.Unmarshal(raw, &p) != nil {
		return
	}
	e := p.failure()
	if e.Message == "" {
		e.Message = "Codex 请求失败"
	}
	d.mu.Lock()
	id := firstNonEmpty(p.TurnID, p.OldTurnID)
	if id != "" && id == d.lastFinishedTurn {
		// 旧 task_complete 可能先于 v2 最终错误到达,保留迟到的错误但
		// 不能再发 idle 或改变当前回合状态。
		if !p.retrying(streamWarning) && !d.lastFinishedErrorReported {
			d.emit(Event{Kind: KindError, Payload: &ErrorPayload{Message: truncate(e.Message, 4000)}})
			d.lastFinishedErrorReported = true
		}
		d.mu.Unlock()
		return
	}
	if id != "" && d.turnID != "" && id != d.turnID {
		d.mu.Unlock()
		return
	}
	d.lastTurnError = e
	if p.retrying(streamWarning) {
		d.emit(Event{Kind: KindSystemInfo, Payload: &SystemInfoPayload{Type: "api_error", Status: "retrying", Text: "Codex 正在自动重试", Error: truncate(e.Message, 4000)}})
		d.emit(Event{Kind: KindStatus, Payload: &StatusPayload{State: StatusRunning}})
	} else if !d.lastErrorReported {
		d.emit(Event{Kind: KindError, Payload: &ErrorPayload{Message: truncate(e.Message, 4000)}})
		d.lastErrorReported = true
	}
	d.mu.Unlock()
}

// finishCodexTurn 仅处理真正的回合终态;Codex 内部重试不会走到这里。
// 新旧协议的重复终态只收尾一次,不再额外发消息重试。
func (d *codexDriver) finishCodexTurn(id, status string, e codexTurnError) {
	d.finishMu.Lock()
	defer d.finishMu.Unlock()

	// codex 0.178.0 的 app-server 对部分 Responses 流会报
	// "OutputTextDelta without active item" 并丢掉正文,但仍把 turn 标成
	// completed。没有助手正文且本轮没有执行工具时,用同一 thread 的 exec
	// JSON 入口恢复回答,沿用原会话上下文和权限配置。无工具条件可避免
	// 对已经执行过的操作重复发起请求。
	if status != "failed" && status != "error" {
		d.mu.Lock()
		shouldFallback := !d.turnSawAssistant && !d.turnSawTool && !d.turnFallbackDone
		var threadID, cwd, model, permMode string
		var extraEnv []string
		if shouldFallback {
			d.turnFallbackDone = true
			threadID, cwd, model, permMode = d.threadID, d.cwd, d.model, d.permMode
			extraEnv = append([]string(nil), d.extraEnv...)
		}
		d.mu.Unlock()
		if shouldFallback {
			var text string
			err := d.stopAppServerForExec()
			stopped := err == nil
			if err == nil {
				text, err = codexExecResume(threadID, cwd, model, permMode, extraEnv)
			}
			if stopped {
				if restartErr := d.launchAppServer(threadID); restartErr != nil {
					if err == nil {
						err = fmt.Errorf("重新启动 Codex app-server 失败: %w", restartErr)
					} else {
						err = fmt.Errorf("%v; 重新启动 Codex app-server 失败: %w", err, restartErr)
					}
				}
			}
			d.mu.Lock()
			if err != nil {
				d.turnFallbackError = err.Error()
			} else if text != "" {
				d.turnSawAssistant = true
			}
			d.mu.Unlock()
			if text != "" {
				d.emit(Event{Kind: KindAssistantText, Payload: text})
			}
		}
	}

	d.mu.Lock()
	failed := status == "failed" || status == "error"
	// 某些上游代理会返回不完整的 Responses 流。Codex core 可能已经
	// 把这个协议错误写到 stderr,但仍发一个 completed 终态;没有这层兜底
	// 时用户只会看到“回合完成”,误以为 API 正常工作。
	if !failed && !d.turnSawAssistant && !d.turnSawUserInput {
		failed = true
		e.Message = firstNonEmpty(e.Message, d.turnProtocolError, "Codex 回合完成但没有收到助手正文，当前 API 或模型可能不兼容 Codex Responses 协议")
		if d.turnFallbackError != "" {
			e.Message += "；exec 回退失败：" + d.turnFallbackError
		}
		e.Message = "Codex API 返回格式不兼容: " + e.Message
	}
	if id != "" && id == d.lastFinishedTurn {
		if failed && !d.lastFinishedErrorReported {
			if e.Message == "" {
				e.Message = "codex 回合失败"
			}
			d.emit(Event{Kind: KindError, Payload: &ErrorPayload{Message: truncate(e.Message, 4000)}})
			d.lastFinishedErrorReported = true
		}
		d.mu.Unlock()
		return
	}
	if (id != "" && d.turnID != "" && id != d.turnID) ||
		(id == "" && d.turnID == "" && !d.turnActive) {
		d.mu.Unlock()
		return
	}
	if id == "" {
		id = d.turnID
	}
	if id != "" {
		d.lastFinishedTurn = id
	}
	d.cancelUserInputsLocked(d.threadID, id, nil)
	d.turnID = ""
	d.turnActive = false
	if e.Message == "" {
		e.Message = d.lastTurnError.Message
	}
	if failed && e.Message == "" {
		e.Message = "codex 回合失败"
	}
	if failed && !d.lastErrorReported {
		d.emit(Event{Kind: KindError, Payload: &ErrorPayload{Message: truncate(e.Message, 4000)}})
	}
	d.lastFinishedErrorReported = d.lastErrorReported || failed
	d.lastTurnError = codexTurnError{}
	d.lastErrorReported = false
	d.turnEndLocked()
	d.emit(Event{Kind: KindStatus, Payload: &StatusPayload{State: StatusIdle}})
	d.mu.Unlock()
}

// codexExecResume 通过 Codex CLI 的 JSON 入口接续 app-server thread。
// 仅在 app-server 已确认丢失 Responses 正文时调用,避免正常回合多发请求。
func codexExecResume(threadID, cwd, model, permMode string, extraEnv []string) (string, error) {
	if threadID == "" {
		return "", fmt.Errorf("缺少 Codex thread id")
	}
	bin, err := codexBin()
	if err != nil {
		return "", err
	}
	recoveryPrompt := "请重新回答刚才的用户请求，只输出最终答案。"
	args := []string{"exec", "--json", "--skip-git-repo-check", "-C", cwd, "-s", codexSandboxMode(permMode)}
	if model != "" {
		args = append(args, "-m", model)
	}
	args = append(args, "resume", threadID, recoveryPrompt)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), extraEnv...)
	if err := executil.Prepare(cmd); err != nil {
		return "", fmt.Errorf("准备 Codex CLI 回退失败: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("启动 Codex CLI 回退失败: %w", err)
	}
	var messages []string
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 4096), 8*1024*1024)
	for scanner.Scan() {
		var event struct {
			Type string `json:"type"`
			Item struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
		}
		if json.Unmarshal(scanner.Bytes(), &event) == nil && event.Type == "item.completed" && event.Item.Type == "agent_message" && strings.TrimSpace(event.Item.Text) != "" {
			messages = append(messages, event.Item.Text)
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return "", fmt.Errorf("Codex CLI 回退超时")
	}
	if scanErr != nil {
		return "", fmt.Errorf("读取 Codex CLI 回退结果失败: %w", scanErr)
	}
	if waitErr != nil {
		return "", fmt.Errorf("Codex CLI 回退失败: %s", truncate(strings.TrimSpace(stderr.String()), 1000))
	}
	if len(messages) == 0 {
		return "", fmt.Errorf("Codex CLI 回退没有返回助手正文")
	}
	return strings.Join(messages, "\n"), nil
}
