package main

import (
	"encoding/json"
	"io"
	"net/http"

	"lightremote/internal/settings"
)

func (a *App) handleRuntimeSettingsGet(w http.ResponseWriter, r *http.Request) {
	c, err := a.settings.Load(r.Context())
	if err != nil {
		http.Error(w, "读取启动与终端设置失败", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		settings.Config
		ReadOnly bool `json:"readonly"`
	}{c, a.cfg.ReadOnly})
}

func (a *App) handleRuntimeSettingsPut(w http.ResponseWriter, r *http.Request) {
	if a.cfg.ReadOnly {
		http.Error(w, "只读模式不能修改启动与终端设置", http.StatusForbidden)
		return
	}
	var c *settings.Config
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&c); err != nil || c == nil {
		http.Error(w, "设置格式无效或内容过大", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		http.Error(w, "设置格式无效", http.StatusBadRequest)
		return
	}
	if err := c.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := a.settings.Save(r.Context(), *c); err != nil {
		http.Error(w, "保存启动与终端设置失败", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleStartupStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.startup.Status())
}
