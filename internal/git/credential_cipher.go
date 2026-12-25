package git

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type savedCredential struct {
	Username  string `json:"username"`
	Password  string `json:"password"`
	TokenOnly bool   `json:"tokenOnly"`
}

// 浏览器只保存密文。独立的 AES-256 密钥留在程序数据目录,不发送给浏览器,
// 也不落盘保存任何账号或 Token。普通 HTTP 访问同样可用。
type credentialCipher struct {
	mu      sync.Mutex
	keyFile string
	aead    cipher.AEAD
}

func (c *credentialCipher) cipher() (cipher.AEAD, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.aead != nil {
		return c.aead, nil
	}
	if c.keyFile == "" {
		return nil, errors.New("未配置凭据加密密钥文件")
	}
	key, err := os.ReadFile(c.keyFile)
	if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return nil, err
		}
		if err = os.MkdirAll(filepath.Dir(c.keyFile), 0700); err != nil {
			return nil, err
		}
		f, createErr := os.OpenFile(c.keyFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(createErr, os.ErrExist) {
			key, err = os.ReadFile(c.keyFile)
		} else if createErr != nil {
			return nil, createErr
		} else {
			_, err = f.Write(key)
			closeErr := f.Close()
			if err == nil {
				err = closeErr
			}
			if err != nil {
				_ = os.Remove(c.keyFile)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("凭据加密密钥文件无效")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	c.aead, err = cipher.NewGCM(block)
	return c.aead, err
}

func credentialAAD(scope string) []byte {
	return []byte("lightremote.git.credentials.v1\x00" + scope)
}

func (c *credentialCipher) seal(scope string, value savedCredential) (string, error) {
	aead, err := c.cipher()
	if err != nil {
		return "", err
	}
	plain, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, plain, credentialAAD(scope))
	return "v1." + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (c *credentialCipher) open(scope, sealed string) (savedCredential, error) {
	var value savedCredential
	if !strings.HasPrefix(sealed, "v1.") {
		return value, errors.New("保存的凭据版本无效,请重新输入")
	}
	aead, err := c.cipher()
	if err != nil {
		return value, err
	}
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(sealed, "v1."))
	if err != nil || len(data) < aead.NonceSize()+aead.Overhead() {
		return value, errors.New("保存的凭据无效,请重新输入")
	}
	nonce := data[:aead.NonceSize()]
	plain, err := aead.Open(nil, nonce, data[aead.NonceSize():], credentialAAD(scope))
	if err != nil {
		return value, errors.New("无法解密保存的凭据,请重新输入")
	}
	if err := json.Unmarshal(plain, &value); err != nil {
		return savedCredential{}, fmt.Errorf("保存的凭据内容无效: %w", err)
	}
	return value, nil
}
