// Package provider 定義各家 LLM 供應商共用的型別與介面。
//
// Adapter 只負責「送一次請求、把結果翻成共用格式」。重試、換供應商、計量與
// 結構化輸出的修復都在 client 套件，這樣規則只有一份。
package provider

import (
	"context"
	"encoding/json"
)

// Provider 是一家供應商的 adapter。Generate 只送一次，不可以自己重試。
type Provider interface {
	Name() string
	Capabilities(model string) Capabilities
	Generate(ctx context.Context, req Request) (*Response, error)
}

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

type Message struct {
	Role Role
	Text string
}

// Sampling 是取樣偏好。nil 代表呼叫端沒有設定。
// 不支援的模型會略過這些值並留下 Warning，不會讓請求失敗。
type Sampling struct {
	Temperature *float64
	TopP        *float64
	TopK        *int
}

// Tool 是提供給模型的工具。InputSchema 是 JSON Schema。
type Tool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

// OutputSchema 要求模型輸出符合 schema 的 JSON。
type OutputSchema struct {
	Name   string
	Schema json.RawMessage
}

type Request struct {
	Model           string
	System          string
	Messages        []Message
	MaxOutputTokens int
	Sampling        Sampling
	Tools           []Tool
	Output          *OutputSchema
}

// Capabilities 描述某個模型在某個 API 上收哪些參數。
// 零值是最保守的設定：什麼選用參數都不送。
type Capabilities struct {
	Temperature  bool
	TopP         bool
	TopK         bool
	Tools        bool
	NativeSchema bool
	// MaxTokensField 是輸出上限的欄位名稱，只有 OpenAI-compatible 會用到。
	MaxTokensField string
	// MaxOutput 是單次輸出上限，0 代表不知道。
	MaxOutput int
}

type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"
	StopMaxTokens StopReason = "max_tokens" // 被截斷，內容不完整
	StopToolUse   StopReason = "tool_use"
	StopRefusal   StopReason = "refusal" // 模型拒答或安全機制阻擋
	StopOther     StopReason = "other"   // 不認得的原因，一律不可當成成功
)

type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage // 保證是 JSON object，但還沒對照工具的 schema
}

// Usage 的 Input、CacheRead、CacheWrite 互不重疊，加起來才是全部輸入。
// 各家的算法不同，由 adapter 換算。
type Usage struct {
	Input      int64
	CacheRead  int64
	CacheWrite int64
	Output     int64 // 包含 Reasoning
	Reasoning  int64
}

func (u Usage) TotalInput() int64 { return u.Input + u.CacheRead + u.CacheWrite }

const maxTokenCount = 1_000_000_000

// Valid 擋掉負數與不合理的大數，避免壞資料進帳本或讓金額溢位。
func (u Usage) Valid() bool {
	for _, n := range []int64{u.Input, u.CacheRead, u.CacheWrite, u.Output, u.Reasoning} {
		if n < 0 || n > maxTokenCount {
			return false
		}
	}
	return u.Reasoning <= u.Output
}

// Warning 記錄被略過或降級的設定。
type Warning struct {
	Param  string
	Reason string
}

type Response struct {
	ID        string
	Model     string
	Text      string
	ToolCalls []ToolCall // 只有 Stop 是 tool_use 時才有
	Stop      StopReason
	RawStop   string
	Usage     *Usage // nil 代表供應商沒有回報，或回報的數字不合理
	Warnings  []Warning
}

// FilterSampling 只留下模型支援的取樣參數，其餘寫成 Warning。
func FilterSampling(s Sampling, c Capabilities) (Sampling, []Warning) {
	var warnings []Warning
	drop := func(name string) {
		warnings = append(warnings, Warning{Param: name, Reason: "模型不支援，已略過"})
	}
	if s.Temperature != nil && !c.Temperature {
		s.Temperature = nil
		drop("temperature")
	}
	if s.TopP != nil && !c.TopP {
		s.TopP = nil
		drop("top_p")
	}
	if s.TopK != nil && !c.TopK {
		s.TopK = nil
		drop("top_k")
	}
	return s, warnings
}

// Without 拿掉指定的取樣參數。第二個回傳值說明有沒有真的拿掉東西。
func (s Sampling) Without(param string) (Sampling, bool) {
	switch {
	case param == "temperature" && s.Temperature != nil:
		s.Temperature = nil
	case param == "top_p" && s.TopP != nil:
		s.TopP = nil
	case param == "top_k" && s.TopK != nil:
		s.TopK = nil
	default:
		return s, false
	}
	return s, true
}

// ClampOutput 把輸出上限壓到模型允許的範圍。
func ClampOutput(want int, c Capabilities) (int, []Warning) {
	if c.MaxOutput > 0 && want > c.MaxOutput {
		return c.MaxOutput, []Warning{{Param: "max_output_tokens", Reason: "超過模型上限，已調低"}}
	}
	return want, nil
}

// IsJSONObject 檢查 raw 是不是一個完整的 JSON object。
func IsJSONObject(raw []byte) bool {
	var object map[string]json.RawMessage
	return json.Unmarshal(raw, &object) == nil && object != nil
}

// AppendSystem 把額外說明接在 system prompt 後面。
func AppendSystem(system, extra string) string {
	if system == "" {
		return extra
	}
	return system + "\n\n" + extra
}
