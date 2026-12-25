package client

import (
	"errors"
	"fmt"
	"strings"

	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/schema"
)

// 用 errors.Is 判斷失敗的種類。
var (
	ErrInvalidCall    = errors.New("請求設定不合法")
	ErrInputTooLarge  = errors.New("輸入超過上限")
	ErrTruncated      = errors.New("回答被截斷")
	ErrRefused        = errors.New("模型拒答或被安全機制阻擋")
	ErrUnexpectedStop = errors.New("停止原因不在預期內")
	ErrValidation     = errors.New("結構化輸出沒有通過檢查")
	ErrBudget         = errors.New("超過總時間預算")
	ErrCallLimit      = errors.New("超過呼叫次數上限")
	ErrAllFailed      = errors.New("所有供應商都失敗")
)

// StopError 表示模型有回應，但不能當成完成的答案。
type StopError struct {
	Kind     error // ErrTruncated、ErrRefused 或 ErrUnexpectedStop
	Provider string
	RawStop  string
	// Partial 是收到的文字，只能拿來顯示或除錯。不可以解析，也不可以接上下一次的回答。
	Partial string
}

func (e *StopError) Error() string {
	return fmt.Sprintf("%v（%s stop=%s）", e.Kind, e.Provider, e.RawStop)
}
func (e *StopError) Unwrap() error { return e.Kind }

// ValidationError 表示用完全部輪數仍然不合格。
type ValidationError struct {
	Rounds     int
	Violations []schema.Violation // 最後一輪的問題，可能包含模型輸出的值
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("%v：試了 %d 輪，還有 %d 項", ErrValidation, e.Rounds, len(e.Violations))
}
func (e *ValidationError) Unwrap() error { return ErrValidation }

// FailedError 依順序保留每一家最後的錯誤。
type FailedError struct{ Failures []error }

func (e *FailedError) Error() string {
	parts := make([]string, len(e.Failures))
	for i, err := range e.Failures {
		parts[i] = err.Error()
	}
	return ErrAllFailed.Error() + "：" + strings.Join(parts, "；")
}
func (e *FailedError) Unwrap() []error { return append([]error{ErrAllFailed}, e.Failures...) }

func stopError(res *provider.Response, providerName string) error {
	kind := ErrUnexpectedStop
	switch res.Stop {
	case provider.StopEndTurn, provider.StopToolUse:
		return nil
	case provider.StopMaxTokens:
		kind = ErrTruncated
	case provider.StopRefusal:
		kind = ErrRefused
	}
	return &StopError{Kind: kind, Provider: providerName, RawStop: res.RawStop, Partial: res.Text}
}
