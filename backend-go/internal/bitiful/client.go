package bitiful

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	// DefaultPresignBaseURL 是缤纷快传公开的预签名接口地址。
	DefaultPresignBaseURL = "https://send.bitiful.com"

	// MaxFileSize 是 Bitiful 预签名 PUT 允许的单文件上限（1 GiB）。
	MaxFileSize = int64(1 << 30)

	DefaultExpireSeconds = 1800
	DefaultNoWaitSeconds = 5
	DefaultMaxRequests   = 2
	DefaultLimitRate     = int64(5 * 1024 * 1024)

	minLimitRate = 1024
	maxLimitRate = 100 * 1024 * 1024
)

// PresignOptions 对应 Bitiful /presigned-url 的查询参数。
// 未填写的字段会使用缤纷快传网页端一致的默认值。
type PresignOptions struct {
	Key                  string
	ContentLength        int64
	NoWaitSeconds        int
	MaxRequests          int
	ExpireSeconds        int
	LimitRateBytesPerSec int64
	ForceDownload        bool
}

// PresignResult 是预签名接口返回的对象直链。
type PresignResult struct {
	GetURL string `json:"get-url"`
	PutURL string `json:"put-url"`
}

// Client 调用 Bitiful 预签名接口。BaseURL 可在测试或自建预签名服务时替换。
type Client struct {
	BaseURL    string
	HTTPClient *http.Client
}

// NewClient 创建客户端；baseURL 为空时使用公开的 send.bitiful.com。
func NewClient(baseURL string) *Client {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		baseURL = DefaultPresignBaseURL
	}
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		HTTPClient: &http.Client{
			Timeout: 20 * time.Second,
		},
	}
}

// NewObjectKey 生成服务端可控的对象键：时间戳 + 随机数 + 清理后的文件名。
// 调用方不应把用户输入直接当作完整 key，避免覆盖同桶其他对象。
func NewObjectKey(filename string) string {
	name := sanitizeFilename(filename)
	if name == "" {
		name = "file.bin"
	}
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		suffix = []byte(strconv.FormatInt(time.Now().UnixNano(), 36))
	}
	return fmt.Sprintf("api-monitor/%d-%s-%s", time.Now().UnixNano(), hex.EncodeToString(suffix), name)
}

func sanitizeFilename(filename string) string {
	filename = strings.TrimSpace(filename)
	filename = strings.ReplaceAll(filename, "\\", "/")
	filename = filepath.Base(filename)
	if filename == "." || filename == "/" || filename == ".." {
		return ""
	}
	var b strings.Builder
	lastDash := false
	for _, r := range filename {
		allowed := unicode.IsLetter(r) && r <= unicode.MaxASCII || unicode.IsDigit(r) && r <= unicode.MaxASCII || r == '.' || r == '_' || r == '-'
		if allowed {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-.")
	if len(out) > 120 {
		out = out[:120]
	}
	return out
}

// Presign 请求 Bitiful 生成一对 PUT/GET 签名 URL。
func (c *Client) Presign(ctx context.Context, opts PresignOptions) (*PresignResult, error) {
	if c == nil {
		return nil, fmt.Errorf("bitiful client is nil")
	}
	key := strings.TrimSpace(opts.Key)
	if key == "" {
		return nil, fmt.Errorf("bitiful object key is required")
	}
	if opts.ContentLength <= 0 {
		return nil, fmt.Errorf("bitiful content length must be positive")
	}
	if opts.ContentLength > MaxFileSize {
		return nil, fmt.Errorf("bitiful file too large: max %d bytes", MaxFileSize)
	}
	noWait := opts.NoWaitSeconds
	if noWait == 0 {
		noWait = DefaultNoWaitSeconds
	}
	if noWait < 0 || noWait > 10 {
		return nil, fmt.Errorf("bitiful no-wait must be between 0 and 10 seconds")
	}
	maxRequests := opts.MaxRequests
	if maxRequests == 0 {
		maxRequests = DefaultMaxRequests
	}
	if maxRequests < 0 {
		return nil, fmt.Errorf("bitiful max-requests must not be negative")
	}
	expire := opts.ExpireSeconds
	if expire == 0 {
		expire = DefaultExpireSeconds
	}
	if expire < 0 {
		return nil, fmt.Errorf("bitiful expire must not be negative")
	}
	limitRate := opts.LimitRateBytesPerSec
	if limitRate == 0 {
		limitRate = DefaultLimitRate
	}
	if limitRate < 0 || (limitRate > 0 && (limitRate < minLimitRate || limitRate > maxLimitRate)) {
		return nil, fmt.Errorf("bitiful limit-rate must be 0 or between %d and %d bytes/sec", minLimitRate, maxLimitRate)
	}

	base := strings.TrimSpace(c.BaseURL)
	if base == "" {
		base = DefaultPresignBaseURL
	}
	base = strings.TrimRight(base, "/")
	parsed, err := url.Parse(base + "/presigned-url")
	if err != nil {
		return nil, fmt.Errorf("invalid bitiful base url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("bitiful base url must use http or https")
	}
	q := parsed.Query()
	q.Set("key", key)
	q.Set("content-length", strconv.FormatInt(opts.ContentLength, 10))
	if noWait > 0 {
		q.Set("no-wait", strconv.Itoa(noWait))
	}
	if maxRequests > 0 {
		q.Set("max-requests", strconv.Itoa(maxRequests))
	}
	if expire > 0 {
		q.Set("expire", strconv.Itoa(expire))
	}
	if limitRate > 0 {
		q.Set("limit-rate", strconv.FormatInt(limitRate, 10))
	}
	if opts.ForceDownload {
		q.Set("force-download", "true")
	}
	parsed.RawQuery = q.Encode()

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build bitiful presign request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request bitiful presign: %w", err)
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		message := strings.TrimSpace(string(body))
		if len(message) > 200 {
			message = message[:200]
		}
		if message != "" {
			return nil, fmt.Errorf("bitiful presign HTTP %d: %s", resp.StatusCode, message)
		}
		return nil, fmt.Errorf("bitiful presign HTTP %d", resp.StatusCode)
	}
	if readErr != nil {
		return nil, fmt.Errorf("read bitiful presign response: %w", readErr)
	}
	var result PresignResult
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode bitiful presign response: %w", err)
	}
	result.GetURL = strings.TrimSpace(result.GetURL)
	result.PutURL = strings.TrimSpace(result.PutURL)
	if result.GetURL == "" || result.PutURL == "" {
		return nil, fmt.Errorf("bitiful presign response missing get-url/put-url")
	}
	for name, raw := range map[string]string{"get-url": result.GetURL, "put-url": result.PutURL} {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("bitiful presign %s is not a valid http(s) url", name)
		}
	}
	return &result, nil
}

// PresignForFile 是 Presign 的便捷封装：自动生成对象键并使用默认的即传即收参数。
func (c *Client) PresignForFile(ctx context.Context, filename string, size int64, expireSeconds, maxRequests int) (*PresignResult, error) {
	return c.Presign(ctx, PresignOptions{
		Key:                  NewObjectKey(filename),
		ContentLength:        size,
		NoWaitSeconds:        DefaultNoWaitSeconds,
		MaxRequests:          maxRequests,
		ExpireSeconds:        expireSeconds,
		LimitRateBytesPerSec: DefaultLimitRate,
		ForceDownload:        true,
	})
}
