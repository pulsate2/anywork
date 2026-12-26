package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"testing"

	"lightremote/internal/sysmon"
)

func TestPortLookupRejectsInvalidQuery(t *testing.T) {
	app := &App{sysmon: sysmon.New("", true)}
	for _, port := range []string{"", "0", "-1", "65536", "8080.5", "not-a-port", "8080;echo test"} {
		t.Run(port, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/sysinfo/port?"+url.Values{"port": {port}}.Encode(), nil)
			res := httptest.NewRecorder()
			app.handlePortLookup(res, req)
			if res.Code != http.StatusBadRequest {
				t.Fatalf("got HTTP %d, want 400: %s", res.Code, res.Body.String())
			}
			res = httptest.NewRecorder()
			app.handleSysInfo(res, req)
			if res.Code != http.StatusBadRequest {
				t.Fatalf("sysinfo accepted invalid port: HTTP %d", res.Code)
			}
		})
	}
}

func TestPortLookupReturnsJSON(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("port lookup requires Linux or Windows")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	app := &App{sysmon: sysmon.New("", true)}
	res := httptest.NewRecorder()
	app.handlePortLookup(res, httptest.NewRequest(http.MethodGet, "/api/sysinfo/port?port="+strconv.Itoa(port), nil))
	if res.Code != http.StatusOK || res.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("unexpected response: HTTP %d, %s", res.Code, res.Body.String())
	}
	var result sysmon.PortLookup
	if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Port != port || len(result.Bindings) == 0 {
		t.Fatalf("missing port bindings: %+v", result)
	}
}
