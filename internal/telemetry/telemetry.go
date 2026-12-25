// Package telemetry 是 log 與 OpenTelemetry span 的唯一出口。
//
// 這裡只記錄中繼資料。prompt、模型的回答、key 與供應商的錯誤說明都不會寫出去。
// gen_ai.* 屬性依 open-telemetry/semantic-conventions-genai（2026-12-26 查看），
// 規範仍在 Development 階段，名稱可能改變，所以集中在這個檔案。
package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/VagrantPi/ai-gateway-agent-lab/internal/meter"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider"
)

const scope = "github.com/VagrantPi/ai-gateway-agent-lab"

type Telemetry struct {
	tracer trace.Tracer
	log    *slog.Logger
}

// New 的兩個參數都可以是 nil：分別使用全域的 TracerProvider，以及不輸出 log。
func New(tp trace.TracerProvider, log *slog.Logger) *Telemetry {
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Telemetry{tracer: tp.Tracer(scope), log: log}
}

// StartCall 包住整個請求，包含重試、換供應商與修復。
func (t *Telemetry) StartCall(ctx context.Context, name, requestID, tenant, feature string) (context.Context, func(calls int, err error)) {
	ctx, span := t.tracer.Start(ctx, name, trace.WithAttributes(
		attribute.String("app.request_id", requestID),
		attribute.String("app.tenant", tenant),
		attribute.String("app.feature", feature),
	))
	return ctx, func(calls int, err error) {
		span.SetAttributes(attribute.Int("app.llm.calls", calls))
		if err != nil {
			span.SetStatus(codes.Error, "request failed")
		}
		span.End()
	}
}

// StartAttempt 對應一次 HTTP 呼叫。
func (t *Telemetry) StartAttempt(ctx context.Context, providerName string, req provider.Request) (context.Context, func(*provider.Response, error, meter.Entry)) {
	outputType := "text"
	if req.Output != nil {
		outputType = "json"
	}
	ctx, span := t.tracer.Start(ctx, "chat "+req.Model, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("gen_ai.provider.name", providerName),
		attribute.String("gen_ai.request.model", req.Model),
		attribute.Int("gen_ai.request.max_tokens", req.MaxOutputTokens),
		attribute.String("gen_ai.output.type", outputType),
	))
	return ctx, func(res *provider.Response, err error, e meter.Entry) {
		defer span.End()
		span.SetAttributes(
			attribute.Int("app.llm.call", e.Call),
			attribute.Int("app.llm.round", e.Round),
			attribute.String("app.usage.source", string(e.Source)),
		)
		level := slog.LevelInfo
		fields := []any{
			"request_id", e.RequestID, "tenant", e.Tenant, "feature", e.Feature,
			"provider", e.Provider, "model", e.Model, "round", e.Round, "call", e.Call,
			"outcome", e.Outcome, "latency_ms", e.Latency.Milliseconds(),
			"usage_source", e.Source, "input_tokens", e.Usage.TotalInput(), "output_tokens", e.Usage.Output,
		}
		if e.Priced {
			span.SetAttributes(attribute.Int64("app.cost.pico_usd", int64(e.Cost)))
			fields = append(fields, "cost_usd", e.Cost.String())
		}
		if sc := span.SpanContext(); sc.IsValid() {
			fields = append(fields, "trace_id", sc.TraceID().String(), "span_id", sc.SpanID().String())
		}
		if res != nil {
			span.SetAttributes(
				attribute.String("gen_ai.response.id", res.ID),
				attribute.String("gen_ai.response.model", res.Model),
				attribute.StringSlice("gen_ai.response.finish_reasons", []string{res.RawStop}),
			)
			if res.Usage != nil { // 估算值不寫進標準屬性，避免被當成供應商回報的數字
				span.SetAttributes(
					attribute.Int64("gen_ai.usage.input_tokens", res.Usage.TotalInput()),
					attribute.Int64("gen_ai.usage.output_tokens", res.Usage.Output),
				)
				for name, n := range map[string]int64{
					"gen_ai.usage.cache_read.input_tokens":  res.Usage.CacheRead,
					"gen_ai.usage.cache_write.input_tokens": res.Usage.CacheWrite,
					"gen_ai.usage.reasoning.output_tokens":  res.Usage.Reasoning,
				} {
					if n > 0 {
						span.SetAttributes(attribute.Int64(name, n))
					}
				}
			}
			for _, w := range res.Warnings {
				t.log.WarnContext(ctx, "llm.param_degraded", "request_id", e.RequestID, "model", e.Model, "param", w.Param, "reason", w.Reason)
			}
		}
		if err != nil {
			level = slog.LevelWarn
			span.SetAttributes(attribute.String("error.type", e.Outcome))
			span.SetStatus(codes.Error, e.Outcome)
			var failure *provider.Error
			if errors.As(err, &failure) {
				fields = append(fields, "status", failure.Status, "code", failure.Code, "provider_request_id", failure.RequestID)
			}
		}
		t.log.Log(ctx, level, "llm.call", fields...)
	}
}

func (t *Telemetry) Retry(ctx context.Context, requestID, providerName string, retry int, wait time.Duration) {
	t.log.InfoContext(ctx, "llm.retry", "request_id", requestID, "provider", providerName, "retry", retry, "wait_ms", wait.Milliseconds())
}

func (t *Telemetry) Fallback(ctx context.Context, requestID, from, to string) {
	t.log.WarnContext(ctx, "llm.fallback", "request_id", requestID, "from", from, "to", to)
}

func (t *Telemetry) ParamRejected(ctx context.Context, requestID, model, param string) {
	t.log.WarnContext(ctx, "llm.param_rejected", "request_id", requestID, "model", model, "param", param, "hint", "請更新能力表，避免每次都多送一次")
}

// Invalid 只記數量，因為說明文字可能包含模型輸出的內容。
func (t *Telemetry) Invalid(ctx context.Context, requestID string, round, violations int) {
	t.log.WarnContext(ctx, "llm.output_invalid", "request_id", requestID, "round", round, "violations", violations)
}
