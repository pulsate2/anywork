package git

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"github.com/coder/websocket"
)

// git 认证的 WebSocket 与 answer 端点。
//
// GET  /api/git/auth       建连:连接存活期间作为 broker 的推送到浏览器通道,
//                          推到浏览器的 ask 事件会触发前端弹窗。
// POST /api/git/auth/answer 提交用户回填的用户名/密码 → broker.answer(token, ...)。
//
// 单用户工具,只关心"当前浏览器连接"这一个订阅者:每次建连 SetAskHandler 换上
// 本连接的写函数,断开时清空并 CancelAll,避免 git push 长期挂起。

// AuthWSHandler 承载 git 认证交互端点。
type AuthWSHandler struct {
	svc         *Service
	credentials *credentialCipher
}

// NewAuthWSHandler 构造。
func NewAuthWSHandler(svc *Service, credentialKeyFile string) *AuthWSHandler {
	return &AuthWSHandler{svc: svc, credentials: &credentialCipher{keyFile: credentialKeyFile}}
}

// Begin 处理 GET /api/git/auth 长连接。
func (h *AuthWSHandler) Begin(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // 反代层已处理 TLS
	})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "bye")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	broker := h.svc.Broker()
	if broker == nil {
		return
	}

	// 串行写,避免并发写 WS。
	var wmu sync.Mutex
	conn.SetReadLimit(1 << 12)

	// 向浏览器推送一个 ask 事件;写失败即关闭连接(readLoop 会因读错误/context 退出)。
	broker.SetAskHandler(func(ev askEvent) {
		wmu.Lock()
		defer wmu.Unlock()
		b, _ := json.Marshal(ev)
		_ = conn.Write(ctx, websocket.MessageText, b)
	})
	defer broker.SetAskHandler(nil) // 断开:清空回调 + CancelAll

	// 读循环:浏览器不回指令,读主要靠 context 取消收尾;保持连接与保活。
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
	}
}

// Answer 处理 POST /api/git/auth/answer。body: {token, username, password}。
// 支持仅 Token、加密保存和复用浏览器保存的密文。明文字段都为空才表示取消。
func (h *AuthWSHandler) Answer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token      string `json:"token"`
		Username   string `json:"username"`
		Password   string `json:"password"`
		TokenOnly  bool   `json:"tokenOnly"`
		Remember   bool   `json:"remember"`
		Credential string `json:"credential"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if body.Token == "" {
		http.Error(w, "token required", http.StatusBadRequest)
		return
	}
	broker := h.svc.Broker()
	if broker == nil {
		http.Error(w, "credential broker not configured", http.StatusInternalServerError)
		return
	}
	if body.Username == "" && body.Password == "" && body.Credential == "" {
		_ = broker.answerError(body.Token)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	scope, usernameHint, pending := broker.challenge(body.Token)
	if !pending {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	value := savedCredential{Username: strings.TrimSpace(body.Username), Password: body.Password, TokenOnly: body.TokenOnly}
	if body.Credential != "" {
		if scope == "" {
			http.Error(w, "此认证请求不支持保存凭据", http.StatusBadRequest)
			return
		}
		var err error
		value, err = h.credentials.open(scope, body.Credential)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if usernameHint != "" && usernameHint != value.Username {
			http.Error(w, "保存的凭据与远端指定的用户名不同,请重新输入", http.StatusBadRequest)
			return
		}
	} else if value.TokenOnly {
		value.Username = usernameHint
		if value.Username == "" {
			value.Username = "oauth2"
		}
		value.Password = strings.TrimSpace(value.Password)
	}
	if value.Username == "" || value.Password == "" || strings.ContainsAny(value.Username+value.Password, "\r\n\x00") {
		http.Error(w, "请填写有效的用户名和密码或 Token", http.StatusBadRequest)
		return
	}
	sealed := ""
	if body.Remember {
		if scope == "" {
			http.Error(w, "仅 HTTP(S) 认证支持保存凭据", http.StatusBadRequest)
			return
		}
		var err error
		sealed, err = h.credentials.seal(scope, value)
		if err != nil {
			http.Error(w, "加密保存失败,可取消勾选后重试", http.StatusInternalServerError)
			return
		}
	}
	if err := broker.answer(body.Token, value.Username, value.Password); err != nil {
		// 幂等:已回填/过期 token 不报错,前端正常关闭弹窗即可。
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "credential": sealed, "scope": scope, "tokenOnly": value.TokenOnly})
}
