// Package openai 是 OpenAI-compatible Chat Completions 的 adapter。
// 換掉 BaseURL 就能接其他相容的服務，例如自架的 vLLM。
package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider/httpx"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/schema"
)

const DefaultBaseURL = "https://api.openai.com/v1"

type Config struct {
	Name       string // 空字串使用 "openai"；接其他服務時取不同的名字，帳本才分得開
	APIKey     string
	BaseURL    string
	HTTPClient *http.Client
	Models     map[string]provider.Capabilities
}

type Provider struct {
	name     string
	endpoint httpx.Endpoint
	models   map[string]provider.Capabilities
}

func defaultModels() map[string]provider.Capabilities {
	// 這些推理模型拒收 temperature 與 top_p。工具在 Chat Completions 上要關閉推理
	// 或改用 Responses API，這個 adapter 兩者都還沒做，所以標成不支援。
	reasoning := provider.Capabilities{NativeSchema: true, MaxOutput: 128_000}
	return map[string]provider.Capabilities{
		"gpt-6.2-sol": reasoning,
		"gpt-6-luna":  reasoning,
	}
}

func New(c Config) (*Provider, error) {
	if c.APIKey == "" {
		return nil, errors.New("openai: 缺少 API key")
	}
	if c.Name == "" {
		c.Name = "openai"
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
		if f := caps.MaxTokensField; f != "" && f != "max_tokens" && f != "max_completion_tokens" {
			return nil, errors.New("openai: " + name + " 的 MaxTokensField 只能是 max_tokens 或 max_completion_tokens")
		}
		models[name] = caps
	}
	return &Provider{
		name: c.Name,
		endpoint: httpx.Endpoint{
			Provider: c.Name,
			URL:      base + "/chat/completions",
			Header:   http.Header{"Authorization": {"Bearer " + c.APIKey}},
			Secret:   c.APIKey,
			Client:   httpx.NoRedirect(c.HTTPClient),
		},
		models: models,
	}, nil
}

func (p *Provider) Name() string { return p.name }

func (p *Provider) Capabilities(model string) provider.Capabilities { return p.models[model] }

type apiRequest struct {
	Model               string          `json:"model"`
	Messages            []apiMessage    `json:"messages"`
	MaxTokens           int             `json:"max_tokens,omitempty"`
	MaxCompletionTokens int             `json:"max_completion_tokens,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	TopK                *int            `json:"top_k,omitempty"` // 不是 OpenAI 的參數，部分相容服務支援
	Tools               []apiTool       `json:"tools,omitempty"`
	ResponseFormat      *responseFormat `json:"response_format,omitempty"`
}

type apiMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type apiTool struct {
	Type     string      `json:"type"`
	Function apiFunction `json:"function"`
}

type apiFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type responseFormat struct {
	Type       string     `json:"type"`
	JSONSchema jsonSchema `json:"json_schema"`
}

type jsonSchema struct {
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

type apiResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content   string `json:"content"`
			Refusal   string `json:"refusal"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage *struct {
		Prompt        *int64 `json:"prompt_tokens"`
		Completion    *int64 `json:"completion_tokens"`
		PromptDetails struct {
			Cached     int64 `json:"cached_tokens"`
			CacheWrite int64 `json:"cache_write_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionDetails struct {
			Reasoning int64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
}

func (p *Provider) Generate(ctx context.Context, req provider.Request) (*provider.Response, error) {
	caps := p.Capabilities(req.Model)
	if len(req.Tools) > 0 && !caps.Tools {
		return nil, &provider.Error{Provider: p.name, Kind: provider.KindUnsupported, Param: "tools"}
	}
	sampling, warnings := provider.FilterSampling(req.Sampling, caps)
	maxTokens, clamped := provider.ClampOutput(req.MaxOutputTokens, caps)
	warnings = append(warnings, clamped...)

	payload := apiRequest{Model: req.Model, Temperature: sampling.Temperature, TopP: sampling.TopP, TopK: sampling.TopK}
	if caps.MaxTokensField == "max_tokens" {
		payload.MaxTokens = maxTokens
	} else {
		payload.MaxCompletionTokens = maxTokens
	}
	system := req.System
	if req.Output != nil {
		adapted, ok := schema.Adapt(req.Output.Schema, schema.OpenAI)
		if caps.NativeSchema && ok {
			payload.ResponseFormat = &responseFormat{
				Type:       "json_schema",
				JSONSchema: jsonSchema{Name: req.Output.Name, Strict: true, Schema: adapted},
			}
		} else {
			system = provider.AppendSystem(system, schema.Instruction(req.Output.Schema))
			warnings = append(warnings, provider.Warning{Param: "output_schema", Reason: "不支援原生 schema，改用文字說明"})
		}
	}
	if system != "" {
		payload.Messages = append(payload.Messages, apiMessage{Role: "system", Content: system})
	}
	for _, m := range req.Messages {
		payload.Messages = append(payload.Messages, apiMessage{Role: string(m.Role), Content: m.Text})
	}
	for _, t := range req.Tools {
		payload.Tools = append(payload.Tools, apiTool{Type: "function", Function: apiFunction{Name: t.Name, Description: t.Description, Parameters: t.InputSchema}})
	}

	data, err := p.endpoint.Post(ctx, payload, parseError)
	if err != nil {
		return nil, err
	}
	var res apiResponse
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, p.endpoint.BadResponse("不是合法的 JSON")
	}
	if len(res.Choices) == 0 || res.Choices[0].FinishReason == "" {
		return nil, p.endpoint.BadResponse("沒有 choices 或 finish_reason")
	}

	choice := res.Choices[0]
	out := &provider.Response{
		ID: res.ID, Model: res.Model, Text: choice.Message.Content,
		Stop: stopReason(choice.FinishReason), RawStop: choice.FinishReason, Warnings: warnings,
	}
	if choice.Message.Refusal != "" { // 拒答時 finish_reason 仍然是 stop
		out.Stop, out.RawStop, out.Text = provider.StopRefusal, "refusal", choice.Message.Refusal
	}
	if out.Stop == provider.StopToolUse {
		for _, call := range choice.Message.ToolCalls {
			input := json.RawMessage(call.Function.Arguments)
			if call.Function.Name == "" || !provider.IsJSONObject(input) {
				return nil, p.endpoint.BadResponse("工具呼叫不完整")
			}
			out.ToolCalls = append(out.ToolCalls, provider.ToolCall{ID: call.ID, Name: call.Function.Name, Input: input})
		}
		if len(out.ToolCalls) == 0 {
			return nil, p.endpoint.BadResponse("tool_calls 沒有附上工具呼叫")
		}
	}
	if u := res.Usage; u != nil && u.Prompt != nil && u.Completion != nil {
		// prompt_tokens 已經包含快取，要扣掉，否則同一批 token 會算兩次錢。
		cached, written := u.PromptDetails.Cached, u.PromptDetails.CacheWrite
		usage := provider.Usage{
			Input: *u.Prompt - cached - written, CacheRead: cached, CacheWrite: written,
			Output: *u.Completion, Reasoning: u.CompletionDetails.Reasoning,
		}
		if usage.Valid() {
			out.Usage = &usage
		}
	}
	return out, nil
}

func stopReason(raw string) provider.StopReason {
	switch raw {
	case "stop":
		return provider.StopEndTurn
	case "length":
		return provider.StopMaxTokens
	case "tool_calls":
		return provider.StopToolUse
	case "content_filter":
		return provider.StopRefusal
	}
	return provider.StopOther
}

func parseError(body []byte, into *provider.Error) {
	var payload struct {
		Error struct {
			Type    string          `json:"type"`
			Code    json.RawMessage `json:"code"` // 相容服務有時會放數字
			Param   string          `json:"param"`
			Message string          `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return
	}
	var code string
	_ = json.Unmarshal(payload.Error.Code, &code) // 不是字串就當成沒有
	into.Kind = provider.Classify(into.Status, payload.Error.Type, code)
	into.Code, into.Param, into.Message = code, payload.Error.Param, payload.Error.Message
	if into.Code == "" {
		into.Code = payload.Error.Type
	}
}
