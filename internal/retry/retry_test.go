package retry

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDelay(t *testing.T) {
	p := Policy{MaxRetries: 3, Base: 100 * time.Millisecond, Max: time.Second}
	full := func() float64 { return 1 }
	none := func() float64 { return 0 }
	for retry, want := range []time.Duration{100, 200, 400, 800, 1000, 1000} {
		if got := p.Delay(retry, 0, full); got != want*time.Millisecond {
			t.Errorf("第 %d 次：%v，預期 %v", retry, got, want*time.Millisecond)
		}
	}
	if got := p.Delay(3, 0, none); got != 0 {
		t.Errorf("full jitter 的下限要是 0，收到 %v", got)
	}
	if got := p.Delay(0, 5*time.Second, none); got != 5*time.Second {
		t.Errorf("Retry-After 是下限，就算超過 Max 也要遵守，收到 %v", got)
	}
	if got := p.Delay(0, 5*time.Second, full); got != 5100*time.Millisecond {
		t.Errorf("Retry-After 之後要錯開，收到 %v", got)
	}
	if got := (Policy{Base: time.Hour, Max: 1 << 62}).Delay(1000, 0, full); got <= 0 {
		t.Errorf("次數很多時不可以溢位，收到 %v", got)
	}
}

func TestValidate(t *testing.T) {
	for _, p := range []Policy{{MaxRetries: -1, Base: 1, Max: 1}, {Base: 0, Max: 1}, {Base: 2, Max: 1}} {
		if p.Validate() == nil {
			t.Errorf("%+v 應該不合法", p)
		}
	}
	if err := (Policy{Base: 1, Max: 1}).Validate(); err != nil {
		t.Error(err)
	}
}

func TestRealClockSleepStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := RealClock().Sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消後要立刻回來，收到 %v", err)
	}
}
