package cloudflare

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

type Config struct {
	Token        string `json:"token"`
	AutoDownload bool   `json:"autoDownload"`
	BinaryPath   string `json:"binaryPath"`
}

type Manager struct {
	cfg             Config
	port            int
	dataDir         string
	cmd             *exec.Cmd
	externalService bool
	serviceRunning  bool
	mu              sync.Mutex
}

func New(cfg Config, port int, dataDir string) *Manager {
	return &Manager{cfg: cfg, port: port, dataDir: dataDir}
}
func (m *Manager) Config() Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.cfg
	if c.Token != "" {
		c.Token = "***"
	}
	return c
}
func (m *Manager) SetConfig(c Config) {
	m.mu.Lock()
	m.cfg = c
	m.externalService = false
	m.serviceRunning = false
	m.mu.Unlock()
}
func (m *Manager) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.externalService && m.serviceRunning || m.cmd != nil && m.cmd.Process != nil
}
func (m *Manager) ExternalService() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.externalService }
func (m *Manager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd != nil && m.cmd.Process != nil {
		_ = m.cmd.Process.Kill()
		m.cmd = nil
	}
}
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.TrimSpace(m.cfg.Token) == "" {
		return nil
	}
	if m.hasSystemService() {
		m.externalService = true
		m.serviceRunning = m.systemServiceRunning()
		return nil
	}
	if m.cmd != nil && m.cmd.Process != nil {
		return nil
	}
	bin, err := m.findBinary()
	if err != nil {
		return err
	}
	args := []string{"tunnel", "--no-autoupdate", "--protocol", "http2"}
	if strings.EqualFold(strings.TrimSpace(m.cfg.Token), "temp") {
		args = append(args, "--url", fmt.Sprintf("http://127.0.0.1:%d", m.port))
	} else {
		args = append(args, "run", "--token", m.cfg.Token)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	m.cmd = cmd
	go func() {
		_ = cmd.Wait()
		m.mu.Lock()
		if m.cmd == cmd {
			m.cmd = nil
		}
		m.mu.Unlock()
	}()
	return nil
}
func (m *Manager) systemServiceRunning() bool {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("sc.exe", "query", "cloudflared")
		out, err := cmd.Output()
		return err == nil && strings.Contains(strings.ToUpper(string(out)), "RUNNING")
	}
	if runtime.GOOS == "linux" {
		cmd = exec.Command("systemctl", "is-active", "--quiet", "cloudflared.service")
		return cmd.Run() == nil
	}
	return false
}
func (m *Manager) findBinary() (string, error) {
	candidates := []string{}
	if m.cfg.BinaryPath != "" {
		candidates = append(candidates, m.cfg.BinaryPath)
	}
	for _, n := range []string{"ccc", "cloudflared"} {
		if p, err := exec.LookPath(n); err == nil {
			candidates = append(candidates, p)
		}
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	for _, n := range []string{"ccc" + ext, "cloudflared" + ext} {
		if p, err := filepath.Abs(n); err == nil {
			candidates = append(candidates, p)
		}
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	if !m.cfg.AutoDownload {
		return "", fmt.Errorf("未找到 cloudflared/ccc 二进制，且已禁用自动下载")
	}
	return m.download()
}
func (m *Manager) hasSystemService() bool {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("sc.exe", "query", "cloudflared")
	} else if runtime.GOOS == "linux" {
		cmd = exec.Command("systemctl", "cat", "cloudflared.service")
	} else {
		return false
	}
	return cmd.Run() == nil
}
func (m *Manager) download() (string, error) {
	if m.dataDir == "" {
		return "", fmt.Errorf("数据目录不可用")
	}
	if err := os.MkdirAll(m.dataDir, 0700); err != nil {
		return "", err
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	out := filepath.Join(m.dataDir, "ccc"+ext)
	if st, err := os.Stat(out); err == nil && !st.IsDir() {
		return out, nil
	}
	asset := m.releaseAssetURL()
	if asset == "" {
		asset = stableAssetURL()
	}
	if asset == "" {
		return "", fmt.Errorf("没有适用于 %s/%s 的 cloudflared 文件", runtime.GOOS, runtime.GOARCH)
	}
	r, err := http.Get(asset)
	if err != nil || r.StatusCode/100 != 2 {
		if r != nil {
			r.Body.Close()
		}
		if strings.HasPrefix(asset, "https://github.com/") {
			proxyURL := "https://gh-proxy.com/" + asset
			r, err = http.Get(proxyURL)
		}
	}
	if err != nil {
		return "", err
	}
	if r == nil {
		return "", fmt.Errorf("下载失败: 无响应")
	}
	if r.StatusCode/100 != 2 {
		r.Body.Close()
		return "", fmt.Errorf("下载失败: HTTP %s", r.Status)
	}
	defer r.Body.Close()
	tmp := out + ".download"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0700)
	if err != nil {
		return "", err
	}
	_, cpErr := io.Copy(f, r.Body)
	closeErr := f.Close()
	if cpErr != nil {
		return "", cpErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	if strings.HasSuffix(asset, ".zip") {
		if err := extractZip(tmp, out); err != nil {
			return "", err
		}
		_ = os.Remove(tmp)
	} else if strings.HasSuffix(asset, ".tgz") || strings.HasSuffix(asset, ".tar.gz") {
		if err := extractTar(tmp, out); err != nil {
			return "", err
		}
		_ = os.Remove(tmp)
	} else {
		if err := os.Rename(tmp, out); err != nil {
			return "", err
		}
	}
	_ = os.Chmod(out, 0700)
	return out, nil
}
func (m *Manager) releaseAssetURL() string {
	apiURL := "https://api.github.com/repos/cloudflare/cloudflared/releases/latest"
	for _, endpoint := range []string{apiURL, "https://gh-proxy.com/" + apiURL} {
		req, _ := http.NewRequest("GET", endpoint, nil)
		req.Header.Set("User-Agent", "lightremote")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			continue
		}
		if resp.StatusCode/100 != 2 {
			resp.Body.Close()
			continue
		}
		var rel struct {
			Assets []struct {
				Name               string `json:"name"`
				BrowserDownloadURL string `json:"browser_download_url"`
			} `json:"assets"`
		}
		err = json.NewDecoder(resp.Body).Decode(&rel)
		resp.Body.Close()
		if err == nil {
			if asset := assetURL(rel.Assets); asset != "" {
				return asset
			}
		}
	}
	return ""
}

func stableAssetURL() string {
	// Pin the API fallback so GitHub rate limits and tag movement cannot change
	// which binary gets installed unexpectedly.
	const pinnedVersion = "2026.12.2"
	var name string
	switch runtime.GOOS {
	case "windows":
		if runtime.GOARCH == "amd64" {
			name = "cloudflared-windows-amd64.exe"
		}
	case "linux":
		switch runtime.GOARCH {
		case "amd64":
			name = "cloudflared-linux-amd64"
		case "arm64":
			name = "cloudflared-linux-arm64"
		case "arm":
			name = "cloudflared-linux-arm"
		}
	}
	if name == "" {
		return ""
	}
	return "https://github.com/cloudflare/cloudflared/releases/download/" + pinnedVersion + "/" + name
}
func assetURL(a []struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}) string {
	osn, arch := runtime.GOOS, runtime.GOARCH
	keys := []string{}
	if osn == "windows" {
		keys = []string{"windows-amd64.exe"}
	} else if osn == "linux" {
		if arch == "arm64" {
			keys = []string{"linux-arm64"}
		} else {
			keys = []string{"linux-amd64"}
		}
	}
	for _, x := range a {
		n := strings.ToLower(x.Name)
		for _, k := range keys {
			if strings.Contains(n, k) && (strings.HasSuffix(n, ".exe") || !strings.Contains(n, ".deb")) {
				return x.BrowserDownloadURL
			}
		}
	}
	return ""
}
func extractZip(src, dst string) error {
	z, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer z.Close()
	for _, f := range z.File {
		if f.FileInfo().IsDir() {
			continue
		}
		r, e := f.Open()
		if e != nil {
			return e
		}
		out, e := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0700)
		if e != nil {
			r.Close()
			return e
		}
		_, e = io.Copy(out, r)
		out.Close()
		r.Close()
		return e
	}
	return fmt.Errorf("压缩包为空")
}
func extractTar(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return e
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		out, e := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0700)
		if e != nil {
			return e
		}
		_, e = io.Copy(out, tr)
		out.Close()
		return e
	}
	return fmt.Errorf("压缩包为空")
}
