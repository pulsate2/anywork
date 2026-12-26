package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"lightremote/internal/config"
	"lightremote/internal/db"
	"lightremote/internal/settings"
)

func TestRuntimeSettingsAPI(t *testing.T) {
	root := t.TempDir()
	database, err := db.Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	app := &App{
		cfg: &config.Config{Root: root}, settings: settings.NewStore(database.DB),
		startup: settings.NewStartup("", root, false),
	}
	put := func(body string) *httptest.ResponseRecorder {
		res := httptest.NewRecorder()
		app.handleRuntimeSettingsPut(res, httptest.NewRequest(http.MethodPut, "/api/settings/runtime", strings.NewReader(body)))
		return res
	}
	body := `{"startupCommand":"echo start","terminalEnv":{"HTTP_PROXY":"http://localhost:7890","EMPTY":""}}`
	if res := put(body); res.Code != http.StatusOK {
		t.Fatalf("save failed: HTTP %d, %s", res.Code, res.Body.String())
	}
	res := httptest.NewRecorder()
	app.handleRuntimeSettingsGet(res, httptest.NewRequest(http.MethodGet, "/api/settings/runtime", nil))
	var got settings.Config
	var want settings.Config
	if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(body), &want); err != nil {
		t.Fatal(err)
	}
	if res.Code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected saved settings: HTTP %d, %+v", res.Code, got)
	}
	for _, invalid := range []string{
		`{"terminalEnv":{"BAD-NAME":"value"}}`, `{"terminalEnv":{"TERM":"dumb"}}`,
		`{"terminalEnv":{"KEY":"bad\u0000value"}}`, `{"terminalEnv":{"KEY":123}}`,
		`{"unknown":true}`, `{} {}`, `{`, `null`, `null false`,
	} {
		if res := put(invalid); res.Code != http.StatusBadRequest {
			t.Fatalf("invalid settings accepted: %s: HTTP %d", invalid, res.Code)
		}
	}
	app.cfg.ReadOnly = true
	if res := put(`{}`); res.Code != http.StatusForbidden {
		t.Fatalf("readonly save returned HTTP %d", res.Code)
	}
	saved, err := app.settings.Load(context.Background())
	if err != nil || !reflect.DeepEqual(saved, want) {
		t.Fatalf("rejected saves changed persisted config: %+v, %v", saved, err)
	}
	if status := app.startup.Status(); status.State != "disabled" || status.StartedAt != "" {
		t.Fatalf("saving config started a command: %+v", status)
	}
	res = httptest.NewRecorder()
	app.handleStartupStatus(res, httptest.NewRequest(http.MethodGet, "/api/settings/startup", nil))
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"state":"disabled"`) {
		t.Fatalf("unexpected startup status: HTTP %d, %s", res.Code, res.Body.String())
	}
}
