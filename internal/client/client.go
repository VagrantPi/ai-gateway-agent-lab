// Package client 把 provider、retry、meter、schema 與 telemetry 組成一個可以上線使用的 LLM client。
package client

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/VagrantPi/ai-gateway-agent-lab/internal/meter"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/retry"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/telemetry"
)

// Target 是一個可以使用的模型。Config.Targets 的順序就是 fallback 的順序。
type Target struct {
	Provider provider.Provider
	Model    string
}

type Config struct {
	Targets []Target
	Retry   retry.Policy // 每一家各自計算

	AttemptTimeout time.Duration // 單次 HTTP 呼叫
	TotalTimeout   time.Duration // 整個請求，包含重試、等待、換供應商與修復
	MaxCalls       int           // 整個請求最多幾次 HTTP 呼叫，避免重試 × 換家 × 修復相乘

	MaxInputTokens  int64 // 用估算值比較，見 meter.EstimateTokens
	MaxOutputTokens int

	Prices meter.Prices
}

// DefaultConfig 只差 Targets。數字是保守的起點，請依自己的流量調整。
func DefaultConfig(targets ...Target) Config {
	return Config{
		Targets:         targets,
		Retry:           retry.Policy{MaxRetries: 2, Base: 500 * time.Millisecond, Max: 8 * time.Second},
		AttemptTimeout:  60 * time.Second,
		TotalTimeout:    2 * time.Minute,
		MaxCalls:        8,
		MaxInputTokens:  50_000,
		MaxOutputTokens: 4_096,
		Prices:          meter.DefaultPrices(),
	}
}

func (c Config) validate() error {
	if len(c.Targets) == 0 {
		return errors.New("client: 至少要有一個 Target")
	}
	for i, t := range c.Targets {
		if t.Provider == nil || t.Model == "" {
			return fmt.Errorf("client: Targets[%d] 缺少 Provider 或 Model", i)
		}
	}
	if err := c.Retry.Validate(); err != nil {
		return err
	}
	if c.AttemptTimeout <= 0 || c.TotalTimeout <= 0 || c.MaxCalls <= 0 || c.MaxInputTokens <= 0 || c.MaxOutputTokens <= 0 {
		return errors.New("client: 逾時、次數與長度上限都要大於 0")
	}
	return nil
}

type Client struct {
	cfg       Config
	recorder  meter.Recorder
	telemetry *telemetry.Telemetry
	clock     retry.Clock
	random    func() float64
}

type options struct {
	recorder meter.Recorder
	tracer   trace.TracerProvider
	logger   *slog.Logger
	clock    retry.Clock
	random   func() float64
}

type Option func(*options)

func WithRecorder(r meter.Recorder) Option              { return func(o *options) { o.recorder = r } }
func WithTracerProvider(tp trace.TracerProvider) Option { return func(o *options) { o.tracer = tp } }
func WithLogger(l *slog.Logger) Option                  { return func(o *options) { o.logger = l } }
func WithClock(c retry.Clock, random func() float64) Option {
	return func(o *options) { o.clock, o.random = c, random }
}

func New(cfg Config, opts ...Option) (*Client, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	o := options{recorder: &meter.Ledger{}, clock: retry.RealClock(), random: retry.Random}
	for _, opt := range opts {
		opt(&o)
	}
	cfg.Targets = append([]Target(nil), cfg.Targets...)
	return &Client{cfg: cfg, recorder: o.recorder, telemetry: telemetry.New(o.tracer, o.logger), clock: o.clock, random: o.random}, nil
}

// Call 是一次業務請求。Tenant 與 Feature 用來分攤成本。
type Call struct {
	RequestID string // 空字串會自動產生
	Tenant    string
	Feature   string

	System          string
	Messages        []provider.Message
	MaxOutputTokens int // 0 使用 Config 的上限
	Sampling        provider.Sampling
	Tools           []provider.Tool
}

type Result struct {
	RequestID string
	Provider  string
	Model     string
	Text      string
	ToolCalls []provider.ToolCall
	Stop      provider.StopReason
	Usage     *provider.Usage
	Warnings  []provider.Warning
	Calls     int // 用了幾次 HTTP 呼叫
}

// Generate 取得一個文字回答或工具呼叫。
// 被截斷或拒答時回傳 *StopError，不會混進正常的結果。
func (c *Client) Generate(ctx context.Context, call Call) (*Result, error) {
	call, err := c.prepare(call)
	if err != nil {
		return nil, err
	}
	s, done := c.begin(ctx, "llm.generate", call)
	res, err := s.run(call, nil)
	err = done(err)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (c *Client) prepare(call Call) (Call, error) {
	if call.Tenant == "" || call.Feature == "" {
		return call, fmt.Errorf("%w：Tenant 與 Feature 必填，否則成本無法分攤", ErrInvalidCall)
	}
	if len(call.Messages) == 0 || call.Messages[len(call.Messages)-1].Role != provider.RoleUser {
		return call, fmt.Errorf("%w：最後一則訊息要是 user", ErrInvalidCall)
	}
	for i, m := range call.Messages {
		if m.Text == "" || (m.Role != provider.RoleUser && m.Role != provider.RoleAssistant) {
			return call, fmt.Errorf("%w：Messages[%d] 是空的或角色不對", ErrInvalidCall, i)
		}
	}
	for i, t := range call.Tools {
		if t.Name == "" || !provider.IsJSONObject(t.InputSchema) {
			return call, fmt.Errorf("%w：Tools[%d] 缺少名稱或 InputSchema", ErrInvalidCall, i)
		}
	}
	if call.MaxOutputTokens < 0 || call.MaxOutputTokens > c.cfg.MaxOutputTokens {
		return call, fmt.Errorf("%w：MaxOutputTokens 要在 0 到 %d 之間", ErrInvalidCall, c.cfg.MaxOutputTokens)
	}
	if call.MaxOutputTokens == 0 {
		call.MaxOutputTokens = c.cfg.MaxOutputTokens
	}
	if call.RequestID == "" {
		call.RequestID = rand.Text()
	}
	return call, nil
}

// session 是一個業務請求的共用狀態。修復的每一輪都用同一份預算。
type session struct {
	c        *Client
	ctx      context.Context
	deadline time.Time
	calls    int
	target   int // 目前用到第幾家，只會往後走
	round    int
}

func (c *Client) begin(parent context.Context, name string, call Call) (*session, func(error) error) {
	s := &session{c: c, deadline: c.clock.Now().Add(c.cfg.TotalTimeout), round: 1}
	ctx, cancel := context.WithTimeout(parent, c.cfg.TotalTimeout)
	ctx, end := c.telemetry.StartCall(ctx, name, call.RequestID, call.Tenant, call.Feature)
	s.ctx = ctx
	return s, func(err error) error {
		if err != nil {
			// 分清楚是呼叫端不要了，還是我們自己的預算用完。
			if parent.Err() != nil {
				err = errors.Join(parent.Err(), err)
			} else if ctx.Err() != nil {
				err = errors.Join(ErrBudget, err)
			}
		}
		end(s.calls, err)
		cancel()
		return err
	}
}

// run 從目前的供應商開始，失敗時依序往後換。
func (s *session) run(call Call, output *provider.OutputSchema) (*Result, error) {
	if n := estimateInput(call, output); n > s.c.cfg.MaxInputTokens {
		return nil, fmt.Errorf("%w：估計 %d，上限 %d", ErrInputTooLarge, n, s.c.cfg.MaxInputTokens)
	}
	var failures []error
	for {
		target := s.c.cfg.Targets[s.target]
		res, err := s.try(target, call, output)
		if err == nil {
			if err := stopError(res, target.Provider.Name()); err != nil {
				return nil, err
			}
			return &Result{
				RequestID: call.RequestID, Provider: target.Provider.Name(), Model: target.Model,
				Text: res.Text, ToolCalls: res.ToolCalls, Stop: res.Stop, Usage: res.Usage, Warnings: res.Warnings, Calls: s.calls,
			}, nil
		}
		var failure *provider.Error
		if s.ctx.Err() != nil || errors.Is(err, ErrCallLimit) || !errors.As(err, &failure) || !failure.CanFallback() {
			return nil, errors.Join(append(failures, err)...)
		}
		failures = append(failures, err)
		if s.target == len(s.c.cfg.Targets)-1 {
			return nil, &FailedError{Failures: failures}
		}
		s.target++
		s.c.telemetry.Fallback(s.ctx, call.RequestID, target.Provider.Name(), s.c.cfg.Targets[s.target].Provider.Name())
	}
}

// try 對同一家重試，最多 Retry.MaxRetries 次。
func (s *session) try(target Target, call Call, output *provider.OutputSchema) (*provider.Response, error) {
	req := provider.Request{
		Model: target.Model, System: call.System, Messages: call.Messages, MaxOutputTokens: call.MaxOutputTokens,
		Sampling: call.Sampling, Tools: call.Tools, Output: output,
	}
	var rejected []provider.Warning
	var last error
	for retries := 0; ; {
		if s.calls >= s.c.cfg.MaxCalls {
			return nil, errors.Join(ErrCallLimit, last)
		}
		res, err := s.attempt(target, req, call)
		if err == nil {
			res.Warnings = append(rejected, res.Warnings...)
			return res, nil
		}
		last = err
		var failure *provider.Error
		if !errors.As(err, &failure) || s.ctx.Err() != nil {
			return nil, err
		}
		// 能力表過期時，供應商會指名哪個取樣參數不能用。拿掉它再送，每個參數最多一次。
		if failure.Kind == provider.KindInvalidRequest {
			if sampling, ok := req.Sampling.Without(failure.Param); ok {
				req.Sampling = sampling
				rejected = append(rejected, provider.Warning{Param: failure.Param, Reason: "供應商拒收，已拿掉重送"})
				s.c.telemetry.ParamRejected(s.ctx, call.RequestID, target.Model, failure.Param)
				continue
			}
		}
		if !failure.Retryable() || retries >= s.c.cfg.Retry.MaxRetries {
			return nil, err
		}
		wait := s.c.cfg.Retry.Delay(retries, failure.RetryAfter, s.c.random)
		if !s.c.clock.Now().Add(wait).Before(s.deadline) {
			return nil, err // 等完就沒有時間了，不如現在換下一家
		}
		retries++
		s.c.telemetry.Retry(s.ctx, call.RequestID, target.Provider.Name(), retries, wait)
		if err := s.c.clock.Sleep(s.ctx, wait); err != nil {
			return nil, err
		}
	}
}

// attempt 送出一次 HTTP 呼叫。不管成功失敗，都會記一筆帳。
func (s *session) attempt(target Target, req provider.Request, call Call) (*provider.Response, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	s.calls++
	name := target.Provider.Name()
	ctx, cancel := context.WithTimeout(s.ctx, s.c.cfg.AttemptTimeout)
	defer cancel()
	ctx, end := s.c.telemetry.StartAttempt(ctx, name, req)

	started := s.c.clock.Now()
	res, err := target.Provider.Generate(ctx, req)
	entry := meter.Entry{
		Time: started, RequestID: call.RequestID, Tenant: call.Tenant, Feature: call.Feature,
		Provider: name, Model: req.Model, Round: s.round, Call: s.calls, Latency: s.c.clock.Now().Sub(started),
	}
	entry.Outcome, entry.Source, entry.Usage = measure(res, err, call, req.Output)
	if entry.Source != meter.SourceNone {
		entry.Cost, entry.Priced = s.c.cfg.Prices.Cost(name, req.Model, entry.Usage)
	}
	s.c.recorder.Record(entry)
	end(res, err, entry)
	return res, err
}

func measure(res *provider.Response, err error, call Call, output *provider.OutputSchema) (string, meter.Source, provider.Usage) {
	if err == nil {
		if res.Usage != nil {
			return string(res.Stop), meter.SourceExact, *res.Usage
		}
		texts := []string{res.Text}
		for _, t := range res.ToolCalls {
			texts = append(texts, t.Name, string(t.Input))
		}
		return string(res.Stop), meter.SourceEstimated, provider.Usage{Input: estimateInput(call, output), Output: meter.EstimateTokens(texts...)}
	}
	var failure *provider.Error
	if !errors.As(err, &failure) {
		return "error", meter.SourceNone, provider.Usage{}
	}
	switch failure.Kind {
	case provider.KindTimeout, provider.KindNetwork, provider.KindCanceled, provider.KindBadResponse:
		// 請求已經送到，但沒拿到完整回應。供應商可能照樣計費，所以至少記下輸入。
		if failure.Sent && (failure.Status == 0 || failure.Status == 200) {
			return string(failure.Kind), meter.SourceEstimated, provider.Usage{Input: estimateInput(call, output)}
		}
	}
	return string(failure.Kind), meter.SourceNone, provider.Usage{}
}

func estimateInput(call Call, output *provider.OutputSchema) int64 {
	texts := []string{call.System}
	for _, m := range call.Messages {
		texts = append(texts, m.Text)
	}
	for _, t := range call.Tools {
		texts = append(texts, t.Name, t.Description, string(t.InputSchema))
	}
	if output != nil {
		texts = append(texts, string(output.Schema))
	}
	return meter.EstimateTokens(texts...)
}
