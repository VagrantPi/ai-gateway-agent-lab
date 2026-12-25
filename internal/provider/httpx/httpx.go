// Package httpx 是 adapter 共用的 HTTP 工具：送出 JSON、限制回應大小、讀懂重試標頭。
package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider"
)

const maxResponseBytes = 16 << 20

// Endpoint 是一個固定的 API 位址，附帶不會寫進 log 的 key。
type Endpoint struct {
	Provider string
	URL      string
	Header   http.Header
	Secret   string // 只用來遮蔽錯誤訊息
	Client   *http.Client
}

// ParseBaseURL 要求 https。只有本機位址可以用 http，給 mock 與自架服務使用。
func ParseBaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", errors.New("base URL 不合法")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("base URL 不可以包含帳密、查詢參數或錨點")
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	local := host == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && (u.Scheme != "http" || !local) {
		return "", fmt.Errorf("base URL 必須使用 https：%s", u.Host)
	}
	return strings.TrimRight(raw, "/"), nil
}

// NoRedirect 複製一份 client 並關閉轉址。跟著轉址走，自訂標頭裡的 key 可能送到別的主機。
func NoRedirect(c *http.Client) *http.Client {
	var copied http.Client
	if c != nil {
		copied = *c
	}
	copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &copied
}

// Post 送出一次請求。非 2xx 會交給 parseError 補上供應商自己的錯誤碼。
func (e Endpoint) Post(ctx context.Context, payload any, parseError func(body []byte, into *provider.Error)) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, &provider.Error{Provider: e.Provider, Kind: provider.KindInvalidRequest, Err: err}
	}
	var sent atomic.Bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				sent.Store(true)
			}
		},
	})
	req, err := http.NewRequestWithContext(traced, http.MethodPost, e.URL, bytes.NewReader(body))
	if err != nil {
		return nil, &provider.Error{Provider: e.Provider, Kind: provider.KindEndpoint, Err: err}
	}
	req.Header = e.Header.Clone()
	req.Header.Set("Content-Type", "application/json")

	res, err := e.Client.Do(req)
	if err != nil {
		return nil, e.transportError(ctx, err, sent.Load())
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return nil, e.transportError(ctx, err, true)
	}
	if len(data) > maxResponseBytes {
		return nil, &provider.Error{Provider: e.Provider, Kind: provider.KindBadResponse, Status: res.StatusCode, Sent: true, Err: errors.New("回應超過大小上限")}
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return data, nil
	}

	failure := &provider.Error{
		Provider:    e.Provider,
		Status:      res.StatusCode,
		RequestID:   firstHeader(res.Header, "request-id", "x-request-id"),
		RetryAfter:  RetryAfter(res.Header, time.Now()),
		ShouldRetry: shouldRetry(res.Header),
		Sent:        true,
	}
	parseError(data, failure)
	failure.Message = e.clean(failure.Message)
	if failure.Kind == "" {
		failure.Kind = provider.Classify(res.StatusCode, failure.Code)
	}
	return nil, failure
}

// BadResponse 用在 200 但內容不合預期的情況。
func (e Endpoint) BadResponse(reason string) error {
	return &provider.Error{Provider: e.Provider, Kind: provider.KindBadResponse, Status: 200, Sent: true, Err: errors.New(reason)}
}

func (e Endpoint) transportError(ctx context.Context, err error, sent bool) error {
	kind := provider.KindNetwork
	var timeout net.Error
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		kind = provider.KindCanceled
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		kind = provider.KindTimeout
	}
	return &provider.Error{Provider: e.Provider, Kind: kind, Sent: sent, Err: err}
}

// clean 遮掉 key，並限制長度。
func (e Endpoint) clean(message string) string {
	if e.Secret != "" {
		message = strings.ReplaceAll(message, e.Secret, "[REDACTED]")
	}
	const limit = 300
	if utf8.RuneCountInString(message) > limit {
		message = string([]rune(message)[:limit]) + "…"
	}
	return message
}

func firstHeader(h http.Header, names ...string) string {
	for _, name := range names {
		if value := h.Get(name); value != "" {
			return value
		}
	}
	return ""
}

func shouldRetry(h http.Header) *bool {
	value, err := strconv.ParseBool(h.Get("x-should-retry"))
	if err != nil {
		return nil
	}
	return &value
}

const maxRetryAfter = 24 * time.Hour

// RetryAfter 依序讀 Retry-After-Ms、Retry-After（秒數或日期）。讀不懂就回傳 0。
func RetryAfter(h http.Header, now time.Time) time.Duration {
	limit := func(d time.Duration) time.Duration { return min(max(d, 0), maxRetryAfter) }
	if ms, err := strconv.ParseInt(h.Get("retry-after-ms"), 10, 64); err == nil && ms >= 0 {
		return limit(time.Duration(min(ms, maxRetryAfter.Milliseconds())) * time.Millisecond)
	}
	value := h.Get("retry-after")
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		return limit(time.Duration(min(seconds, int64(maxRetryAfter/time.Second))) * time.Second)
	}
	if at, err := http.ParseTime(value); err == nil {
		return limit(at.Sub(now))
	}
	return 0
}
