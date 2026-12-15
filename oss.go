package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
)

const (
	defaultAttachmentTTLMinutes = 1440  // 24 小时
	minAttachmentTTLMinutes     = 5     // 5 分钟
	maxOSSTTLMinutes            = 10080 // 7 天（阿里云 OSS V4 预签名 GET 上限）
	maxCDNTTLMinutes            = 43200 // 30 天（阿里云 CDN Type-A 鉴权上限）

	defaultMaxAttachmentMB = 50
	minAttachmentMB        = 1
	maxAttachmentMB        = 200
)

var unsafeFilenameChars = regexp.MustCompile(`[^\p{L}\p{N}._\-()+ ]+`)

type ossConfig struct {
	Bucket           string
	Region           string
	Endpoint         string // 服务端上传使用的 Endpoint（同机推荐阿里云内网 Endpoint）
	PublicEndpoint   string // 直连 OSS 预签名 GET 使用的公网 Endpoint
	AccessKeyID      string
	AccessKeySecret  string
	ECSRAMRole       string
	CDNDomain        string
	CDNAuthKey       string
	CDNAuthTTL       time.Duration
	AttachmentPrefix string
	DefaultMaxFileMB int
}

func (c ossConfig) enabled() bool {
	return strings.TrimSpace(c.Bucket) != ""
}

func (c ossConfig) cdnEnabled() bool {
	return strings.TrimSpace(c.CDNDomain) != ""
}

type objectStorage interface {
	Enabled() bool
	CDNEnabled() bool
	CDNDomain() string
	Prefix() string
	MaxTTLMinutes() int
	PutPrivate(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
	SignDownload(ctx context.Context, key, fileName string, ttl time.Duration) (string, time.Time, error)
	Delete(ctx context.Context, key string) error
	// GetObject reads a private object, failing with errObjectTooLarge beyond maxBytes
	// and errNotFound when the key does not exist.
	GetObject(ctx context.Context, key string, maxBytes int64) ([]byte, error)
}

var errObjectTooLarge = errors.New("object too large")

type disabledObjectStorage struct{}

func (disabledObjectStorage) Enabled() bool      { return false }
func (disabledObjectStorage) CDNEnabled() bool   { return false }
func (disabledObjectStorage) CDNDomain() string  { return "" }
func (disabledObjectStorage) Prefix() string     { return "photolib-mail/attachments/" }
func (disabledObjectStorage) MaxTTLMinutes() int { return maxOSSTTLMinutes }
func (disabledObjectStorage) PutPrivate(context.Context, string, io.Reader, int64, string) error {
	return errors.New("未配置阿里云 OSS，暂不支持文件上传，请在 .env 中配置 OSS_BUCKET 与 OSS_REGION 等参数")
}
func (disabledObjectStorage) SignDownload(context.Context, string, string, time.Duration) (string, time.Time, error) {
	return "", time.Time{}, errors.New("未配置阿里云 OSS")
}
func (disabledObjectStorage) Delete(context.Context, string) error {
	return errors.New("未配置阿里云 OSS")
}
func (disabledObjectStorage) GetObject(context.Context, string, int64) ([]byte, error) {
	return nil, errors.New("未配置阿里云 OSS")
}

type aliyunOSSStorage struct {
	bucket       string
	prefix       string
	uploadClient *oss.Client
	signClient   *oss.Client
	cdnDomain    string
	cdnAuthKey   string
	cdnAuthTTL   time.Duration
}

func newObjectStorage(cfg ossConfig) (objectStorage, error) {
	if !cfg.enabled() {
		return disabledObjectStorage{}, nil
	}
	if strings.TrimSpace(cfg.Region) == "" {
		return nil, errors.New("配置 OSS_BUCKET 时必须同时配置 OSS_REGION")
	}
	if cfg.cdnEnabled() && strings.TrimSpace(cfg.CDNAuthKey) == "" {
		return nil, errors.New("启用 OSS_CDN_DOMAIN 时必须配置 OSS_CDN_AUTH_KEY，防止私有 Bucket 匿名暴露")
	}
	var provider credentials.CredentialsProvider
	if strings.TrimSpace(cfg.ECSRAMRole) != "" {
		if cfg.AccessKeyID != "" || cfg.AccessKeySecret != "" {
			return nil, errors.New("OSS_ECS_RAM_ROLE 与 OSS_ACCESS_KEY_ID/SECRET 不能同时配置")
		}
		provider = credentials.NewEcsRoleCredentialsProvider(credentials.EcsRamRole(strings.TrimSpace(cfg.ECSRAMRole)))
	} else {
		if cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" {
			return nil, errors.New("配置 OSS 时需要填写 OSS_ECS_RAM_ROLE 或同时填写 OSS_ACCESS_KEY_ID 与 OSS_ACCESS_KEY_SECRET")
		}
		provider = credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.AccessKeySecret)
	}

	uploadCfg := oss.LoadDefaultConfig().
		WithRegion(strings.TrimSpace(cfg.Region)).
		WithCredentialsProvider(provider)
	if ep := strings.TrimSpace(cfg.Endpoint); ep != "" {
		uploadCfg = uploadCfg.WithEndpoint(ep)
	}

	signCfg := oss.LoadDefaultConfig().
		WithRegion(strings.TrimSpace(cfg.Region)).
		WithCredentialsProvider(provider)
	if pub := strings.TrimSpace(cfg.PublicEndpoint); pub != "" {
		signCfg = signCfg.WithEndpoint(pub)
	}

	prefix := strings.Trim(strings.TrimSpace(cfg.AttachmentPrefix), "/")
	if prefix == "" {
		prefix = "photolib-mail/attachments"
	}
	cdnTTL := cfg.CDNAuthTTL
	if cdnTTL < time.Second {
		cdnTTL = 1800 * time.Second
	}

	return &aliyunOSSStorage{
		bucket:       strings.TrimSpace(cfg.Bucket),
		prefix:       prefix + "/",
		uploadClient: oss.NewClient(uploadCfg),
		signClient:   oss.NewClient(signCfg),
		cdnDomain:    strings.TrimRight(strings.TrimSpace(cfg.CDNDomain), "/"),
		cdnAuthKey:   strings.TrimSpace(cfg.CDNAuthKey),
		cdnAuthTTL:   cdnTTL,
	}, nil
}

func (s *aliyunOSSStorage) Enabled() bool      { return true }
func (s *aliyunOSSStorage) CDNEnabled() bool   { return s.cdnDomain != "" }
func (s *aliyunOSSStorage) CDNDomain() string  { return s.cdnDomain }
func (s *aliyunOSSStorage) Prefix() string     { return s.prefix }
func (s *aliyunOSSStorage) MaxTTLMinutes() int {
	if s.CDNEnabled() {
		return maxCDNTTLMinutes
	}
	return maxOSSTTLMinutes
}

func (s *aliyunOSSStorage) PutPrivate(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	if strings.TrimSpace(contentType) == "" {
		contentType = "application/octet-stream"
	}
	_, err := s.uploadClient.PutObject(ctx, &oss.PutObjectRequest{
		Bucket:        oss.Ptr(s.bucket),
		Key:           oss.Ptr(key),
		ContentLength: oss.Ptr(size),
		ContentType:   oss.Ptr(contentType),
		Acl:           oss.ObjectACLPrivate,
		Body:          body,
	})
	return err
}

func (s *aliyunOSSStorage) SignDownload(ctx context.Context, key, fileName string, ttl time.Duration) (string, time.Time, error) {
	if ttl < time.Minute {
		ttl = time.Minute
	}
	maxTTL := time.Duration(s.MaxTTLMinutes()) * time.Minute
	if ttl > maxTTL {
		ttl = maxTTL
	}
	expiresAt := time.Now().Add(ttl).UTC()
	if s.CDNEnabled() {
		signed, err := signAliyunCDNTypeA(s.cdnDomain, s.cdnAuthKey, s.cdnAuthTTL, key, fileName, expiresAt)
		return signed, expiresAt, err
	}
	req := &oss.GetObjectRequest{
		Bucket: oss.Ptr(s.bucket),
		Key:    oss.Ptr(key),
	}
	if strings.TrimSpace(fileName) != "" {
		req.ResponseContentDisposition = oss.Ptr(buildAttachmentDisposition(fileName))
	}
	res, err := s.signClient.Presign(ctx, req, func(o *oss.PresignOptions) {
		o.Expires = ttl
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return res.URL, expiresAt, nil
}

func (s *aliyunOSSStorage) Delete(ctx context.Context, key string) error {
	_, err := s.uploadClient.DeleteObject(ctx, &oss.DeleteObjectRequest{
		Bucket: oss.Ptr(s.bucket),
		Key:    oss.Ptr(key),
	})
	return err
}

func (s *aliyunOSSStorage) GetObject(ctx context.Context, key string, maxBytes int64) ([]byte, error) {
	res, err := s.uploadClient.GetObject(ctx, &oss.GetObjectRequest{
		Bucket: oss.Ptr(s.bucket),
		Key:    oss.Ptr(key),
	})
	if err != nil {
		var se *oss.ServiceError
		if errors.As(err, &se) && se.StatusCode == 404 {
			return nil, errNotFound
		}
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errObjectTooLarge
	}
	return data, nil
}

// signAliyunCDNTypeA matches PhotoLib's AliyunCdnUrlSigner Type-A URL auth format:
// <cdnBaseUrl><encodedPath>?[response-content-disposition=...&]auth_key=<timestamp>-0-0-<md5>
func signAliyunCDNTypeA(baseURL, authKey string, authTTL time.Duration, objectKey, downloadName string, expiresAt time.Time) (string, error) {
	encodedPath := encodeOSSPath(objectKey)
	timestamp := expiresAt.Unix() - int64(authTTL.Seconds())
	if timestamp < 0 {
		return "", errors.New("CDN 签名时间戳无效")
	}
	sstring := fmt.Sprintf("%s-%d-0-0-%s", encodedPath, timestamp, authKey)
	sum := md5.Sum([]byte(sstring))
	authParam := fmt.Sprintf("%d-0-0-%s", timestamp, hex.EncodeToString(sum[:]))

	var b strings.Builder
	b.WriteString(strings.TrimRight(baseURL, "/"))
	b.WriteString(encodedPath)
	b.WriteByte('?')
	if strings.TrimSpace(downloadName) != "" {
		disp := buildAttachmentDisposition(downloadName)
		b.WriteString("response-content-disposition=")
		b.WriteString(percentEncodeRFC3986(disp))
		b.WriteByte('&')
	}
	b.WriteString("auth_key=")
	b.WriteString(authParam)
	return b.String(), nil
}

func buildAttachmentDisposition(fileName string) string {
	clean := sanitizeFileName(fileName)
	return "attachment; filename*=UTF-8''" + percentEncodeRFC3986(clean)
}

func encodeOSSPath(objectKey string) string {
	trimmed := strings.TrimLeft(objectKey, "/")
	if trimmed == "" {
		return "/"
	}
	segments := strings.Split(trimmed, "/")
	var b strings.Builder
	for _, seg := range segments {
		b.WriteByte('/')
		b.WriteString(percentEncodeRFC3986(seg))
	}
	return b.String()
}

func percentEncodeRFC3986(value string) string {
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func sanitizeFileName(raw string) string {
	base := path.Base(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
	base = strings.Trim(base, ". ")
	base = unsafeFilenameChars.ReplaceAllString(base, "_")
	base = strings.TrimSpace(base)
	if base == "" || base == "." || base == ".." {
		return "attachment.bin"
	}
	runes := []rune(base)
	if len(runes) > 120 {
		ext := path.Ext(base)
		extRunes := []rune(ext)
		if len(extRunes) > 0 && len(extRunes) <= 20 {
			base = string(runes[:120-len(extRunes)]) + ext
		} else {
			base = string(runes[:120])
		}
	}
	return base
}

func formatAttachmentTTL(minutes int) string {
	if minutes <= 0 {
		return "0 分钟"
	}
	if minutes%1440 == 0 {
		return fmt.Sprintf("%d 天", minutes/1440)
	}
	if minutes%60 == 0 {
		hours := minutes / 60
		if hours > 24 && hours%24 != 0 {
			return fmt.Sprintf("%d 天 %d 小时", hours/24, hours%24)
		}
		return fmt.Sprintf("%d 小时", hours)
	}
	if minutes > 60 {
		return fmt.Sprintf("%d 小时 %d 分钟", minutes/60, minutes%60)
	}
	return fmt.Sprintf("%d 分钟", minutes)
}

func formatFileSize(size int64) string {
	switch {
	case size >= 1<<20:
		return fmt.Sprintf("%.2f MB", float64(size)/(1<<20))
	case size >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(size)/(1<<10))
	default:
		return fmt.Sprintf("%d B", size)
	}
}

type signedAttachmentLink struct {
	ID          int64
	FileName    string
	SizeBytes   int64
	ContentType string
	URL         string
	TTLMinutes  int
	ExpiresAt   time.Time
}

func renderAttachmentsCardHTML(items []signedAttachmentLink) string {
	if len(items) == 0 {
		return ""
	}
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	var b strings.Builder
	b.WriteString(`<div style="margin-top:20px;padding:16px 18px;background:#f7f9fc;border:1px solid #dfe7f1;border-radius:10px;">`)
	b.WriteString(`<div style="font-size:13px;font-weight:700;color:#1f3b57;margin-bottom:10px;">相关附件（点击即可下载）</div>`)
	b.WriteString(`<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="border-collapse:collapse;">`)
	for i, item := range items {
		border := ""
		if i > 0 {
			border = "border-top:1px solid #e6edf5;"
		}
		expText := item.ExpiresAt.In(loc).Format("2006-01-02 15:04")
		ttlLabel := formatAttachmentTTL(item.TTLMinutes)
		fmt.Fprintf(&b, `<tr><td style="padding:10px 0;%svertical-align:middle;">`, border)
		fmt.Fprintf(&b, `<div style="font-size:14px;font-weight:600;color:#182433;word-break:break-all;">%s</div>`, html.EscapeString(item.FileName))
		fmt.Fprintf(&b, `<div style="font-size:12px;color:#7a8a9c;margin-top:2px;">大小：%s · 链接有效期 %s（将于 %s 失效）</div>`,
			formatFileSize(item.SizeBytes), html.EscapeString(ttlLabel), expText)
		b.WriteString(`</td>`)
		fmt.Fprintf(&b, `<td align="right" style="padding:10px 0 10px 12px;%svertical-align:middle;white-space:nowrap;">`, border)
		fmt.Fprintf(&b, `<a href="%s" target="_blank" rel="noopener noreferrer" style="display:inline-block;background:#4682B4;color:#ffffff;text-decoration:none;font-size:12px;font-weight:600;padding:7px 14px;border-radius:7px;">下载文件</a>`,
			html.EscapeString(item.URL))
		b.WriteString(`</td></tr>`)
	}
	b.WriteString(`</table></div>`)
	return b.String()
}

func parseOSSOrigin(raw string) (string, error) {
	v := trimQuotes(raw)
	if v == "" {
		return "", nil
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
		return "", errors.New("必须是有效的 http(s) 地址")
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host, "/"), nil
}
