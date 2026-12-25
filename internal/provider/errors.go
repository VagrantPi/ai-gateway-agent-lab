package provider

import (
	"fmt"
	"strings"
	"time"
)

type ErrorKind string

const (
	KindRateLimit      ErrorKind = "rate_limit"      // 太快，等一下就好
	KindQuota          ErrorKind = "quota"           // 額度或花費上限用完，重試沒有用
	KindOverloaded     ErrorKind = "overloaded"      // 供應商忙不過來
	KindServer         ErrorKind = "server"          // 供應商內部錯誤
	KindTimeout        ErrorKind = "timeout"         // 逾時，不知道對方有沒有做完
	KindNetwork        ErrorKind = "network"         // 連線失敗或中斷
	KindBadResponse    ErrorKind = "bad_response"    // 回了 200，但內容看不懂
	KindAuth           ErrorKind = "auth"            // key 錯誤或沒有權限
	KindEndpoint       ErrorKind = "endpoint"        // 模型或網址不存在、被轉址
	KindInvalidRequest ErrorKind = "invalid_request" // 請求本身有問題，換一家也一樣
	KindUnsupported    ErrorKind = "unsupported"     // 這個模型做不到，沒有送出
	KindCanceled       ErrorKind = "canceled"        // 呼叫端取消
)

// Error 是所有 adapter 共用的錯誤。
type Error struct {
	Provider  string
	Kind      ErrorKind
	Status    int
	Code      string
	Param     string
	RequestID string
	// Message 是供應商的說明，可能包含使用者的輸入，所以不會出現在 Error() 與 log。
	Message     string
	RetryAfter  time.Duration
	ShouldRetry *bool // 來自 x-should-retry，nil 代表沒有這個標頭
	// Sent 代表請求已經送出。逾時或斷線時，對方可能已經開始計費。
	Sent bool
	Err  error
}

func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s", e.Provider, e.Kind)
	if e.Status != 0 {
		fmt.Fprintf(&b, " status=%d", e.Status)
	}
	if e.Code != "" {
		fmt.Fprintf(&b, " code=%s", e.Code)
	}
	if e.Param != "" {
		fmt.Fprintf(&b, " param=%s", e.Param)
	}
	if e.RequestID != "" {
		fmt.Fprintf(&b, " request_id=%s", e.RequestID)
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.Err }

// Retryable 判斷同一家值不值得再試一次。
func (e *Error) Retryable() bool {
	switch e.Kind {
	case KindQuota, KindCanceled, KindUnsupported:
		return false // 不管標頭怎麼說都沒有用
	}
	if e.ShouldRetry != nil {
		return *e.ShouldRetry
	}
	switch e.Kind {
	case KindRateLimit, KindOverloaded, KindServer, KindTimeout, KindNetwork, KindBadResponse:
		return true
	}
	return false
}

// CanFallback 判斷換一家供應商有沒有機會成功。
func (e *Error) CanFallback() bool {
	switch e.Kind {
	case KindInvalidRequest, KindCanceled:
		return false
	}
	return true
}

// quotaCodes 是「HTTP 429 但重試沒有用」的錯誤碼（2026-12-26 依兩家官方文件整理）。
var quotaCodes = map[string]bool{
	"insufficient_quota":                true,
	"credit_balance_exhausted":          true,
	"organization_spend_limit_exceeded": true,
	"project_spend_limit_exceeded":      true,
	"api_key_spend_limit_exceeded":      true,
	"organization_usage_limit_exceeded": true,
	"enforced_spend_limit_reached":      true,
}

// Classify 把 HTTP 狀態與錯誤碼翻成 ErrorKind。codes 可以同時放 type 與 code。
func Classify(status int, codes ...string) ErrorKind {
	for _, code := range codes {
		if quotaCodes[code] {
			return KindQuota
		}
	}
	switch {
	case status >= 300 && status < 400, status == 404:
		return KindEndpoint
	case status == 401, status == 403:
		return KindAuth
	case status == 402:
		return KindQuota
	case status == 408, status == 504:
		return KindTimeout
	case status == 409:
		return KindServer
	case status == 429:
		return KindRateLimit
	case status == 503, status == 529:
		return KindOverloaded
	case status >= 500:
		return KindServer
	}
	return KindInvalidRequest
}
