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
	"regexp"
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
	opMu            sync.Mutex
	taskMu          sync.Mutex
	taskBusy        bool
	logs            []string
	logSubs         map[chan string]struct{}
	publicURL       string
}

var tryCloudflareURL = regexp.MustCompile(`https://[a-zA-Z0-9-]+\.trycloudflare\.com`)

type progressReader struct {
	r     io.Reader
	total int64
	n     int64
	next  int
	logf  func(string)
}

type tunnelLogWriter struct {
	m     *Manager
	token string
}

func (w tunnelLogWriter) Write(p []byte) (int, error) {
	line := strings.TrimSpace(string(p))
	if w.token != "" {
		line = strings.ReplaceAll(line, w.token, "***")
	}
	if line != "" {
		if url := tryCloudflareURL.FindString(line); url != "" {
			if w.m.setPublicURL(url) {
				fmt.Printf("Cloudflare 临时隧道地址: %s\n", url)
			}
		}
		w.m.addLog(line)
	}
	return len(p), nil
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.n += int64(n)
	if p.total > 0 && p.logf != nil {
		pct := int(p.n * 100 / p.total)
		if pct >= p.next {
			p.logf(fmt.Sprintf("下载进度：%d%%（%.1f / %.1f MiB）", pct, float64(p.n)/(1024*1024), float64(p.total)/(1024*1024)))
			p.next = (pct/10 + 1) * 10
		}
	} else if p.logf != nil && p.n/(1024*1024) > (p.n-int64(n))/(1024*1024) {
		p.logf(fmt.Sprintf("已下载 %.1f MiB", float64(p.n)/(1024*1024)))
	}
	return n, err
}

func New(cfg Config, port int, dataDir string) *Manager {
	return &Manager{cfg: cfg, port: port, dataDir: dataDir, logSubs: make(map[chan string]struct{})}
}
func (m *Manager) setPublicURL(url string) bool {
	m.mu.Lock()
	changed := m.publicURL != url
	m.publicURL = url
	m.mu.Unlock()
	return changed
}
func (m *Manager) PublicURL() string { m.mu.Lock(); defer m.mu.Unlock(); return m.publicURL }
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
	m.opMu.Lock()
	defer m.opMu.Unlock()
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
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd != nil && m.cmd.Process != nil {
		_ = m.cmd.Process.Kill()
		m.cmd = nil
	}
}
func (m *Manager) Start(ctx context.Context) error {
	return m.start(ctx, m.addLog)
}

// StartAsync starts the potentially slow download and tunnel startup in the background.
func (m *Manager) StartAsync() bool {
	m.taskMu.Lock()
	if m.taskBusy {
		m.taskMu.Unlock()
		return false
	}
	m.taskBusy = true
	m.taskMu.Unlock()
	m.setPublicURL("")
	m.addLog("正在准备启动 Cloudflare Tunnel…")
	go func() {
		err := m.start(context.Background(), m.addLog)
		if err != nil {
			m.addLog("启动失败：" + err.Error())
		} else if m.Running() {
			m.addLog("隧道进程已启动")
		} else {
			m.addLog("启动结束，但未检测到运行中的隧道")
		}
		m.taskMu.Lock()
		m.taskBusy = false
		m.taskMu.Unlock()
	}()
	return true
}

func (m *Manager) Logs() ([]string, bool) {
	m.taskMu.Lock()
	defer m.taskMu.Unlock()
	return append([]string{}, m.logs...), m.taskBusy
}

func (m *Manager) addLog(line string) {
	m.taskMu.Lock()
	defer m.taskMu.Unlock()
	m.logs = append(m.logs, line)
	if len(m.logs) > 500 {
		m.logs = append([]string(nil), m.logs[len(m.logs)-500:]...)
	}
	for ch := range m.logSubs {
		select {
		case ch <- line:
		default:
		}
	}
}

func (m *Manager) SubscribeLogs() ([]string, <-chan string, func()) {
	m.taskMu.Lock()
	defer m.taskMu.Unlock()
	ch := make(chan string, 32)
	m.logSubs[ch] = struct{}{}
	initial := append([]string{}, m.logs...)
	return initial, ch, func() { m.taskMu.Lock(); delete(m.logSubs, ch); close(ch); m.taskMu.Unlock() }
}

func (m *Manager) start(ctx context.Context, logf func(string)) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	log := func(s string) {
		if logf != nil {
			logf(s)
		}
	}
	if strings.TrimSpace(m.cfg.Token) == "" {
		return fmt.Errorf("请先配置 Cloudflare Tunnel Token（临时隧道可填写 temp）")
	}
	if strings.EqualFold(strings.TrimSpace(m.cfg.Token), "temp") {
		m.setPublicURL("")
	}
	log("检查系统 Cloudflare 服务…")
	if m.hasSystemService() {
		m.mu.Lock()
		m.externalService = true
		m.serviceRunning = m.systemServiceRunning()
		log(fmt.Sprintf("检测到系统服务，运行状态：%t", m.serviceRunning))
		m.mu.Unlock()
		return nil
	}
	if m.Running() {
		return nil
	}
	log("查找 cloudflared/ccc 可执行文件…")
	bin, err := m.findBinary(log)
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
	// Keep cloudflared runtime output in the settings log instead of the console.
	if logf != nil {
		writer := tunnelLogWriter{m: m, token: m.cfg.Token}
		cmd.Stdout = writer
		cmd.Stderr = writer
	} else {
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	m.mu.Lock()
	m.cmd = cmd
	m.mu.Unlock()
	log("已启动隧道进程")
	go func() {
		err := cmd.Wait()
		if logf != nil {
			if err != nil {
				logf("隧道进程已退出：" + err.Error())
			} else {
				logf("隧道进程已退出")
			}
		}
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
func (m *Manager) findBinary(logf func(string)) (string, error) {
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
			if logf != nil {
				logf("使用本地二进制：" + p)
			}
			return p, nil
		}
	}
	if !m.cfg.AutoDownload {
		return "", fmt.Errorf("未找到 cloudflared/ccc 二进制，且已禁用自动下载")
	}
	return m.download(logf)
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
func (m *Manager) download(logf func(string)) (string, error) {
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
	if logf != nil {
		logf("开始下载：" + asset)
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
	if logf != nil {
		logf(fmt.Sprintf("下载连接已建立（%s）", r.Status))
	}
	defer r.Body.Close()
	tmp := out + ".download"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0700)
	if err != nil {
		return "", err
	}
	var cpErr error
	pr := &progressReader{r: r.Body, total: r.ContentLength, logf: logf}
	_, cpErr = io.Copy(f, pr)
	closeErr := f.Close()
	if cpErr != nil {
		return "", cpErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	if logf != nil {
		logf("下载完成，正在安装二进制…")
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
