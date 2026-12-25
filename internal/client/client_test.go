package client_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/VagrantPi/ai-gateway-agent-lab/examples"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/client"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/meter"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/mockllm"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider/anthropic"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider/openai"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/schema"
)

const (
	secret = "sk-secret-123"
	good   = `{"reason":"第一行","invoice_no":"A-1","issued_on":"2026-12-01","due_on":"2026-12-31","currency":"TWD","total":1200}`
)

var (
	late     = strings.Replace(good, "2026-12-31", "2026-11-01", 1) // 期限早於開立日，schema 看不出來
	negative = strings.Replace(good, "1200", "-98765", 1)
)

// fakeClock 讓退避不用真的等待。
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.sleeps = append(c.sleeps, d)
	return ctx.Err()
}

type lab struct {
	client *client.Client
	a, b   *mockllm.Server // a 是 Claude，b 是 OpenAI
	ledger *meter.Ledger
	clock  *fakeClock
	spans  *tracetest.InMemoryExporter
	logs   *bytes.Buffer
}

func setup(t *testing.T, a, b []mockllm.Reply, edit func(*client.Config)) *lab {
	t.Helper()
	l := &lab{a: mockllm.New(a...), b: mockllm.New(b...), ledger: &meter.Ledger{}, clock: &fakeClock{now: time.Unix(0, 0)}, spans: tracetest.NewInMemoryExporter(), logs: &bytes.Buffer{}}
	t.Cleanup(l.a.Close)
	t.Cleanup(l.b.Close)
	first, err := anthropic.New(anthropic.Config{APIKey: secret, BaseURL: l.a.URL})
	if err != nil {
		t.Fatal(err)
	}
	second, err := openai.New(openai.Config{APIKey: secret, BaseURL: l.b.URL + "/v1", Models: map[string]provider.Capabilities{
		"stale": {Temperature: true, TopP: true, NativeSchema: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := client.DefaultConfig(client.Target{Provider: first, Model: "claude-sonnet-5-6"}, client.Target{Provider: second, Model: "gpt-6.2-sol"})
	if edit != nil {
		edit(&cfg)
	}
	l.client, err = client.New(cfg,
		client.WithRecorder(l.ledger),
		client.WithClock(l.clock, func() float64 { return 1 }),
		client.WithTracerProvider(trace.NewTracerProvider(trace.WithSyncer(l.spans))),
		client.WithLogger(slog.New(slog.NewJSONHandler(l.logs, nil))),
	)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func call() client.Call {
	return client.Call{RequestID: "r1", Tenant: "acme", Feature: "invoice", Messages: []provider.Message{{Role: provider.RoleUser, Text: "機密內容"}}}
}

func (l *lab) extract(t *testing.T, retries int) (*client.JSONResult[examples.Invoice], error) {
	t.Helper()
	s, err := schema.Compile("invoice", examples.InvoiceSchema)
	if err != nil {
		t.Fatal(err)
	}
	return client.GenerateJSON(context.Background(), l.client, client.JSONCall[examples.Invoice]{Call: call(), Schema: s, Check: examples.CheckInvoice, MaxRetries: retries})
}

func (l *lab) calls(t *testing.T, a, b int) {
	t.Helper()
	if x, y := len(l.a.Requests()), len(l.b.Requests()); x != a || y != b {
		t.Errorf("呼叫次數 a=%d b=%d，預期 a=%d b=%d", x, y, a, b)
	}
	if n := len(l.ledger.Entries()); n != a+b {
		t.Errorf("每次呼叫都要記一筆，帳本有 %d 筆，預期 %d", n, a+b)
	}
}

func repeat(r mockllm.Reply, n int) []mockllm.Reply {
	out := make([]mockllm.Reply, n)
	for i := range out {
		out[i] = r
	}
	return out
}

func TestRetryThenSucceed(t *testing.T) {
	l := setup(t, []mockllm.Reply{mockllm.Failure(529, "", nil), mockllm.Failure(429, "", map[string]string{"retry-after": "3"}), mockllm.AnthropicText("end_turn", "好")}, nil, nil)
	res, err := l.client.Generate(context.Background(), call())
	if err != nil || res.Text != "好" || res.Calls != 3 || res.Provider != "anthropic" {
		t.Fatalf("%+v %v", res, err)
	}
	l.calls(t, 3, 0)
	if want := []time.Duration{500 * time.Millisecond, 3500 * time.Millisecond}; len(l.clock.sleeps) != 2 || l.clock.sleeps[0] != want[0] || l.clock.sleeps[1] != want[1] {
		t.Errorf("等待 %v，預期 %v", l.clock.sleeps, want)
	}
}

func TestRetryLimitIsExact(t *testing.T) {
	for _, retries := range []int{0, 1, 3} {
		l := setup(t, repeat(mockllm.Failure(500, "", nil), 9), []mockllm.Reply{mockllm.OpenAIText("stop", "備援")}, func(c *client.Config) { c.Retry.MaxRetries = retries })
		res, err := l.client.Generate(context.Background(), call())
		if err != nil || res.Provider != "openai" || res.Model != "gpt-6.2-sol" {
			t.Fatalf("%+v %v", res, err)
		}
		l.calls(t, retries+1, 1)
	}
}

func TestQuotaSkipsRetryButInvalidRequestStops(t *testing.T) {
	l := setup(t, repeat(mockllm.Failure(429, "enforced_spend_limit_reached", nil), 3), []mockllm.Reply{mockllm.OpenAIText("stop", "備援")}, nil)
	if _, err := l.client.Generate(context.Background(), call()); err != nil {
		t.Fatal(err)
	}
	l.calls(t, 1, 1)
	if len(l.clock.sleeps) != 0 {
		t.Error("額度用完不需要等待")
	}

	l = setup(t, []mockllm.Reply{mockllm.Failure(400, "", nil)}, nil, nil)
	_, err := l.client.Generate(context.Background(), call())
	var failure *provider.Error
	if !errors.As(err, &failure) || failure.Kind != provider.KindInvalidRequest {
		t.Fatal(err)
	}
	l.calls(t, 1, 0)
}

func TestAllProvidersFail(t *testing.T) {
	l := setup(t, []mockllm.Reply{mockllm.Failure(401, "", nil)}, []mockllm.Reply{mockllm.Failure(404, "", nil)}, nil)
	_, err := l.client.Generate(context.Background(), call())
	var failed *client.FailedError
	if !errors.Is(err, client.ErrAllFailed) || !errors.As(err, &failed) || len(failed.Failures) != 2 {
		t.Fatalf("要保留每一家的原因：%v", err)
	}
	l.calls(t, 1, 1)
}

func TestLongRetryAfterGoesToFallback(t *testing.T) {
	l := setup(t, []mockllm.Reply{mockllm.Failure(429, "", map[string]string{"retry-after": "600"})}, []mockllm.Reply{mockllm.OpenAIText("stop", "備援")}, nil)
	if _, err := l.client.Generate(context.Background(), call()); err != nil {
		t.Fatal(err)
	}
	l.calls(t, 1, 1)
	if len(l.clock.sleeps) != 0 {
		t.Errorf("等待會超過總預算，應該直接換家：%v", l.clock.sleeps)
	}
}

func TestMaxCallsCapsEverything(t *testing.T) {
	l := setup(t, repeat(mockllm.Failure(500, "", nil), 9), repeat(mockllm.Failure(500, "", nil), 9), func(c *client.Config) { c.MaxCalls = 4 })
	_, err := l.client.Generate(context.Background(), call())
	var failure *provider.Error
	if !errors.Is(err, client.ErrCallLimit) || !errors.As(err, &failure) {
		t.Fatalf("要說明達到上限，也要留下原因：%v", err)
	}
	l.calls(t, 3, 1)

	l = setup(t, repeat(mockllm.Failure(500, "", nil), 9), nil, func(c *client.Config) { c.MaxCalls = 2 })
	failure = nil
	if _, err := l.client.Generate(context.Background(), call()); !errors.Is(err, client.ErrCallLimit) || !errors.As(err, &failure) {
		t.Errorf("還在第一家就用完次數，也要留下原因：%v", err)
	}
	l.calls(t, 2, 0)
}

func TestTimeouts(t *testing.T) {
	slow := mockllm.Reply{Delay: time.Minute}
	l := setup(t, []mockllm.Reply{slow}, []mockllm.Reply{mockllm.OpenAIText("stop", "備援")}, func(c *client.Config) {
		c.AttemptTimeout, c.Retry.MaxRetries = 200*time.Millisecond, 0
	})
	if _, err := l.client.Generate(context.Background(), call()); err != nil {
		t.Fatalf("單次逾時要換下一家：%v", err)
	}
	l.calls(t, 1, 1)
	if e := l.ledger.Entries()[0]; e.Outcome != "timeout" || e.Source != meter.SourceEstimated || e.Usage.Input == 0 || e.Usage.Output != 0 || !e.Priced || e.Cost == 0 {
		t.Errorf("逾時可能已經計費，要估算輸入：%+v", e)
	}

	l = setup(t, []mockllm.Reply{slow}, []mockllm.Reply{mockllm.OpenAIText("stop", "x")}, func(c *client.Config) { c.TotalTimeout = 200 * time.Millisecond })
	if _, err := l.client.Generate(context.Background(), call()); !errors.Is(err, client.ErrBudget) {
		t.Fatalf("總預算用完要停止：%v", err)
	}
	l.calls(t, 1, 0)

	l = setup(t, []mockllm.Reply{slow}, []mockllm.Reply{mockllm.OpenAIText("stop", "x")}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	if _, err := l.client.Generate(ctx, call()); !errors.Is(err, context.Canceled) || errors.Is(err, client.ErrBudget) {
		t.Fatalf("呼叫端取消要立刻停止：%v", err)
	}
	l.calls(t, 1, 0)
}

func TestStopsThatAreNotAnswers(t *testing.T) {
	tests := []struct {
		reply mockllm.Reply
		want  error
	}{
		{mockllm.AnthropicText("max_tokens", good), client.ErrTruncated}, // 內容剛好是合法 JSON 也不行
		{mockllm.AnthropicText("refusal", good), client.ErrRefused},
		{mockllm.AnthropicText("schema_enforcement_failed", good), client.ErrUnexpectedStop},
		{mockllm.AnthropicText("pause_turn", good), client.ErrUnexpectedStop},
		{mockllm.Reply{Body: `{"stop_reason":"tool_use","content":[{"type":"tool_use","name":"x","input":{}}]}`}, client.ErrUnexpectedStop},
	}
	for _, tt := range tests {
		l := setup(t, []mockllm.Reply{tt.reply, mockllm.AnthropicText("end_turn", good)}, []mockllm.Reply{mockllm.OpenAIText("stop", good)}, nil)
		res, err := l.extract(t, 3)
		var stop *client.StopError
		if res != nil || !errors.Is(err, tt.want) || !errors.As(err, &stop) {
			t.Errorf("%s：%+v %v", tt.reply.Body, res, err)
		}
		l.calls(t, 1, 0) // 不重試，也不換家
	}
	l := setup(t, []mockllm.Reply{mockllm.AnthropicText("future_reason", "ok")}, nil, nil)
	if _, err := l.client.Generate(context.Background(), call()); !errors.Is(err, client.ErrUnexpectedStop) {
		t.Errorf("文字回答遇到不認得的停止原因也要失敗：%v", err)
	}
	l = setup(t, []mockllm.Reply{mockllm.AnthropicText("max_tokens", "一半")}, nil, nil)
	_, err := l.client.Generate(context.Background(), call())
	var stop *client.StopError
	if !errors.As(err, &stop) || stop.Partial != "一半" || strings.Contains(err.Error(), "一半") {
		t.Errorf("文字回答也要標明截斷，內容不放進錯誤訊息：%v", err)
	}
}

func TestJSONRepair(t *testing.T) {
	l := setup(t, []mockllm.Reply{mockllm.AnthropicText("end_turn", negative), mockllm.AnthropicText("end_turn", late), mockllm.AnthropicText("end_turn", good)}, nil, nil)
	res, err := l.extract(t, 2)
	if err != nil || res.Value.Total != 1200 || res.Rounds != 3 || res.Calls != 3 {
		t.Fatalf("%+v %v", res, err)
	}
	l.calls(t, 3, 0)
	seen := l.a.Requests()
	if !strings.Contains(seen[1].Raw, "/total") || !strings.Contains(seen[2].Raw, "付款期限") || !strings.Contains(seen[2].Raw, "機密內容") {
		t.Error("要回饋具體的錯誤，並保留原本的問題")
	}
	if n := len(seen[2].Body["messages"].([]any)); n != 3 {
		t.Errorf("只帶上一輪的回答，訊息應該是 3 則，收到 %d", n)
	}
	for i, e := range l.ledger.Entries() {
		if e.Round != i+1 || e.Call != i+1 || e.Source != meter.SourceExact || e.Cost == 0 {
			t.Errorf("被退回的回答也要計費：%+v", e)
		}
	}
}

func TestJSONRetryLimitIsExactAndFailsClosed(t *testing.T) {
	for _, retries := range []int{0, 1, 3} {
		l := setup(t, repeat(mockllm.AnthropicText("end_turn", late), 9), nil, nil)
		res, err := l.extract(t, retries)
		var invalid *client.ValidationError
		if res != nil || !errors.Is(err, client.ErrValidation) || !errors.As(err, &invalid) || invalid.Rounds != retries+1 || len(invalid.Violations) != 1 {
			t.Fatalf("retries=%d：%+v %v", retries, res, err)
		}
		l.calls(t, retries+1, 0)
	}
}

func TestRepairStaysOnTheProviderThatAnswered(t *testing.T) {
	l := setup(t, []mockllm.Reply{mockllm.Failure(401, "", nil)}, []mockllm.Reply{mockllm.OpenAIText("stop", ""), mockllm.OpenAIText("stop", good)}, nil)
	if res, err := l.extract(t, 1); err != nil || res.Provider != "openai" {
		t.Fatalf("%+v %v", res, err)
	}
	l.calls(t, 1, 2)
	if strings.Contains(l.b.Requests()[1].Raw, `"content":""`) {
		t.Error("空的回答不可以放進下一輪的訊息")
	}
}

func TestRejectedSamplingParamIsDroppedOnce(t *testing.T) {
	reject := func(param string) mockllm.Reply {
		return mockllm.Reply{Status: 400, Body: `{"error":{"type":"invalid_request_error","code":"unsupported_parameter","param":"` + param + `"}}`}
	}
	stale := func(c *client.Config) { c.Targets = []client.Target{{Provider: c.Targets[1].Provider, Model: "stale"}} }
	half := 0.5
	job := call()
	job.Sampling = provider.Sampling{Temperature: &half, TopP: &half}

	l := setup(t, nil, []mockllm.Reply{reject("temperature"), mockllm.OpenAIText("stop", "好")}, stale)
	res, err := l.client.Generate(context.Background(), job)
	if err != nil || len(res.Warnings) != 1 || res.Warnings[0].Param != "temperature" {
		t.Fatalf("%+v %v", res, err)
	}
	l.calls(t, 0, 2)
	if body := l.b.Requests()[1].Body; body["temperature"] != nil || body["top_p"] == nil {
		t.Errorf("只拿掉被指名的參數：%v", body)
	}
	if e := l.ledger.Entries()[1]; e.Priced {
		t.Error("沒有價格的模型不可以標成已定價")
	}

	l = setup(t, nil, repeat(reject("temperature"), 5), stale)
	if _, err := l.client.Generate(context.Background(), job); err == nil {
		t.Fatal("拿掉之後仍然失敗就要停止")
	}
	l.calls(t, 0, 2)

	l = setup(t, nil, repeat(reject("messages"), 5), stale)
	if _, err := l.client.Generate(context.Background(), job); err == nil {
		t.Fatal("其他參數不可以自動拿掉")
	}
	l.calls(t, 0, 1)
}

func TestInputLimitsAndInvalidCalls(t *testing.T) {
	l := setup(t, nil, nil, func(c *client.Config) { c.MaxInputTokens = 8 }) // 「機密內容」估 8
	edits := map[string]struct {
		edit func(*client.Call)
		want error
	}{
		"太長":        {func(c *client.Call) { c.System = "a" }, client.ErrInputTooLarge},
		"沒有租戶":      {func(c *client.Call) { c.Tenant = "" }, client.ErrInvalidCall},
		"沒有訊息":      {func(c *client.Call) { c.Messages = nil }, client.ErrInvalidCall},
		"最後不是 user": {func(c *client.Call) { c.Messages = []provider.Message{{Role: provider.RoleAssistant, Text: "x"}} }, client.ErrInvalidCall},
		"輸出上限太大":    {func(c *client.Call) { c.MaxOutputTokens = 4097 }, client.ErrInvalidCall},
	}
	for name, tt := range edits {
		c := call()
		tt.edit(&c)
		if _, err := l.client.Generate(context.Background(), c); !errors.Is(err, tt.want) {
			t.Errorf("%s：%v", name, err)
		}
	}
	if _, err := l.extract(t, -1); !errors.Is(err, client.ErrInvalidCall) {
		t.Errorf("負的 MaxRetries：%v", err)
	}
	l.calls(t, 0, 0)

	l = setup(t, []mockllm.Reply{mockllm.AnthropicText("end_turn", "ok")}, nil, func(c *client.Config) { c.MaxInputTokens = 8 })
	if _, err := l.client.Generate(context.Background(), call()); err != nil {
		t.Errorf("剛好等於上限要放行：%v", err)
	}
}

func TestMissingUsageIsEstimated(t *testing.T) {
	l := setup(t, []mockllm.Reply{{Body: `{"stop_reason":"end_turn","content":[{"type":"text","text":"abcdefgh"}]}`}}, nil, nil)
	if _, err := l.client.Generate(context.Background(), call()); err != nil {
		t.Fatal(err)
	}
	if e := l.ledger.Entries()[0]; e.Source != meter.SourceEstimated || e.Usage != (provider.Usage{Input: 8, Output: 2}) {
		t.Errorf("%+v", e)
	}
	l = setup(t, []mockllm.Reply{mockllm.Failure(400, "", nil)}, nil, nil)
	_, _ = l.client.Generate(context.Background(), call())
	if e := l.ledger.Entries()[0]; e.Source != meter.SourceNone || e.Cost != 0 {
		t.Errorf("明確被拒絕的請求沒有用量：%+v", e)
	}
}

func TestTelemetry(t *testing.T) {
	l := setup(t, []mockllm.Reply{mockllm.Failure(500, "", nil), mockllm.AnthropicText("end_turn", negative), mockllm.AnthropicText("end_turn", good)}, nil, nil)
	if _, err := l.extract(t, 1); err != nil {
		t.Fatal(err)
	}
	spans := l.spans.GetSpans()
	if len(spans) != 4 || spans[3].Name != "llm.generate_json" || spans[0].Name != "chat claude-sonnet-5-6" {
		t.Fatalf("要有 3 次呼叫加 1 個外層：%v", spans)
	}
	attrs := func(i int) map[string]string {
		m := map[string]string{}
		for _, a := range spans[i].Attributes {
			m[string(a.Key)] = a.Value.Emit()
		}
		return m
	}
	for i := range 3 {
		if spans[i].Parent.SpanID() != spans[3].SpanContext.SpanID() {
			t.Errorf("第 %d 個 span 沒有接在外層底下", i)
		}
	}
	if a := attrs(0); a["error.type"] != "server" || a["gen_ai.usage.input_tokens"] != "" {
		t.Errorf("失敗的 span：%v", a)
	}
	if a := attrs(1); a["gen_ai.provider.name"] != "anthropic" || a["gen_ai.usage.input_tokens"] != "100" || a["gen_ai.output.type"] != "json" || a["app.usage.source"] != "exact" {
		t.Errorf("成功的 span：%v", a)
	}
	logs := l.logs.String()
	if strings.Count(logs, `"msg":"llm.call"`) != 3 || !strings.Contains(logs, spans[0].SpanContext.TraceID().String()) {
		t.Errorf("每次呼叫一行 log，並帶上 trace_id：%s", logs)
	}
	everything := logs
	for i := range spans {
		for _, v := range attrs(i) {
			everything += v
		}
	}
	for _, private := range []string{secret, "機密內容", "第一行", "A-1", "98765"} {
		if strings.Contains(everything, private) {
			t.Errorf("log 或 span 出現了 %q", private)
		}
	}
}

func TestConcurrentUse(t *testing.T) {
	const n = 50
	l := setup(t, repeat(mockllm.AnthropicText("end_turn", "ok"), n), nil, nil)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if _, err := l.client.Generate(context.Background(), call()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	want := meter.Total{Calls: n, Exact: n * (100*2_000_000 + 20*10_000_000)}
	if got := l.ledger.Totals(func(e meter.Entry) string { return e.Tenant })["acme"]; got != want {
		t.Errorf("%+v，預期 %+v", got, want)
	}
}

func TestConfigIsChecked(t *testing.T) {
	if _, err := client.New(client.Config{}); err == nil {
		t.Error("空的設定應該失敗")
	}
}
