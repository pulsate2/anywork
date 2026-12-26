package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
)

var ErrBadConfig = errors.New("备份配置无效")

type remoteEntry struct {
	Href  string
	Size  int64
	IsDir bool
}

// remoteStorage 的路径均相对于任务配置的远端目录或对象前缀。
type remoteStorage interface {
	testConnection(context.Context) error
	ensureDir(string) error
	list(string) ([]remoteEntry, error)
	put(string, io.Reader, int64) error
	get(string, int64) (io.ReadCloser, error)
	del(string) error
	rel(string) string
}

type S3Config struct {
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region"`
	Bucket          string `json:"bucket"`
	Prefix          string `json:"prefix"`
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	SessionToken    string `json:"sessionToken"`
}

func normalizeStorage(c *JobConfig) {
	if c.StorageType == "" {
		c.StorageType = "webdav"
	}
	c.WebDAVURL = strings.TrimRight(strings.TrimSpace(c.WebDAVURL), "/")
	c.S3.Endpoint = strings.TrimRight(strings.TrimSpace(c.S3.Endpoint), "/")
	c.S3.Bucket = strings.TrimSpace(c.S3.Bucket)
	c.S3.Prefix = strings.Trim(strings.TrimSpace(c.S3.Prefix), "/")
	c.S3.Region = strings.TrimSpace(c.S3.Region)
	if c.S3.Region == "" {
		c.S3.Region = "us-east-1"
		if c.S3.Endpoint != "" {
			c.S3.Region = "auto"
		}
	}
	c.S3.AccessKeyID = strings.TrimSpace(c.S3.AccessKeyID)
}

func validateStorage(c JobConfig) error {
	validURL := func(raw string) bool {
		u, err := url.Parse(raw)
		return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
	}
	switch c.StorageType {
	case "webdav":
		if !validURL(c.WebDAVURL) {
			return fmt.Errorf("%w: 请填写有效的 WebDAV HTTP(S) 地址", ErrBadConfig)
		}
	case "s3":
		if c.S3.Endpoint != "" && !validURL(c.S3.Endpoint) {
			return fmt.Errorf("%w: S3 Endpoint 必须是有效的 HTTP(S) 地址", ErrBadConfig)
		}
		if u, err := url.Parse(c.S3.Endpoint); err == nil && u.Path != "" && u.Path != "/" {
			return fmt.Errorf("%w: S3 Endpoint 仅填写服务地址,目录请使用对象前缀", ErrBadConfig)
		}
		if c.S3.Bucket == "" || strings.ContainsAny(c.S3.Bucket, "/\\?#") || c.S3.AccessKeyID == "" || strings.TrimSpace(c.S3.SecretAccessKey) == "" {
			return fmt.Errorf("%w: S3 Bucket、Access Key ID 和 Secret Access Key 必填, Bucket 仅填写名称", ErrBadConfig)
		}
		for _, segment := range strings.Split(c.S3.Prefix, "/") {
			if segment == "." || segment == ".." {
				return fmt.Errorf("%w: S3 前缀不能包含 . 或 .. 路径段", ErrBadConfig)
			}
		}
	default:
		return fmt.Errorf("%w: 不支持的存储方式 %q", ErrBadConfig, c.StorageType)
	}
	return nil
}

func newStorage(c JobConfig) (remoteStorage, error) {
	normalizeStorage(&c)
	if err := validateStorage(c); err != nil {
		return nil, err
	}
	if c.StorageType == "s3" {
		return newS3(c.S3)
	}
	return newWebdav(c.WebDAVURL, c.WebDAVUser, c.WebDAVPass), nil
}

func sameDestination(a, b JobConfig) bool {
	normalizeStorage(&a)
	normalizeStorage(&b)
	if a.StorageType != b.StorageType {
		return false
	}
	if a.StorageType == "s3" {
		return a.S3.Endpoint == b.S3.Endpoint && a.S3.Region == b.S3.Region && a.S3.Bucket == b.S3.Bucket && a.S3.Prefix == b.S3.Prefix
	}
	return a.WebDAVURL == b.WebDAVURL && a.WebDAVUser == b.WebDAVUser
}
