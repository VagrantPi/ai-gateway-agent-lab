package meter

import (
	"sync"
	"testing"

	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider"
)

func TestCost(t *testing.T) {
	prices := Prices{"p/m": {
		Rates:     Rates{Input: 100_000, CacheRead: 10_000, CacheWrite: 125_000, Output: 500_000},
		LongAbove: 1000,
		Long:      &Rates{Input: 500_000, CacheRead: 50_000, CacheWrite: 625_000, Output: 2_500_000},
	}}
	tests := []struct {
		name  string
		usage provider.Usage
		want  PicoUSD
	}{
		{"四種 token 各用各的價格", provider.Usage{Input: 1, CacheRead: 2, CacheWrite: 3, Output: 4}, 100_000 + 20_000 + 375_000 + 2_000_000},
		{"剛好在門檻上仍是一般價格", provider.Usage{Input: 1000}, 100_000_000},
		{"門檻計入快取，超過就整筆改價", provider.Usage{Input: 1, CacheRead: 1000}, 500_000 + 50_000_000},
	}
	for _, tt := range tests {
		if got, ok := prices.Cost("p", "m", tt.usage); !ok || got != tt.want {
			t.Errorf("%s：%d，預期 %d", tt.name, got, tt.want)
		}
	}
	if _, ok := prices.Cost("p", "unknown", provider.Usage{Input: 1}); ok {
		t.Error("沒有價格的模型不可以當成 0 元")
	}
	if got := PicoUSD(1_234_500_000_000).String(); got != "$1.234500000000" {
		t.Error(got)
	}
}

func TestEstimateTokens(t *testing.T) {
	for text, want := range map[string]int64{"": 0, "a": 1, "abcd": 1, "abcde": 2, "你好": 4, "你a": 3} {
		if got := EstimateTokens(text); got != want {
			t.Errorf("%q：%d，預期 %d", text, got, want)
		}
	}
}

func TestLedgerConcurrentTotals(t *testing.T) {
	var ledger Ledger
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			ledger.Record(Entry{Tenant: "a", Source: SourceExact, Priced: true, Cost: 2})
			ledger.Record(Entry{Tenant: "a", Source: SourceEstimated, Priced: true, Cost: 3})
			ledger.Record(Entry{Tenant: "a", Source: SourceExact})
			ledger.Record(Entry{Tenant: "b", Source: SourceNone})
			_ = ledger.Entries()
		})
	}
	wg.Wait()
	totals := ledger.Totals(func(e Entry) string { return e.Tenant })
	if want := (Total{Calls: 300, Exact: 200, Estimated: 300, Unpriced: 100}); totals["a"] != want {
		t.Errorf("a：%+v，預期 %+v", totals["a"], want)
	}
	if want := (Total{Calls: 100}); totals["b"] != want {
		t.Errorf("b：%+v，預期 %+v", totals["b"], want)
	}
}
