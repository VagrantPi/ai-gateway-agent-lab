// Package anthropic 是 Claude Messages API 的 adapter。
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider/httpx"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/schema"
)

const (
	DefaultBaseURL = "https://api.anthropic.com"
	// APIVersion 之後的版本，任何模型送 temperature、top_p、top_k 都會回 400，
	// 就算是預設值也一樣，所以能力表裡沒有任何模型打開這三項。
	APIVersion = "2026-10-21"
)

type Config struct {
	APIKey     string
	BaseURL    string // 空字串使用 DefaultBaseURL
	HTTPClient *http.Client
	// Models 覆寫或補充能力表。
	Models map[string]provider.Capabilities
}

type Provider struct {
	endpoint httpx.Endpoint
	models   map[string]provider.Capabilities
}

func defaultModels() map[string]provider.Capabilities {
	current := provider.Capabilities{Tools: true, NativeSchema: true, MaxOutput: 128_000}
	return map[string]provider.Capabilities{
		"claude-sonnet-5-6": current,
		"claude-haiku-5-5":  current,
	}
}

func New(c Config) (*Provider, error) {
	if c.APIKey == "" {
		return nil, errors.New("anthropic: 缺少 API key")
	}
	if c.BaseURL == "" {
		c.BaseURL = DefaultBaseURL
	}
	base, err := httpx.ParseBaseURL(c.BaseURL)
	if err != nil {
		return nil, err
	}
	models := defaultModels()
	for name, caps := range c.Models {
		if caps.Temperature || caps.TopP || caps.TopK {
			return nil, errors.New("anthropic: API 版本 " + APIVersion + " 不收取樣參數，" + name + " 不可以打開")
		}
		models[name] = caps
	}
	return &Provider{
		endpoint: httpx.Endpoint{
			Provider: "anthropic",
			URL:      base + "/v1/messages",
			Header:   http.Header{"X-Api-Key": {c.APIKey}, "Anthropic-Version": {APIVersion}},
			Secret:   c.APIKey,
			Client:   httpx.NoRedirect(c.HTTPClient),
		},
		models: models,
	}, nil
}

func (p *Provider) Name() string { return "anthropic" }

// Capabilities 對沒登錄的模型回傳零值，也就是最保守的設定。
func (p *Provider) Capabilities(model string) provider.Capabilities { return p.models[model] }

type apiRequest struct {
	Model        string        `json:"model"`
	MaxTokens    int           `json:"max_tokens"`
	System       string        `json:"system,omitempty"`
	Messages     []apiMessage  `json:"messages"`
	Tools        []apiTool     `json:"tools,omitempty"`
	OutputConfig *outputConfig `json:"output_config,omitempty"`
}

type apiMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type apiTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type outputConfig struct {
	Format outputFormat `json:"format"`
}

type outputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema"`
}

type apiResponse struct {
	ID         string  `json:"id"`
	Model      string  `json:"model"`
	StopReason string  `json:"stop_reason"`
	Content    []block `json:"content"`
	Usage      *struct {
		Input      *int64 `json:"input_tokens"`
		CacheRead  int64  `json:"cache_read_input_tokens"`
		CacheWrite int64  `json:"cache_creation_input_tokens"`
		Output     *int64 `json:"output_tokens"`
	} `json:"usage"`
}

type block struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

func (p *Provider) Generate(ctx context.Context, req provider.Request) (*provider.Response, error) {
	caps := p.Capabilities(req.Model)
	if len(req.Tools) > 0 && !caps.Tools {
		return nil, &provider.Error{Provider: p.Name(), Kind: provider.KindUnsupported, Param: "tools"}
	}
	_, warnings := provider.FilterSampling(req.Sampling, caps)
	maxTokens, clamped := provider.ClampOutput(req.MaxOutputTokens, caps)
	warnings = append(warnings, clamped...)

	payload := apiRequest{Model: req.Model, MaxTokens: maxTokens, System: req.System}
	for _, m := range req.Messages {
		payload.Messages = append(payload.Messages, apiMessage{Role: string(m.Role), Content: m.Text})
	}
	for _, t := range req.Tools {
		payload.Tools = append(payload.Tools, apiTool(t))
	}
	if req.Output != nil {
		adapted, ok := schema.Adapt(req.Output.Schema, schema.Anthropic)
		if caps.NativeSchema && ok {
			payload.OutputConfig = &outputConfig{Format: outputFormat{Type: "json_schema", Schema: adapted}}
		} else {
			payload.System = provider.AppendSystem(payload.System, schema.Instruction(req.Output.Schema))
			warnings = append(warnings, provider.Warning{Param: "output_schema", Reason: "不支援原生 schema，改用文字說明"})
		}
	}

	data, err := p.endpoint.Post(ctx, payload, parseError)
	if err != nil {
		return nil, err
	}
	var res apiResponse
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, p.endpoint.BadResponse("不是合法的 JSON")
	}
	if res.StopReason == "" {
		return nil, p.endpoint.BadResponse("沒有 stop_reason")
	}

	out := &provider.Response{ID: res.ID, Model: res.Model, Stop: stopReason(res.StopReason), RawStop: res.StopReason, Warnings: warnings}
	for _, b := range res.Content {
		switch b.Type {
		case "text":
			out.Text += b.Text
		case "tool_use":
			// 只有正常停在 tool_use 才交出工具呼叫。被截斷時參數可能只有一半。
			if out.Stop != provider.StopToolUse {
				continue
			}
			if b.Name == "" || !provider.IsJSONObject(b.Input) {
				return nil, p.endpoint.BadResponse("工具呼叫不完整")
			}
			out.ToolCalls = append(out.ToolCalls, provider.ToolCall{ID: b.ID, Name: b.Name, Input: b.Input})
		}
	}
	if out.Stop == provider.StopToolUse && len(out.ToolCalls) == 0 {
		return nil, p.endpoint.BadResponse("tool_use 沒有附上工具呼叫")
	}
	if u := res.Usage; u != nil && u.Input != nil && u.Output != nil {
		// input_tokens 本來就不含快取，直接對應。
		usage := provider.Usage{Input: *u.Input, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: *u.Output}
		if usage.Valid() {
			out.Usage = &usage
		}
	}
	return out, nil
}

func stopReason(raw string) provider.StopReason {
	switch raw {
	case "end_turn":
		return provider.StopEndTurn
	case "max_tokens", "model_context_window_exceeded":
		return provider.StopMaxTokens
	case "tool_use":
		return provider.StopToolUse
	case "refusal":
		return provider.StopRefusal
	}
	// pause_turn、schema_enforcement_failed、stop_sequence，以及以後新增的值
	return provider.StopOther
}

func parseError(body []byte, into *provider.Error) {
	var payload struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Details struct {
				Code string `json:"error_code"`
			} `json:"details"`
		} `json:"error"`
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return
	}
	into.Code = payload.Error.Details.Code
	if into.Code == "" {
		into.Code = payload.Error.Type
	}
	into.Message = payload.Error.Message
	if into.RequestID == "" {
		into.RequestID = payload.RequestID
	}
	if payload.Error.Type == "timeout_error" { // 也可能用 500 回報
		into.Kind = provider.KindTimeout
	}
}
