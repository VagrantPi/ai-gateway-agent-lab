package provider_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VagrantPi/ai-gateway-agent-lab/examples"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/mockllm"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider/anthropic"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider/openai"
)

const (
	secret = "sk-secret-123"
	claude = "claude-sonnet-5-6"
	gpt    = "gpt-6.2-sol"
)

func ptr[T any](v T) *T { return &v }

func newClaude(t *testing.T, url string) provider.Provider {
	t.Helper()
	p, err := anthropic.New(anthropic.Config{APIKey: secret, BaseURL: url})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func newOpenAI(t *testing.T, url string, models map[string]provider.Capabilities) provider.Provider {
	t.Helper()
	p, err := openai.New(openai.Config{APIKey: secret, BaseURL: url + "/v1", Models: models})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func ask(model string) provider.Request {
	return provider.Request{Model: model, System: "sys", Messages: []provider.Message{{Role: provider.RoleUser, Text: "hi"}}, MaxOutputTokens: 100}
}

func failure(t *testing.T, err error) *provider.Error {
	t.Helper()
	var e *provider.Error
	if !errors.As(err, &e) {
		t.Fatalf("要是 *provider.Error，收到 %v", err)
	}
	return e
}

func TestStopReasons(t *testing.T) {
	tests := []struct {
		reply mockllm.Reply
		model string
		want  provider.StopReason
	}{
		{mockllm.AnthropicText("end_turn", "ok"), claude, provider.StopEndTurn},
		{mockllm.AnthropicText("max_tokens", "ok"), claude, provider.StopMaxTokens},
		{mockllm.AnthropicText("model_context_window_exceeded", "ok"), claude, provider.StopMaxTokens},
		{mockllm.AnthropicText("refusal", ""), claude, provider.StopRefusal},
		{mockllm.AnthropicText("pause_turn", "ok"), claude, provider.StopOther},
		{mockllm.AnthropicText("schema_enforcement_failed", "{}"), claude, provider.StopOther},
		{mockllm.AnthropicText("future_reason", "ok"), claude, provider.StopOther},
		{mockllm.OpenAIText("stop", "ok"), gpt, provider.StopEndTurn},
		{mockllm.OpenAIText("length", "ok"), gpt, provider.StopMaxTokens},
		{mockllm.OpenAIText("content_filter", ""), gpt, provider.StopRefusal},
		{mockllm.OpenAIText("function_call", ""), gpt, provider.StopOther},
		{mockllm.Reply{Body: `{"choices":[{"finish_reason":"stop","message":{"content":null,"refusal":"不行"}}]}`}, gpt, provider.StopRefusal},
	}
	for _, tt := range tests {
		srv := mockllm.New(tt.reply)
		p := newClaude(t, srv.URL)
		if tt.model == gpt {
			p = newOpenAI(t, srv.URL, nil)
		}
		res, err := p.Generate(context.Background(), ask(tt.model))
		if err != nil || res.Stop != tt.want {
			t.Errorf("%s：%v %v，預期 %s", tt.reply.Body, res, err, tt.want)
		}
		srv.Close()
	}
}

func TestToolCalls(t *testing.T) {
	tools := []provider.Tool{{Name: "find", InputSchema: json.RawMessage(`{"type":"object"}`)}}
	claudeBody := func(stop, input string) string {
		return `{"stop_reason":"` + stop + `","content":[{"type":"thinking"},{"type":"tool_use","id":"t1","name":"find","input":` + input + `}]}`
	}
	gptBody := func(stop, args string) string {
		return `{"choices":[{"finish_reason":"` + stop + `","message":{"tool_calls":[{"id":"t1","function":{"name":"find","arguments":` + args + `}}]}}]}`
	}
	tests := []struct {
		name, body, model string
		calls             int
		bad               bool
	}{
		{"Claude 正常", claudeBody("tool_use", `{"q":1}`), claude, 1, false},
		{"Claude 截斷時不交出工具呼叫", claudeBody("max_tokens", `{"q":1}`), claude, 0, false},
		{"Claude 沒有附工具", `{"stop_reason":"tool_use","content":[]}`, claude, 0, true},
		{"OpenAI 正常", gptBody("tool_calls", `"{\"q\":1}"`), "tool-model", 1, false},
		{"OpenAI 截斷時不交出工具呼叫", gptBody("length", `"{\"q\""`), "tool-model", 0, false},
		{"OpenAI 參數不是完整 JSON", gptBody("tool_calls", `"{\"q\""`), "tool-model", 0, true},
		{"OpenAI 參數是 null", gptBody("tool_calls", `"null"`), "tool-model", 0, true},
	}
	for _, tt := range tests {
		srv := mockllm.New(mockllm.Reply{Body: tt.body})
		p := newClaude(t, srv.URL)
		if tt.model != claude {
			p = newOpenAI(t, srv.URL, map[string]provider.Capabilities{"tool-model": {Tools: true}})
		}
		req := ask(tt.model)
		req.Tools = tools
		res, err := p.Generate(context.Background(), req)
		if tt.bad {
			if failure(t, err).Kind != provider.KindBadResponse {
				t.Errorf("%s：%v", tt.name, err)
			}
		} else if err != nil || len(res.ToolCalls) != tt.calls || (tt.calls == 1 && string(res.ToolCalls[0].Input) != `{"q":1}`) {
			t.Errorf("%s：%+v %v", tt.name, res, err)
		}
		srv.Close()
	}

	srv := mockllm.New()
	defer srv.Close()
	req := ask(gpt)
	req.Tools = tools
	_, err := newOpenAI(t, srv.URL, nil).Generate(context.Background(), req)
	if failure(t, err).Kind != provider.KindUnsupported || len(srv.Requests()) != 0 {
		t.Errorf("不支援工具時不可以默默拿掉，也不用送出：%v", err)
	}
}

func TestSamplingFollowsCapabilities(t *testing.T) {
	req := ask(claude)
	req.Sampling = provider.Sampling{Temperature: ptr(0.0), TopP: ptr(0.9), TopK: ptr(5)}

	srv := mockllm.New(mockllm.AnthropicText("end_turn", "ok"), mockllm.OpenAIText("stop", "ok"), mockllm.OpenAIText("stop", "ok"), mockllm.OpenAIText("stop", "ok"))
	defer srv.Close()
	res, err := newClaude(t, srv.URL).Generate(context.Background(), req)
	if err != nil || len(res.Warnings) != 3 {
		t.Fatalf("三個參數都要略過並留下警告：%+v %v", res, err)
	}
	p := newOpenAI(t, srv.URL, map[string]provider.Capabilities{"old": {Temperature: true, MaxTokensField: "max_tokens"}})
	for _, model := range []string{gpt, "never-seen", "old"} {
		req.Model = model
		if _, err := p.Generate(context.Background(), req); err != nil {
			t.Fatalf("%s：%v", model, err)
		}
	}
	seen := srv.Requests()
	for i, name := range []string{gpt, "沒登錄的模型"} {
		body := seen[i+1].Body
		if body["temperature"] != nil || body["top_p"] != nil || body["max_tokens"] != nil || body["max_completion_tokens"] != json.Number("100") {
			t.Errorf("%s 送了不該送的參數：%v", name, body)
		}
	}
	old := seen[3].Body
	if old["temperature"] != json.Number("0") || old["top_p"] != nil || old["max_tokens"] != json.Number("100") || old["max_completion_tokens"] != nil {
		t.Errorf("支援的參數要照送，包含 0：%v", old)
	}
	if _, err := anthropic.New(anthropic.Config{APIKey: "k", Models: map[string]provider.Capabilities{"m": {Temperature: true}}}); err == nil {
		t.Error("這個 API 版本不可以打開 temperature")
	}
}

func TestSchemaIsSentOrDescribed(t *testing.T) {
	srv := mockllm.New(mockllm.AnthropicText("end_turn", "{}"), mockllm.OpenAIText("stop", "{}"), mockllm.OpenAIText("stop", "{}"), mockllm.AnthropicText("end_turn", "{}"))
	defer srv.Close()
	run := func(p provider.Provider, model, raw string) *provider.Response {
		t.Helper()
		req := ask(model)
		req.Output = &provider.OutputSchema{Name: "invoice", Schema: json.RawMessage(raw)}
		res, err := p.Generate(context.Background(), req)
		if err != nil {
			t.Fatalf("mock 會拒絕不支援的 schema：%v %s", err, failure(t, err).Message)
		}
		return res
	}
	full := string(examples.InvoiceSchema)
	if res := run(newClaude(t, srv.URL), claude, full); len(res.Warnings) != 0 {
		t.Error(res.Warnings)
	}
	if res := run(newOpenAI(t, srv.URL, nil), gpt, full); len(res.Warnings) != 0 {
		t.Error(res.Warnings)
	}
	if res := run(newOpenAI(t, srv.URL, nil), "never-seen", full); len(res.Warnings) != 1 {
		t.Error("改用文字說明時要留下警告")
	}
	if res := run(newClaude(t, srv.URL), claude, `{"type":"object","oneOf":[]}`); len(res.Warnings) != 1 {
		t.Error("無法改寫的 schema 要改用文字說明")
	}
	seen := srv.Requests()
	if strings.Contains(seen[0].Raw, `"minimum":`) || !strings.Contains(seen[0].Raw, "minimum=1") || strings.Index(seen[0].Raw, `"reason":`) > strings.Index(seen[0].Raw, `"invoice_no":`) {
		t.Errorf("Claude 的 schema：%s", seen[0].Raw)
	}
	if !strings.Contains(seen[1].Raw, `"strict":true`) || !strings.Contains(seen[1].Raw, `"minimum":1`) {
		t.Errorf("OpenAI 的 schema：%s", seen[1].Raw)
	}
	if seen[2].Body["response_format"] != nil || !strings.Contains(seen[2].Raw, "JSON Schema") || !strings.Contains(seen[2].Raw, "sys") {
		t.Errorf("文字說明要接在原本的 system 後面：%s", seen[2].Raw)
	}
	if seen[3].Body["output_config"] != nil || !strings.Contains(seen[3].Raw, "JSON Schema") {
		t.Errorf("Claude 的文字說明：%s", seen[3].Raw)
	}
}

func TestUsageDoesNotDoubleCountCache(t *testing.T) {
	want := provider.Usage{Input: 10, CacheRead: 60, CacheWrite: 30, Output: 5}
	srv := mockllm.New(
		mockllm.Reply{Body: `{"stop_reason":"end_turn","usage":{"input_tokens":10,"cache_read_input_tokens":60,"cache_creation_input_tokens":30,"output_tokens":5}}`},
		mockllm.Reply{Body: `{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":60,"cache_write_tokens":30}}}`},
		mockllm.Reply{Body: `{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":60}}}`},
		mockllm.Reply{Body: `{"stop_reason":"end_turn","usage":{"output_tokens":5}}`},
	)
	defer srv.Close()
	c, o := newClaude(t, srv.URL), newOpenAI(t, srv.URL, nil)
	for i, p := range []provider.Provider{c, o, o, c} {
		model := gpt
		if p == c {
			model = claude
		}
		res, err := p.Generate(context.Background(), ask(model))
		if err != nil {
			t.Fatal(err)
		}
		if i < 2 && (res.Usage == nil || *res.Usage != want) {
			t.Errorf("%s：%+v，預期 %+v", p.Name(), res.Usage, want)
		}
		if i >= 2 && res.Usage != nil {
			t.Errorf("不合理或缺少的用量要當成沒有回報：%+v", res.Usage)
		}
	}
}

func TestErrorsAreClassified(t *testing.T) {
	type policy struct{ retry, fallback bool }
	tests := []struct {
		name  string
		reply mockllm.Reply
		kind  provider.ErrorKind
		want  policy
	}{
		{"限流", mockllm.Failure(429, "slow_down", nil), provider.KindRateLimit, policy{true, true}},
		{"OpenAI 花費上限也是 429", mockllm.Failure(429, "project_spend_limit_exceeded", nil), provider.KindQuota, policy{false, true}},
		{"Claude 花費上限也是 429", mockllm.Failure(429, "enforced_spend_limit_reached", nil), provider.KindQuota, policy{false, true}},
		{"額度用完就算標頭叫你重試", mockllm.Failure(429, "credit_balance_exhausted", map[string]string{"x-should-retry": "true"}), provider.KindQuota, policy{false, true}},
		{"帳單", mockllm.Failure(402, "", nil), provider.KindQuota, policy{false, true}},
		{"key 錯誤", mockllm.Failure(401, "", nil), provider.KindAuth, policy{false, true}},
		{"模型不存在", mockllm.Failure(404, "", nil), provider.KindEndpoint, policy{false, true}},
		{"請求錯誤", mockllm.Failure(400, "", nil), provider.KindInvalidRequest, policy{false, false}},
		{"太大", mockllm.Failure(413, "", nil), provider.KindInvalidRequest, policy{false, false}},
		{"伺服器", mockllm.Failure(500, "", nil), provider.KindServer, policy{true, true}},
		{"過載", mockllm.Failure(529, "", nil), provider.KindOverloaded, policy{true, true}},
		{"標頭說不要重試", mockllm.Failure(503, "", map[string]string{"x-should-retry": "false"}), provider.KindOverloaded, policy{false, true}},
		{"轉址", mockllm.Reply{Status: 302, Header: map[string]string{"Location": "/steal"}}, provider.KindEndpoint, policy{false, true}},
		{"200 但不是 JSON", mockllm.Reply{Body: `<html>`}, provider.KindBadResponse, policy{true, true}},
		{"200 但沒有內容", mockllm.Reply{Body: `{}`}, provider.KindBadResponse, policy{true, true}},
	}
	for _, tt := range tests {
		srv := mockllm.New(tt.reply, tt.reply)
		for _, p := range []provider.Provider{newClaude(t, srv.URL), newOpenAI(t, srv.URL, nil)} {
			_, err := p.Generate(context.Background(), ask("m"))
			e := failure(t, err)
			if e.Kind != tt.kind || (policy{e.Retryable(), e.CanFallback()}) != tt.want {
				t.Errorf("%s／%s：%v retry=%v fallback=%v", p.Name(), tt.name, e, e.Retryable(), e.CanFallback())
			}
		}
		if n := len(srv.Requests()); n != 2 {
			t.Errorf("%s：adapter 只能送一次，也不可以跟著轉址，收到 %d 個請求", tt.name, n)
		}
		srv.Close()
	}
}

func TestSecretAndMessageStayOutOfErrorText(t *testing.T) {
	srv := mockllm.New(mockllm.Reply{Status: 401, Header: map[string]string{"request-id": "req_9"}, Body: `{"error":{"type":"authentication_error","message":"bad key ` + secret + ` for 使用者的輸入"}}`})
	defer srv.Close()
	_, err := newClaude(t, srv.URL).Generate(context.Background(), ask(claude))
	e := failure(t, err)
	if strings.Contains(e.Message, secret) || strings.Contains(err.Error(), "使用者的輸入") || !strings.Contains(err.Error(), "req_9") {
		t.Errorf("Message=%q Error=%q", e.Message, err)
	}
}

func TestTimeoutCancelAndNetwork(t *testing.T) {
	srv := mockllm.New(mockllm.Reply{Delay: time.Minute}, mockllm.Reply{Delay: time.Minute})
	defer srv.Close()
	p := newClaude(t, srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := p.Generate(ctx, ask(claude))
	if e := failure(t, err); e.Kind != provider.KindTimeout || !e.Sent {
		t.Errorf("逾時：%v sent=%v", e, e.Sent)
	}

	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err = p.Generate(ctx, ask(claude))
	if e := failure(t, err); e.Kind != provider.KindCanceled {
		t.Errorf("取消：%v", e)
	}

	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	_, err = newClaude(t, dead.URL).Generate(context.Background(), ask(claude))
	if e := failure(t, err); e.Kind != provider.KindNetwork || e.Sent {
		t.Errorf("連不上時請求沒有送出：%v sent=%v", e, e.Sent)
	}

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte(`{"stop_`))
	}))
	defer broken.Close()
	_, err = newClaude(t, broken.URL).Generate(context.Background(), ask(claude))
	if e := failure(t, err); e.Kind != provider.KindNetwork || !e.Sent {
		t.Errorf("回應中斷：%v sent=%v", e, e.Sent)
	}
}
