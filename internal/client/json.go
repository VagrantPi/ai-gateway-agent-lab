package client

import (
	"context"
	"fmt"
	"slices"

	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/schema"
)

// JSONCall 要求模型輸出符合 Schema 的 JSON，並轉成 T。
type JSONCall[T any] struct {
	Call
	Schema *schema.Schema
	// Check 是業務檢查，例如結束日期不能早於開始日期。只有通過 Schema 之後才會執行。
	Check func(T) []schema.Violation
	// MaxRetries 是第一輪之後最多再請模型修正幾次，所以總輪數是 MaxRetries+1。
	// 連線失敗的重試另外計算，見 Config.Retry。
	MaxRetries int
}

type JSONResult[T any] struct {
	Value T
	Result
	Rounds int
}

// GenerateJSON 只有在回答完整、符合 schema，也通過業務檢查時才會成功。
// 其他情況一律回傳錯誤與 nil，要不要降級由呼叫端決定。
func GenerateJSON[T any](ctx context.Context, c *Client, job JSONCall[T]) (*JSONResult[T], error) {
	if job.Schema == nil || job.MaxRetries < 0 {
		return nil, fmt.Errorf("%w：需要 Schema，而且 MaxRetries 不可以是負數", ErrInvalidCall)
	}
	if len(job.Tools) > 0 {
		return nil, fmt.Errorf("%w：結構化輸出不可以同時提供工具", ErrInvalidCall)
	}
	call, err := c.prepare(job.Call)
	if err != nil {
		return nil, err
	}
	s, done := c.begin(ctx, "llm.generate_json", call)
	res, err := generateJSON(s, call, job)
	if err = done(err); err != nil {
		return nil, err
	}
	return res, nil
}

func generateJSON[T any](s *session, call Call, job JSONCall[T]) (*JSONResult[T], error) {
	output := &provider.OutputSchema{Name: job.Schema.Name(), Schema: job.Schema.Raw()}
	original := call.Messages
	for {
		// run 遇到截斷、拒答或不認得的停止原因就會回傳錯誤，走不到下面的解析。
		// 截斷的內容偶爾也是合法 JSON，所以一定要先看停止原因。
		res, err := s.run(call, output)
		if err != nil {
			return nil, err
		}
		if res.Stop != provider.StopEndTurn {
			return nil, &StopError{Kind: ErrUnexpectedStop, Provider: res.Provider, RawStop: string(res.Stop), Partial: res.Text}
		}
		value, violations := parse(res.Text, job)
		if len(violations) == 0 {
			return &JSONResult[T]{Value: value, Result: *res, Rounds: s.round}, nil
		}
		s.c.telemetry.Invalid(s.ctx, call.RequestID, s.round, len(violations))
		if s.round > job.MaxRetries {
			return nil, &ValidationError{Rounds: s.round, Violations: violations}
		}
		s.round++
		// 只帶上一輪的回答，不累積全部歷史，避免輸入越來越長。
		call.Messages = slices.Clone(original)
		if res.Text != "" {
			call.Messages = append(call.Messages, provider.Message{Role: provider.RoleAssistant, Text: res.Text})
		}
		call.Messages = append(call.Messages, provider.Message{Role: provider.RoleUser, Text: schema.Feedback(violations)})
	}
}

func parse[T any](text string, job JSONCall[T]) (T, []schema.Violation) {
	var zero T
	if violations := job.Schema.Validate(text); len(violations) > 0 {
		return zero, violations
	}
	value, violations := schema.Decode[T](text)
	if len(violations) > 0 {
		return zero, violations
	}
	if job.Check != nil {
		if violations := job.Check(value); len(violations) > 0 {
			return zero, violations
		}
	}
	return value, nil
}
