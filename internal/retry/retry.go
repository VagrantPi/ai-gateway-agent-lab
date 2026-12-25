// Package retry 計算退避時間。時鐘與亂數都可以替換，測試不用真的等待。
package retry

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"
)

// Policy 的 MaxRetries 是「第一次之後」最多再試幾次，所以總次數是 MaxRetries+1。
type Policy struct {
	MaxRetries int
	Base       time.Duration
	Max        time.Duration
}

func (p Policy) Validate() error {
	if p.MaxRetries < 0 {
		return errors.New("retry: MaxRetries 不可以是負數")
	}
	if p.Base <= 0 || p.Max < p.Base {
		return errors.New("retry: 需要 0 < Base <= Max")
	}
	return nil
}

// Delay 計算第 retry 次重試（從 0 開始）之前要等多久。
//
// 使用 full jitter：在 0 到指數上限之間隨機，避免大家同時醒來。
// 供應商給了 after 時，它是下限，再加一點隨機時間錯開。
func (p Policy) Delay(retry int, after time.Duration, random func() float64) time.Duration {
	ceiling := p.Base
	for range retry {
		if ceiling >= p.Max/2 { // 先比較再相乘，避免溢位
			ceiling = p.Max
			break
		}
		ceiling *= 2
	}
	if after > 0 {
		return after + time.Duration(random()*float64(p.Base))
	}
	return time.Duration(random() * float64(ceiling))
}

type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func RealClock() Clock { return realClock{} }

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func Random() float64 { return rand.Float64() }
