// demo 示範 client 遇到各種狀況時的行為。
// 預設連到離線的假供應商，不需要 API key。加上 -live 才會呼叫真的 API，而且會計費。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/VagrantPi/ai-gateway-agent-lab/examples"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/client"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/meter"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/mockllm"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider/anthropic"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider/openai"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/schema"
)

func main() {
	live := flag.Bool("live", false, "呼叫真的 API，會產生費用")
	verbose := flag.Bool("v", false, "把結構化 log 印到 stderr")
	flag.Parse()

	logger := slog.New(slog.DiscardHandler)
	if *verbose {
		logger = slog.New(slog.NewJSONHandler(os.Stderr, nil))
	}
	run := runMock
	if *live {
		run = runLive
	}
	if err := run(context.Background(), os.Stdout, logger); err != nil {
		fmt.Fprintln(os.Stderr, "失敗：", err)
		os.Exit(1)
	}
}

const good = `{"reason":"標題下方寫明","invoice_no":"A-1","issued_on":"2026-12-01","due_on":"2026-12-31","currency":"TWD","total":1200}`

type scenario struct {
	name           string
	claude, openai []mockllm.Reply
}

func scenarios() []scenario {
	late := strings.Replace(good, "2026-12-31", "2026-11-01", 1)
	ok, wrong := mockllm.AnthropicText("end_turn", good), mockllm.AnthropicText("end_turn", late)
	return []scenario{
		{"正常", []mockllm.Reply{ok}, nil},
		{"限流一次，重試後成功", []mockllm.Reply{mockllm.Failure(429, "", nil), ok}, nil},
		{"額度用完，不重試，直接換供應商", []mockllm.Reply{mockllm.Failure(429, "enforced_spend_limit_reached", nil)}, []mockllm.Reply{mockllm.OpenAIText("stop", good)}},
		{"付款期限不合理，回饋後修正", []mockllm.Reply{wrong, ok}, nil},
		{"一直修不好，停止並回報錯誤", []mockllm.Reply{wrong, wrong, wrong}, nil},
		{"被截斷，就算內容剛好是合法 JSON 也不採用", []mockllm.Reply{mockllm.AnthropicText("max_tokens", good)}, nil},
	}
}

func runMock(ctx context.Context, out io.Writer, logger *slog.Logger) error {
	ledger := &meter.Ledger{}
	for i, s := range scenarios() {
		fmt.Fprintf(out, "%d. %s\n", i+1, s.name)
		if err := runScenario(ctx, out, logger, ledger, s); err != nil {
			return err
		}
	}
	printTotals(out, ledger)
	return nil
}

func runScenario(ctx context.Context, out io.Writer, logger *slog.Logger, ledger *meter.Ledger, s scenario) error {
	a, b := mockllm.New(s.claude...), mockllm.New(s.openai...)
	defer a.Close()
	defer b.Close()
	first, err := anthropic.New(anthropic.Config{APIKey: "mock", BaseURL: a.URL})
	if err != nil {
		return err
	}
	second, err := openai.New(openai.Config{APIKey: "mock", BaseURL: b.URL + "/v1"})
	if err != nil {
		return err
	}
	cfg := client.DefaultConfig(client.Target{Provider: first, Model: "claude-sonnet-5-6"}, client.Target{Provider: second, Model: "gpt-6.2-sol"})
	cfg.Retry.Base = 10 * time.Millisecond // 示範用，不需要真的等
	c, err := client.New(cfg, client.WithRecorder(ledger), client.WithLogger(logger))
	if err != nil {
		return err
	}
	res, err := extract(ctx, c)
	report(out, res, err)
	return nil
}

func runLive(ctx context.Context, out io.Writer, logger *slog.Logger) error {
	var targets []client.Target
	if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" {
		p, err := anthropic.New(anthropic.Config{APIKey: key})
		if err != nil {
			return err
		}
		targets = append(targets, client.Target{Provider: p, Model: os.Getenv("ANTHROPIC_MODEL")})
	}
	if key := os.Getenv("OPENAI_API_KEY"); key != "" {
		p, err := openai.New(openai.Config{APIKey: key, BaseURL: os.Getenv("OPENAI_BASE_URL")})
		if err != nil {
			return err
		}
		targets = append(targets, client.Target{Provider: p, Model: os.Getenv("OPENAI_MODEL")})
	}
	if len(targets) == 0 {
		return errors.New("-live 需要 ANTHROPIC_API_KEY 或 OPENAI_API_KEY，以及對應的 *_MODEL")
	}
	ledger := &meter.Ledger{}
	c, err := client.New(client.DefaultConfig(targets...), client.WithRecorder(ledger), client.WithLogger(logger))
	if err != nil {
		return err
	}
	res, err := extract(ctx, c)
	report(out, res, err)
	printTotals(out, ledger)
	return err
}

func extract(ctx context.Context, c *client.Client) (*client.JSONResult[examples.Invoice], error) {
	s, err := schema.Compile("invoice", examples.InvoiceSchema)
	if err != nil {
		return nil, err
	}
	return client.GenerateJSON(ctx, c, client.JSONCall[examples.Invoice]{
		Call: client.Call{
			Tenant: "demo", Feature: "invoice",
			System:   "從文字中擷取發票資料。",
			Messages: []provider.Message{{Role: provider.RoleUser, Text: "發票 A-1，2026-12-01 開立，2026-12-31 前付款，合計新台幣 1200 元。"}},
		},
		Schema: s, Check: examples.CheckInvoice, MaxRetries: 2,
	})
}

func report(out io.Writer, res *client.JSONResult[examples.Invoice], err error) {
	if err != nil {
		fmt.Fprintf(out, "   失敗：%v\n", err)
		return
	}
	fmt.Fprintf(out, "   成功：%s %s %d（%s，%d 輪，%d 次呼叫）\n", res.Value.InvoiceNo, res.Value.Currency, res.Value.Total, res.Provider, res.Rounds, res.Calls)
	for _, w := range res.Warnings {
		fmt.Fprintf(out, "   警告：%s %s\n", w.Param, w.Reason)
	}
}

func printTotals(out io.Writer, ledger *meter.Ledger) {
	fmt.Fprintln(out, "帳本")
	totals := ledger.Totals(func(e meter.Entry) string { return e.Provider })
	for _, name := range []string{"anthropic", "openai"} {
		if t, ok := totals[name]; ok {
			fmt.Fprintf(out, "   %s：%d 次呼叫，exact %v，estimated %v，未定價 %d 次\n", name, t.Calls, t.Exact, t.Estimated, t.Unpriced)
		}
	}
}
