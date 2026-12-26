package backup

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type s3Client struct {
	api    *minio.Client
	bucket string
	prefix string
}

func newS3(c S3Config) (*s3Client, error) {
	endpoint := c.Endpoint
	if endpoint == "" {
		endpoint = "https://s3.amazonaws.com"
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("%w: S3 Endpoint: %v", ErrBadConfig, err)
	}
	api, err := minio.New(u.Host, &minio.Options{
		Region:       c.Region,
		Creds:        credentials.NewStaticV4(c.AccessKeyID, c.SecretAccessKey, c.SessionToken),
		Secure:       u.Scheme == "https",
		Transport:    newStorageHTTPClient().Transport,
		BucketLookup: minio.BucketLookupPath,
		MaxRetries:   3,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: S3 客户端: %v", ErrBadConfig, err)
	}
	return &s3Client{api: api, bucket: c.Bucket, prefix: c.Prefix}, nil
}

func (c *s3Client) key(name string) string {
	return remotePath(c.prefix, strings.Trim(name, "/"))
}

// Bucket 由用户预先创建;对象存储无需创建目录或申请建桶权限。
func (c *s3Client) ensureDir(string) error { return nil }

func (c *s3Client) listPrefix(dir string) string {
	prefix := strings.TrimSuffix(c.key(dir), "/")
	if prefix != "" {
		prefix += "/"
	}
	return prefix
}

func (c *s3Client) testConnection(ctx context.Context) error {
	// 只取第一页的首个条目,空桶/空前缀同样算成功。
	for obj := range c.api.ListObjectsIter(ctx, c.bucket, minio.ListObjectsOptions{Prefix: c.listPrefix(""), MaxKeys: 1}) {
		if obj.Err != nil {
			return obj.Err
		}
		break
	}
	return ctx.Err()
}

func (c *s3Client) list(dir string) ([]remoteEntry, error) {
	prefix := c.listPrefix(dir)
	ctx, cancel := ctxOp()
	defer cancel()
	entries := []remoteEntry{}
	// 分页由库处理;非递归列表与 WebDAV 的 Depth: 1 保持一致。
	for obj := range c.api.ListObjectsIter(ctx, c.bucket, minio.ListObjectsOptions{Prefix: prefix}) {
		if obj.Err != nil {
			return nil, fmt.Errorf("S3 列表: %w", obj.Err)
		}
		if !strings.HasPrefix(obj.Key, prefix) || strings.Contains(strings.TrimPrefix(obj.Key, prefix), "/") || obj.Key == prefix {
			continue
		}
		entries = append(entries, remoteEntry{Href: c.rel(obj.Key), Size: obj.Size})
	}
	return entries, ctx.Err()
}

func (c *s3Client) put(name string, r io.Reader, size int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), bodyTimeout(size))
	defer cancel()
	// 分片、重试及失败清理由库处理;限制为单路上传。
	partSize := uint64(16 << 20)
	if size > int64(partSize)*10000 {
		partSize = 0 // 超大快照交给库按 10000 分片上限自动选择大小。
	}
	_, err := c.api.PutObject(ctx, c.bucket, c.key(name), r, size, minio.PutObjectOptions{
		NumThreads: 1, PartSize: partSize,
		// 兼容 R2 和 HTTP 端点,用 Content-MD5 避免 aws-chunked 编码。
		DisableContentSha256: true, SendContentMd5: true,
	})
	if err != nil {
		return fmt.Errorf("S3 上传 %s: %w", name, err)
	}
	return nil
}

func (c *s3Client) get(name string, size int64) (io.ReadCloser, error) {
	ctx, cancel := context.WithTimeout(context.Background(), bodyTimeout(size))
	// Core.GetObject 立即发送请求,让不存在或无权限在 HTTP 响应头发出前报错。
	core := minio.Core{Client: c.api}
	rc, _, _, err := core.GetObject(ctx, c.bucket, c.key(name), minio.GetObjectOptions{})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("S3 下载 %s: %w", name, err)
	}
	return bodyReader{ReadCloser: rc, cancel: cancel}, nil
}

func (c *s3Client) del(name string) error {
	ctx, cancel := ctxOp()
	defer cancel()
	err := c.api.RemoveObject(ctx, c.bucket, c.key(name), minio.RemoveObjectOptions{})
	if err != nil {
		return fmt.Errorf("S3 删除 %s: %w", name, err)
	}
	return nil
}

func (c *s3Client) rel(key string) string {
	if c.prefix != "" {
		return strings.TrimPrefix(key, c.prefix+"/")
	}
	return key
}
