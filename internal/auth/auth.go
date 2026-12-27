// Package auth 实现单密码鉴权:登录限速、密码验证、HMAC 签名 Cookie。
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	cookieName   = "lr_session"
	cookieMaxAge = 24 * 3600
)

// ErrInvalid 表示凭据无效。
var ErrInvalid = errors.New("invalid credentials")

// Store 持有签名密钥,负责签发/校验会话 Cookie 与密码哈希。
type Store struct {
	mu           sync.Mutex
	signKey      []byte
	passwordHash string
	// 登录限速:按客户端 IP 的失败计数窗口
	attempts map[string]*attempt
	lockTTL  time.Duration
}

type attempt struct {
	fails    int
	firstAt  time.Time
	lockedAt time.Time
}

const (
	maxFails        = 5
	lockWindow      = time.Minute // 失败计数窗口
	lockDuration    = time.Minute // 达到上限后锁定时长
	fixedSignKeyLen = 32          // 签名密钥长度
)

type sessionSecret struct {
	SignKey      []byte `json:"sign_key"`
	PasswordHash string `json:"password_hash"`
}

// New 初始化密码哈希与签名密钥。secretFile 非空则持久化到该文件(0600)。
// 同密码重启复用密钥;密码变更或从旧版密钥文件升级时轮换密钥,使旧会话失效。
func New(secretFile, password string) (*Store, error) {
	if password == "" {
		return nil, errors.New("password is required")
	}
	if len(password) > 72 {
		return nil, bcrypt.ErrPasswordTooLong
	}
	s := &Store{
		attempts: map[string]*attempt{},
		lockTTL:  lockDuration,
	}
	if err := s.loadOrCreateKey(secretFile, password); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) loadOrCreateKey(secretFile, password string) error {
	if secretFile != "" {
		b, err := os.ReadFile(secretFile)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		// 旧版文件仅有 32 字节密钥,无法确认密码是否变更,升级时统一轮换。
		if err == nil && len(b) != fixedSignKeyLen {
			var saved sessionSecret
			if err := json.Unmarshal(b, &saved); err != nil {
				return err
			}
			if len(saved.SignKey) != fixedSignKeyLen {
				return errors.New("invalid session signing key")
			}
			if VerifyPassword(saved.PasswordHash, password) {
				s.signKey = saved.SignKey
				s.passwordHash = saved.PasswordHash
				return nil
			}
		}
	}
	var err error
	s.passwordHash, err = HashPassword(password)
	if err != nil {
		return err
	}
	s.signKey = make([]byte, fixedSignKeyLen)
	if _, err := rand.Read(s.signKey); err != nil {
		return err
	}
	if secretFile != "" {
		b, err := json.Marshal(sessionSecret{SignKey: s.signKey, PasswordHash: s.passwordHash})
		if err != nil {
			return err
		}
		if err := writeSecret(secretFile, b); err != nil {
			return err
		}
	}
	return nil
}

// HashPassword 生成 bcrypt 密码哈希。
func HashPassword(password string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(b), err
}

// VerifyPassword 恒定时间比较 bcrypt 哈希。
func VerifyPassword(hash, password string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// CheckLogin 校验密码,并做限速。通过后签发新的签名令牌。
func (s *Store) CheckLogin(ip, password string) (string, error) {
	if !s.allow(ip) {
		return "", ErrInvalid
	}
	if !VerifyPassword(s.passwordHash, password) {
		s.recordFail(ip)
		return "", ErrInvalid
	}
	s.recordSuccess(ip)
	return s.newToken(ip), nil
}

// middleware:校验会话 Cookie。

// NewCookie 签发会话 Cookie(防篡改 token,HttpOnly,SameSite=Strict)。
func (s *Store) NewCookie(token string) *http.Cookie {
	return &http.Cookie{
		Name:     cookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   cookieMaxAge,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   false, // 默认反代层终止 TLS,见 DESIGN 第 7 节
	}
}

// ClearCookie 返回清除会话的 Cookie。
func ClearCookie() *http.Cookie {
	return &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
}

// Middleware 校验请求中的会话 Cookie;未通过则 401。
func (s *Store) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookieName)
		if err != nil || !s.valid(c.Value) {
			http.SetCookie(w, ClearCookie())
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// valid 校验令牌签名与时效。
func (s *Store) valid(token string) bool {
	parts := splitToken(token)
	if len(parts) != 3 {
		return false
	}
	ip, expHex, sigHex := parts[0], parts[1], parts[2]
	exp, err := strconv.ParseInt(expHex, 16, 64)
	if err != nil || exp < time.Now().Unix() {
		return false
	}
	want := s.sign([]byte(ip + "|" + expHex))
	got, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	return hmac.Equal(want, got)
}

func (s *Store) newToken(ip string) string {
	exp := time.Now().Add(cookieMaxAge * time.Second).Unix()
	expHex := strconv.FormatInt(exp, 16)
	payload := ip + "|" + expHex
	sig := s.sign([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload + "|" + hex.EncodeToString(sig)))
}

func (s *Store) sign(b []byte) []byte {
	m := hmac.New(sha256.New, s.signKey)
	m.Write(b)
	return m.Sum(nil)
}

func splitToken(token string) []string {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil
	}
	// payload|sig
	s := string(raw)
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '|' {
			payload, sig := s[:i], s[i+1:]
			parts := splitN(payload, "|", 2)
			if len(parts) != 2 {
				return nil
			}
			return []string{parts[0], parts[1], sig}
		}
	}
	return nil
}

func splitN(s, sep string, n int) []string {
	for i := 0; i < len(s); i++ {
		if s[i] == sep[0] {
			return []string{s[:i], s[i+1:]}
		}
	}
	return []string{s}
}

// ---- 限速 ----

func (s *Store) allow(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.attempts[ip]
	if a == nil {
		return true
	}
	if !a.lockedAt.IsZero() {
		if time.Since(a.lockedAt) > s.lockTTL {
			delete(s.attempts, ip)
			return true
		}
		return false
	}
	if time.Since(a.firstAt) > lockWindow {
		delete(s.attempts, ip)
		return true
	}
	return a.fails < maxFails
}

func (s *Store) recordFail(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.attempts[ip]
	if a == nil {
		a = &attempt{firstAt: time.Now()}
		s.attempts[ip] = a
	}
	a.fails++
	if a.fails >= maxFails {
		a.lockedAt = time.Now()
	}
}

func (s *Store) recordSuccess(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.attempts, ip)
}

// ---- 密钥文件 ----

// 密钥与密码哈希一起原子替换,避免中断时留下不匹配的状态。
func writeSecret(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".session-key-*")
	if err != nil {
		return err
	}
	defer func() {
		f.Close()
		os.Remove(f.Name())
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
