package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	dbstore "lightremote/internal/db"
)

// 模拟 S3 的分页列表和对象读写,实际请求走客户端库的签名及 HTTP 栈。
type s3Fixture struct {
	mu      sync.Mutex
	objects map[string][]byte
	lists   int
	server  *httptest.Server
}

func newS3Fixture(t *testing.T) *s3Fixture {
	t.Helper()
	f := &s3Fixture{objects: map[string][]byte{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=test-key/") || !strings.Contains(r.Header.Get("Authorization"), "/auto/s3/aws4_request") || r.Header.Get("X-Amz-Security-Token") != "test-token" {
			t.Errorf("S3 request missing signed credentials, region or session token")
			http.Error(w, "AccessDenied", http.StatusForbidden)
			return
		}
		if r.URL.Query().Get("list-type") == "2" {
			f.lists++
			if strings.TrimSuffix(r.URL.Path, "/") != "/bucket" || r.URL.Query().Get("delimiter") != "/" {
				t.Errorf("unexpected list request: %s", r.URL)
			}
			var keys []string
			prefix := r.URL.Query().Get("prefix")
			for key := range f.objects {
				if strings.HasPrefix(key, prefix) && !strings.Contains(strings.TrimPrefix(key, prefix), "/") {
					keys = append(keys, key)
				}
			}
			sort.Strings(keys)
			page := struct {
				XMLName   xml.Name `xml:"ListBucketResult"`
				Truncated bool     `xml:"IsTruncated"`
				Next      string   `xml:"NextContinuationToken,omitempty"`
				Contents  []struct {
					Key  string `xml:"Key"`
					Size int    `xml:"Size"`
				} `xml:"Contents"`
			}{}
			offset, _ := strconv.Atoi(r.URL.Query().Get("continuation-token"))
			if offset < len(keys) {
				key := keys[offset]
				page.Contents = append(page.Contents, struct {
					Key  string `xml:"Key"`
					Size int    `xml:"Size"`
				}{key, len(f.objects[key])})
				page.Truncated = offset+1 < len(keys)
				if page.Truncated {
					page.Next = strconv.Itoa(offset + 1)
				}
			}
			w.Header().Set("Content-Type", "application/xml")
			_ = xml.NewEncoder(w).Encode(page)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/bucket/") {
			t.Errorf("unexpected bucket path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/bucket/")
		switch r.Method {
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			if err != nil || r.ContentLength != int64(len(body)) {
				t.Errorf("invalid upload body/length: %v, %d, %d", err, r.ContentLength, len(body))
			}
			if r.Header.Get("Content-Encoding") == "aws-chunked" || r.Header.Get("X-Amz-Sdk-Checksum-Algorithm") != "" {
				t.Error("unnecessary checksum/chunked upload enabled")
			}
			f.objects[key] = body
			w.Header().Set("ETag", `"test-etag"`)
		case http.MethodGet:
			body, ok := f.objects[key]
			if !ok {
				http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
				return
			}
			w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
			_, _ = w.Write(body)
		case http.MethodDelete:
			delete(f.objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected S3 method %q", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *s3Fixture) set(key string, value []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = value
}

func (f *s3Fixture) snapshot() map[string][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string][]byte, len(f.objects))
	for key, value := range f.objects {
		out[key] = value
	}
	return out
}

func (f *s3Fixture) listCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}

func testManager(t *testing.T) *Manager {
	t.Helper()
	db, err := dbstore.Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return New(db.DB, t.TempDir())
}

func fixtureJob(m *Manager, f *s3Fixture) JobConfig {
	return JobConfig{Name: "test", SourceDir: m.root, StorageType: "s3", Retention: 1,
		S3: S3Config{Endpoint: f.server.URL, Bucket: "bucket", Prefix: "/备份/site +1/", AccessKeyID: "test-key", SecretAccessKey: "test-secret", SessionToken: "test-token"}}
}

func TestS3BackupLifecycle(t *testing.T) {
	f := newS3Fixture(t)
	m := testManager(t)
	file := filepath.Join(m.root, "hello.txt")
	if err := os.WriteFile(file, []byte("original content"), 0o600); err != nil {
		t.Fatal(err)
	}
	j, err := m.Save(fixtureJob(m, f))
	if err != nil {
		t.Fatal(err)
	}
	if skipped, err := m.doBackup(j, false); err != nil || skipped {
		t.Fatalf("backup: skipped=%v, err=%v", skipped, err)
	}
	if skipped, err := m.doBackup(j, false); err != nil || !skipped {
		t.Fatalf("unchanged backup: skipped=%v, err=%v", skipped, err)
	}
	// 新管理器从数据库重新加载,模拟进程重启。
	m = New(m.db, m.root)
	j = m.Get(j.ID)
	if j == nil || j.StorageType != "s3" || j.S3.Region != "auto" || j.LastFP == "" || j.S3.SessionToken != "test-token" {
		t.Fatalf("S3 config/fingerprint not persisted: %+v", j)
	}
	var name string
	for key := range f.snapshot() {
		if strings.HasSuffix(key, ".tar.gz") {
			name = filepath.Base(key)
		}
	}
	if name == "" || len(f.snapshot()) != 2 {
		t.Fatalf("missing archive/metadata: %v", f.snapshot())
	}
	// 同前缀的子目录、相似前缀和非快照对象均不能被列出或轮转。
	f.set(j.S3.Prefix+"/nested/backup-20000101-000000.tar.gz", []byte("nested"))
	f.set(j.S3.Prefix+"-other/backup-20000101-000000.tar.gz", []byte("other"))
	f.set(j.S3.Prefix+"/notes.txt", []byte("keep"))
	h := NewHandlers(m)
	w := httptest.NewRecorder()
	h.Snapshots(w, httptest.NewRequest(http.MethodGet, "/?id="+j.ID, nil))
	var snaps []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &snaps); err != nil || w.Code != http.StatusOK || len(snaps) != 1 || snaps[0].Name != name || snaps[0].Size == 0 || f.listCalls() < 2 {
		t.Fatalf("paginated snapshots: status=%d, body=%s, err=%v", w.Code, w.Body, err)
	}
	w = httptest.NewRecorder()
	h.Download(w, httptest.NewRequest(http.MethodGet, "/?id="+j.ID+"&snapshot="+url.QueryEscape(name), nil))
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), f.snapshot()[j.S3.Prefix+"/"+name]) {
		t.Fatalf("download failed: %d", w.Code)
	}
	if err := os.WriteFile(file, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.RestoreLatest(j.ID); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "original content" {
		t.Fatalf("restored content=%q, err=%v", b, err)
	}
	if err := m.RestoreSnapshot(j.ID, name); err != nil {
		t.Fatalf("explicit restore: %v", err)
	}
	old := j.S3.Prefix + "/backup-20000101-000000"
	f.set(old+".tar.gz", []byte("old"))
	f.set(old+".json", []byte("{}"))
	if err := m.Rotate(j.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.snapshot()[old+".tar.gz"]; ok {
		t.Fatal("old archive not removed")
	}
	if _, ok := f.snapshot()[old+".json"]; ok {
		t.Fatal("old metadata not removed")
	}
	if len(f.snapshot()) != 5 {
		t.Fatalf("rotation changed unrelated objects: %d remain", len(f.snapshot()))
	}
	// 哈希不匹配时不能覆盖本地内容。
	f.set(j.S3.Prefix+"/"+name, []byte("corrupt"))
	if err := m.RestoreSnapshot(j.ID, name); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("corrupt archive accepted: %v", err)
	}
}

func TestS3MultipartUpload(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%v", fail), func(t *testing.T) {
			var mu sync.Mutex
			var total int64
			var parts int
			var completed, aborted bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/xml")
				if r.Header.Get("X-Amz-Checksum-Algorithm") != "" || r.Header.Get("X-Amz-Sdk-Checksum-Algorithm") != "" || strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
					t.Error("multipart upload uses R2-incompatible checksum headers or encoding")
				}
				switch {
				case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
					fmt.Fprint(w, `<InitiateMultipartUploadResult><UploadId>test-upload</UploadId></InitiateMultipartUploadResult>`)
				case r.Method == http.MethodPut && r.URL.Query().Get("uploadId") == "test-upload":
					parts++
					n, err := io.Copy(io.Discard, r.Body)
					if err != nil || n != r.ContentLength || n <= 0 {
						t.Errorf("invalid multipart body: size=%d, contentLength=%d, err=%v", n, r.ContentLength, err)
					}
					total += n
					if fail && r.URL.Query().Get("partNumber") == "2" {
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>test failure</Message></Error>`)
						return
					}
					w.Header().Set("ETag", `"part-etag"`)
				case r.Method == http.MethodPost && r.URL.Query().Get("uploadId") == "test-upload":
					completed = true
					var body struct {
						Parts []struct {
							Number int `xml:"PartNumber"`
						} `xml:"Part"`
					}
					if err := xml.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Parts) != 2 || body.Parts[0].Number != 1 || body.Parts[1].Number != 2 {
						t.Errorf("invalid completed parts: %+v, err=%v", body, err)
					}
					fmt.Fprint(w, `<CompleteMultipartUploadResult><Bucket>bucket</Bucket><Key>large.tar.gz</Key><ETag>"final-etag"</ETag></CompleteMultipartUploadResult>`)
				case r.Method == http.MethodDelete && r.URL.Query().Get("uploadId") == "test-upload":
					aborted = true
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected multipart request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			f, err := os.CreateTemp(t.TempDir(), "multipart-*")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			const size = (16 << 20) + 1024
			if err := f.Truncate(size); err != nil {
				t.Fatal(err)
			}
			c, err := newStorage(JobConfig{StorageType: "s3", S3: S3Config{Endpoint: srv.URL, Bucket: "bucket", AccessKeyID: "key", SecretAccessKey: "secret"}})
			if err != nil {
				t.Fatal(err)
			}
			err = c.put("large.tar.gz", f, size)
			mu.Lock()
			defer mu.Unlock()
			if (err != nil) != fail || parts != 2 || total != size || completed == fail || aborted != fail {
				t.Fatalf("multipart: err=%v, parts=%d, total=%d, completed=%v, aborted=%v", err, parts, total, completed, aborted)
			}
		})
	}
}

func TestS3MissingDownload(t *testing.T) {
	m := testManager(t)
	f := newS3Fixture(t)
	j, err := m.Save(fixtureJob(m, f))
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	NewHandlers(m).Download(w, httptest.NewRequest(http.MethodGet, "/?id="+j.ID+"&snapshot=backup-20000101-000000.tar.gz", nil))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("missing object reported as successful download: status=%d, body=%s", w.Code, w.Body)
	}
}

func TestDestinationChangesResetFingerprint(t *testing.T) {
	m := testManager(t)
	f := newS3Fixture(t)
	j, err := m.Save(fixtureJob(m, f))
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"credentials", "prefix", "bucket", "endpoint", "storageType"} {
		t.Run(target, func(t *testing.T) {
			m.updateFingerprint(j.ID, "saved-fingerprint")
			c := m.Get(j.ID).JobConfig
			c.LastFP = "client-supplied-fingerprint"
			switch target {
			case "credentials":
				c.S3.SecretAccessKey = "rotated-secret"
			case "prefix":
				c.S3.Prefix = "new-prefix"
			case "bucket":
				c.S3.Bucket = "new-bucket"
			case "endpoint":
				c.S3.Endpoint = "https://other.example.com"
			case "storageType":
				c.StorageType = "webdav"
				c.WebDAVURL = "https://dav.example.com/backups"
			}
			updated, err := m.Save(c)
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if target == "credentials" {
				want = "saved-fingerprint"
			}
			if updated.LastFP != want || New(m.db, m.root).Get(j.ID).LastFP != want {
				t.Fatalf("wrong persisted fingerprint: %q, want %q", updated.LastFP, want)
			}
		})
	}
}

func TestInvalidStorageConfig(t *testing.T) {
	m := testManager(t)
	for _, body := range []string{
		`{"storageType":"unknown"}`,
		`{"storageType":"webdav","webdavUrl":"file:///tmp/backup"}`,
		`{"storageType":"s3","s3":{"endpoint":"invalid","bucket":"bucket","accessKeyId":"key","secretAccessKey":"secret"}}`,
		`{"storageType":"s3","s3":{"endpoint":"https://s3.example.com/bucket","bucket":"bucket","accessKeyId":"key","secretAccessKey":"secret"}}`,
		`{"storageType":"s3","s3":{"bucket":"bucket"}}`,
		`{"storageType":"s3","s3":{"bucket":"bucket","prefix":"a/../b","accessKeyId":"key","secretAccessKey":"secret"}}`,
	} {
		w := httptest.NewRecorder()
		NewHandlers(m).Save(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("invalid config %s: status=%d, body=%s", body, w.Code, w.Body)
		}
	}
	j, err := m.Save(JobConfig{Name: "legacy", SourceDir: m.root, WebDAVURL: "https://dav.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	j.Running = true
	if _, err := m.Save(j.JobConfig); !errors.Is(err, ErrBusy) {
		t.Fatalf("busy task accepted config change: %v", err)
	}
}

func TestLegacyWebDAVJob(t *testing.T) {
	m := testManager(t)
	_, err := m.db.Exec(`INSERT INTO backup_jobs(id,name,source_dir,webdav_url,webdav_user,webdav_password,created_at)
		VALUES(?,?,?,?,?,?,?)`, "legacy", "legacy", m.root, "https://dav.example.com", "user", "pass", "2026-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	j := New(m.db, m.root).Get("legacy")
	if j == nil || j.StorageType != "webdav" || j.WebDAVUser != "user" {
		t.Fatalf("legacy job not loaded: %+v", j)
	}
	c, err := newStorage(j.JobConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.(*webdavClient); !ok {
		t.Fatalf("legacy job uses %T", c)
	}
	// PROPFIND 仍识别集合、文件长度与绝对 href。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		if r.Method != "PROPFIND" || r.Header.Get("Depth") != "1" || user != "user" || pass != "pass" {
			t.Errorf("invalid WebDAV request: %s", r.Method)
		}
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, `<D:multistatus xmlns:D="DAV:"><D:response><D:href>/backups/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response><D:response><D:href>/backups/backup-20260101-000000.tar.gz</D:href><D:propstat><D:prop><D:getcontentlength>123</D:getcontentlength></D:prop></D:propstat></D:response></D:multistatus>`)
	}))
	defer srv.Close()
	j.WebDAVURL = srv.URL + "/backups"
	c, err = newStorage(j.JobConfig)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := c.list("")
	if err != nil || len(entries) != 2 || !entries[0].IsDir || entries[1].Size != 123 || c.rel(entries[1].Href) != "backup-20260101-000000.tar.gz" {
		t.Fatalf("WebDAV listing: %+v, err=%v", entries, err)
	}
}

func TestConnectionS3Draft(t *testing.T) {
	for _, populated := range []bool{false, true} {
		t.Run(fmt.Sprintf("populated=%v", populated), func(t *testing.T) {
			f := newS3Fixture(t)
			if populated {
				f.set("备份/site +1/first.txt", []byte("first"))
				f.set("备份/site +1/second.txt", []byte("second"))
			}
			config := fixtureJob(&Manager{}, f)
			config.Name = ""
			config.Schedule = "not-a-cron"
			body, err := json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			before := f.snapshot()
			w := httptest.NewRecorder()
			// 无管理器也能测试草稿,不要求任务名称、来源目录或合法定时。
			NewHandlers(nil).TestConnection(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
			var result struct {
				OK      bool   `json:"ok"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != http.StatusOK || !result.OK || result.Message == "" {
				t.Fatalf("draft connection: status=%d, body=%s, err=%v", w.Code, w.Body, err)
			}
			if f.listCalls() != 1 {
				t.Fatalf("connection test paginated the entire bucket: %d calls", f.listCalls())
			}
			after := f.snapshot()
			if len(before) != len(after) {
				t.Fatal("connection test changed remote objects")
			}
			for key, value := range before {
				if !bytes.Equal(value, after[key]) {
					t.Fatalf("connection test changed %s", key)
				}
			}
			if strings.Contains(w.Body.String(), config.S3.SecretAccessKey) {
				t.Fatal("connection result exposed credentials")
			}
		})
	}
}

func TestConnectionWebDAVDraft(t *testing.T) {
	for _, status := range []int{http.StatusMultiStatus, http.StatusUnauthorized} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, pass, _ := r.BasicAuth()
				if r.Method != "PROPFIND" || r.URL.Path != "/backups/" || r.Header.Get("Depth") != "1" || user != "user" || pass != "pass" {
					t.Errorf("invalid connection request: %s %s", r.Method, r.URL)
				}
				w.WriteHeader(status)
				if status == http.StatusMultiStatus {
					fmt.Fprint(w, `<D:multistatus xmlns:D="DAV:"/>`)
				}
			}))
			defer srv.Close()
			body, _ := json.Marshal(JobConfig{WebDAVURL: srv.URL + "/backups/", WebDAVUser: "user", WebDAVPass: "pass"})
			w := httptest.NewRecorder()
			NewHandlers(nil).TestConnection(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
			want := http.StatusOK
			if status == http.StatusUnauthorized {
				want = http.StatusBadGateway // 远端 401 不能让前端误认为本站登录过期。
			}
			if w.Code != want {
				t.Fatalf("status=%d, want=%d, body=%s", w.Code, want, w.Body)
			}
		})
	}
}

func TestConnectionErrors(t *testing.T) {
	for _, body := range []string{`{`, `{}`, `{"storageType":"s3","s3":{"bucket":"bucket"}}`} {
		w := httptest.NewRecorder()
		NewHandlers(nil).TestConnection(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("invalid draft returned %d: %s", w.Code, w.Body)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>access denied</Message></Error>`)
	}))
	defer srv.Close()
	config := JobConfig{StorageType: "s3", S3: S3Config{Endpoint: srv.URL, Bucket: "bucket", AccessKeyID: "key", SecretAccessKey: "secret"}}
	body, _ := json.Marshal(config)
	w := httptest.NewRecorder()
	NewHandlers(nil).TestConnection(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "access denied") {
		t.Fatalf("remote access failure lost: status=%d, body=%s", w.Code, w.Body)
	}
	for _, storageType := range []string{"webdav", "s3"} {
		config.StorageType = storageType
		config.WebDAVURL = srv.URL
		body, _ := json.Marshal(config)
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		w := httptest.NewRecorder()
		NewHandlers(nil).TestConnection(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)).WithContext(ctx))
		cancel()
		if w.Code != http.StatusGatewayTimeout {
			t.Errorf("%s ignored request deadline: status=%d, body=%s", storageType, w.Code, w.Body)
		}
	}
}

func TestConnectionWebDAVBodyTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, `<D:multistatus xmlns:D="DAV:">`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	body, _ := json.Marshal(JobConfig{WebDAVURL: srv.URL})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	w := httptest.NewRecorder()
	NewHandlers(nil).TestConnection(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)).WithContext(ctx))
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("stalled response body did not time out: status=%d, body=%s", w.Code, w.Body)
	}
}
