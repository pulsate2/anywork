package agent

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
)

var (
	errArtifactPath      = errors.New("invalid artifact path")
	errArtifactForbidden = errors.New("artifact outside allowed directories")
	artifactLocation     = regexp.MustCompile(`(?i)(?::([1-9][0-9]*)(?::[1-9][0-9]*)?(?:-[1-9][0-9]*)?|#L([1-9][0-9]*)(?:[-:]L?[1-9][0-9]*)?)$`)
)

const maxArtifactPreviewSize = 5 << 20

// Artifact serves local links emitted by agents. Relative paths belong to the
// session workspace, not the file browser. Absolute paths must remain inside
// --root or this session's attachment directory. Descriptor-relative opens
// prevent symlink escapes; sandbox: is local, never an external server request.
func (h *Handlers) Artifact(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	sess, err := h.store.GetSession(id)
	if err != nil || sess == nil {
		http.Error(w, "会话不存在", http.StatusNotFound)
		return
	}
	p, line, err := artifactReference(r.URL.Query().Get("path"))
	var f *os.File
	if err == nil {
		f, err = h.openArtifact(sess, p)
	}
	if err != nil {
		code, message := http.StatusInternalServerError, "无法读取文件"
		switch {
		case errors.Is(err, errArtifactPath):
			code, message = http.StatusBadRequest, "无效的本地文件路径"
		case errors.Is(err, errArtifactForbidden):
			code, message = http.StatusForbidden, "文件位于允许的目录之外"
		case errors.Is(err, os.ErrPermission):
			code, message = http.StatusForbidden, "无权读取文件"
		case errors.Is(err, os.ErrNotExist):
			code, message = http.StatusNotFound, "文件不存在"
		}
		http.Error(w, message, code)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.Error(w, "只支持普通文件", http.StatusBadRequest)
		return
	}
	name := filepath.Base(f.Name())
	q := r.URL.Query()
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// Text and images use the existing app preview. Binary artifacts retain
	// their download behavior; an explicit download always bypasses preview.
	if q.Get("download") != "1" && q.Get("read") != "1" && q.Get("inline") != "1" {
		kind := ""
		if artifactImageType(f, name) != "" {
			kind = "image"
		} else if artifactIsText(f) {
			kind = "text"
		}
		if kind != "" {
			query := url.Values{"agent": {id}, "path": {filepath.ToSlash(p)}, "name": {name}, "kind": {kind}}
			if n, err := strconv.Atoi(q.Get("line")); err == nil && n > 0 {
				line = n
			}
			if line > 0 {
				query.Set("line", strconv.Itoa(line))
			}
			http.Redirect(w, r, "/files/file?"+query.Encode(), http.StatusFound)
			return
		}
	}
	disposition, contentType := "attachment", "application/octet-stream"
	if q.Get("read") == "1" {
		if !artifactIsText(f) {
			http.Error(w, "二进制文件不支持文本预览,请下载查看", http.StatusBadRequest)
			return
		}
		if info.Size() > maxArtifactPreviewSize {
			http.Error(w, "文件超过 5MB,不支持文本预览,请下载查看", http.StatusRequestEntityTooLarge)
			return
		}
		disposition, contentType = "inline", "text/plain; charset=utf-8"
	} else if q.Get("inline") == "1" {
		if ct := artifactImageType(f, name); ct != "" {
			disposition, contentType = "inline", ct
		}
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": name}))
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	http.ServeContent(w, r, name, info.ModTime(), f)
}

func artifactUnquote(p string) string {
	p = strings.TrimSpace(p)
	for {
		old := p
		for _, pair := range [][2]string{{"\"", "\""}, {"'", "'"}, {"`", "`"}, {"“", "”"}, {"‘", "’"}, {"<", ">"}} {
			if len(p) >= len(pair[0])+len(pair[1]) && strings.HasPrefix(p, pair[0]) && strings.HasSuffix(p, pair[1]) {
				p = strings.TrimSpace(p[len(pair[0]) : len(p)-len(pair[1])])
				break
			}
		}
		if p == old {
			return p
		}
	}
}

func artifactReference(raw string) (string, int, error) {
	p := artifactUnquote(raw)
	line := 0
	stripLocation := func() {
		if m := artifactLocation.FindStringSubmatchIndex(p); m != nil {
			for i := 2; i < len(m); i += 2 {
				if m[i] >= 0 {
					line, _ = strconv.Atoi(p[m[i]:m[i+1]])
					break
				}
			}
			p = p[:m[0]]
		}
	}
	stripLocation()
	lower := strings.ToLower(p)
	if strings.HasPrefix(lower, "sandbox:") || strings.HasPrefix(lower, "file:") {
		u, err := url.Parse(p)
		if err != nil || (u.Host != "" && !strings.EqualFold(u.Host, "localhost")) || u.RawQuery != "" {
			return "", 0, errArtifactPath
		}
		p = u.Path
		if p == "" && strings.EqualFold(u.Scheme, "sandbox") {
			p, err = url.PathUnescape(u.Opaque)
			if err != nil {
				return "", 0, errArtifactPath
			}
		}
	} else if strings.Contains(p, "://") || strings.HasPrefix(p, "//") {
		return "", 0, errArtifactPath
	}
	p = artifactUnquote(p)
	stripLocation()
	if p == "" || len(p) > 16*1024 || strings.ContainsAny(p, "\x00\r\n") {
		return "", 0, errArtifactPath
	}
	// file:///C:/... becomes C:/... on Windows, never a UNC network request.
	if filepath.Separator == '\\' && len(p) > 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p), line, nil
}

func artifactLocalPath(raw string) (string, error) {
	p, _, err := artifactReference(raw)
	return p, err
}

func artifactWithin(base, target string) (string, bool) {
	rel, err := filepath.Rel(base, target)
	return rel, err == nil && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (h *Handlers) openArtifact(sess *Session, raw string) (*os.File, error) {
	p, err := artifactLocalPath(raw)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(sess.Workspace, p)
	}
	p, err = filepath.Abs(p)
	if err != nil {
		return nil, errArtifactPath
	}
	roots := []string{h.mgr.Root}
	if h.store.FilesDir != "" {
		roots = append(roots, filepath.Join(h.store.FilesDir, sess.ID))
	}
	target, targetErr := filepath.EvalSymlinks(p)
	for _, base := range roots {
		if base == "" {
			continue
		}
		base, err = filepath.Abs(base)
		if err != nil {
			continue
		}
		_, lexicalMatch := artifactWithin(base, p)
		// Android aliases /data/data and /data/user/0 can name the same app
		// directory. Authorize the physical path, not just its textual prefix.
		base, err = filepath.EvalSymlinks(base)
		if err != nil {
			if lexicalMatch {
				return nil, err
			}
			continue
		}
		if targetErr != nil {
			if lexicalMatch {
				return nil, targetErr
			}
			continue
		}
		rel, allowed := artifactWithin(base, target)
		if !allowed {
			if lexicalMatch {
				return nil, errArtifactForbidden
			}
			continue
		}
		f, err := openArtifactFile(base, rel)
		if err != nil && strings.Contains(err.Error(), "path escapes") {
			return nil, errArtifactForbidden
		}
		return f, err
	}
	return nil, errArtifactForbidden
}

func artifactIsText(f *os.File) bool {
	var head [1024]byte
	n, _ := f.Read(head[:])
	_, _ = f.Seek(0, io.SeekStart)
	ct := http.DetectContentType(head[:n])
	return strings.HasPrefix(ct, "text/") || ct == "application/xml" || ct == "application/json"
}

func artifactImageType(f *os.File, name string) string {
	images := map[string]string{
		".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
		".gif": "image/gif", ".webp": "image/webp", ".bmp": "image/bmp",
		".ico": "image/x-icon", ".avif": "image/avif", ".svg": "image/svg+xml",
	}
	if ct := images[strings.ToLower(filepath.Ext(name))]; ct != "" {
		return ct
	}
	// Some image tools use extensionless temporary files. Only raster MIME
	// types are inferred; HTML or arbitrary XML must never be served inline.
	var head [512]byte
	n, _ := f.Read(head[:])
	_, _ = f.Seek(0, io.SeekStart)
	ct := http.DetectContentType(head[:n])
	for _, safe := range images {
		if ct == safe && safe != "image/svg+xml" {
			return ct
		}
	}
	return ""
}
