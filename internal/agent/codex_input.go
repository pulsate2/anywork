package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// codexUserInput 保留服务端请求的上下文。异步提问不占用读取循环或等待 goroutine。
type codexUserInput struct {
	id        json.RawMessage
	threadID  string
	turnID    string
	questions []AskQuestion
}

// handleUserInput 与 stdout 通知顺序执行,注册后立即返回。
func (d *codexDriver) handleUserInput(msg *jsonrpcLine) {
	var p struct {
		ThreadID  string `json:"threadId"`
		TurnID    string `json:"turnId"`
		ItemID    string `json:"itemId"`
		Blocking  *bool  `json:"isBlocking"`
		Questions []struct {
			ID          string      `json:"id"`
			Header      string      `json:"header"`
			Question    string      `json:"question"`
			Required    *bool       `json:"required"`
			Multiple    bool        `json:"multiple"`
			Other       *bool       `json:"isOther"`
			Secret      bool        `json:"isSecret"`
			Placeholder string      `json:"placeholder"`
			Options     []AskOption `json:"options"`
		} `json:"questions"`
	}
	if json.Unmarshal(msg.Params, &p) != nil {
		d.respond(msg.ID, map[string]any{"answers": map[string]any{}})
		return
	}
	qs := make([]AskQuestion, 0, len(p.Questions))
	ids := map[string]bool{}
	for i, q := range p.Questions {
		if strings.TrimSpace(q.Question) == "" {
			continue
		}
		id := q.ID
		if id == "" {
			id = fmt.Sprintf("q-%d", i)
		}
		if ids[id] {
			continue
		}
		ids[id] = true
		opts := make([]AskOption, 0, len(q.Options))
		for _, o := range q.Options {
			if strings.TrimSpace(o.Label) != "" {
				opts = append(opts, o)
			}
		}
		qs = append(qs, AskQuestion{
			ID: id, Header: q.Header, Question: q.Question,
			Multi: q.Multiple, Required: q.Required == nil || *q.Required,
			AllowOther: q.Other, Secret: q.Secret, Options: opts, Placeholder: q.Placeholder,
		})
	}
	if len(qs) == 0 {
		// 空 answers 是有效的跳过响应;Codex 没有 decision 字段。
		d.respond(msg.ID, map[string]any{"answers": map[string]any{}})
		return
	}
	reqID := "codex-input-" + string(msg.ID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stdin == nil || d.userInputs[reqID] != nil {
		return
	}
	d.userInputs[reqID] = &codexUserInput{
		id: append(json.RawMessage(nil), msg.ID...), threadID: p.ThreadID,
		turnID: p.TurnID, questions: qs,
	}
	d.turnSawTool = true
	d.turnSawUserInput = true
	d.emit(Event{Kind: KindAskUser, Payload: &AskUserPayload{ReqID: reqID, Questions: qs, Blocking: p.Blocking}})
}

// Answer 把选项标签或自由文本按问题 id 回传。nil = 跳过,仍须发送 answers 对象。
func (d *codexDriver) Answer(reqID string, answers map[string][]string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.userInputs[reqID]
	if p == nil {
		return fmt.Errorf("问题不存在或已回答: %s", reqID)
	}
	out := map[string]any{}
	for _, q := range p.questions {
		if a := answers[q.ID]; len(a) > 0 {
			out[q.ID] = map[string]any{"answers": a}
		}
	}
	if err := d.respondLocked(p.id, map[string]any{"answers": out}); err != nil {
		return err
	}
	delete(d.userInputs, reqID)
	return nil
}

// answerForHistory 敏感答案只送给 Codex,不把明文落库或广播到浏览器。
func (d *codexDriver) answerForHistory(reqID string, answers map[string][]string) map[string][]string {
	if answers == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string][]string, len(answers))
	for id, values := range answers {
		out[id] = append([]string(nil), values...)
	}
	if p := d.userInputs[reqID]; p != nil {
		for _, q := range p.questions {
			if q.Secret && len(out[q.ID]) > 0 {
				out[q.ID] = []string{"••••••"}
			}
		}
	}
	return out
}

// cancelUserInputsLocked 关闭服务器已清除的提问。空过滤值匹配全部;
// 回合结束和进程退出也调用,兼容不发送 serverRequest/resolved 的旧版本。
func (d *codexDriver) cancelUserInputsLocked(threadID, turnID string, requestID json.RawMessage) {
	for id, p := range d.userInputs {
		if (threadID != "" && p.threadID != "" && p.threadID != threadID) ||
			(turnID != "" && p.turnID != "" && p.turnID != turnID) ||
			(len(requestID) > 0 && !bytes.Equal(p.id, requestID)) {
			continue
		}
		delete(d.userInputs, id)
		d.emit(Event{Kind: KindAskUserResult, Payload: &AskUserResultPayload{ReqID: id, Cancelled: true}})
	}
}
