// Package meter 記錄 token 用量，並依價格表估算成本。
//
// 金額用整數 pico-USD（10⁻¹² 美元）。價格的單位是「每百萬 token 幾 micro-USD」，
// 所以 token 數 × 價格剛好就是 pico-USD，全程沒有四捨五入。
package meter

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/VagrantPi/ai-gateway-agent-lab/internal/provider"
)

type PicoUSD int64

func (p PicoUSD) String() string { return fmt.Sprintf("$%d.%012d", p/1e12, p%1e12) }

// Source 說明用量從哪裡來。
type Source string

const (
	SourceExact     Source = "exact"     // 供應商回報
	SourceEstimated Source = "estimated" // 沒有回報，用字數估算；逾時只估輸入，是下限
	SourceNone      Source = "none"      // 供應商明確回了錯誤，或請求沒有送出
)

// Rates 是每百萬 token 的價格，單位 micro-USD。例如 $2.50 寫成 2_500_000。
type Rates struct {
	Input, CacheRead, CacheWrite, Output int64
}

// Price 的 Long 用在全部輸入「超過」LongAbove 的請求，整筆都改用 Long 計價。
type Price struct {
	Rates
	LongAbove int64
	Long      *Rates
}

// Prices 的 key 是「供應商/模型」。
type Prices map[string]Price

func Key(providerName, model string) string { return providerName + "/" + model }

// Cost 回傳估算成本。沒有這個模型的價格時 ok 是 false，呼叫端不可以當成免費。
func (p Prices) Cost(providerName, model string, u provider.Usage) (cost PicoUSD, ok bool) {
	price, ok := p[Key(providerName, model)]
	if !ok {
		return 0, false
	}
	rates := price.Rates
	if price.Long != nil && u.TotalInput() > price.LongAbove {
		rates = *price.Long
	}
	return PicoUSD(u.Input*rates.Input + u.CacheRead*rates.CacheRead + u.CacheWrite*rates.CacheWrite + u.Output*rates.Output), true
}

// PricesAsOf 是 DefaultPrices 的查詢日期。價格會變，正式使用前請重新核對。
const PricesAsOf = "2026-12-26"

// DefaultPrices 只放示範用的幾個模型，都是標準方案的公開價格。
// CacheWrite 用最短保留時間的價格（Claude 5 分鐘、OpenAI 30 分鐘）。
func DefaultPrices() Prices {
	return Prices{
		"anthropic/claude-sonnet-5-6": {Rates: Rates{Input: 2_000_000, CacheRead: 100_000, CacheWrite: 2_500_000, Output: 10_000_000}},
		"anthropic/claude-haiku-5-5": {
			Rates:     Rates{Input: 100_000, CacheRead: 10_000, CacheWrite: 125_000, Output: 500_000},
			LongAbove: 100_000,
			Long:      &Rates{Input: 500_000, CacheRead: 50_000, CacheWrite: 625_000, Output: 2_500_000},
		},
		"openai/gpt-6.2-sol": {
			Rates:     Rates{Input: 2_000_000, CacheRead: 100_000, CacheWrite: 2_500_000, Output: 10_000_000},
			LongAbove: 272_000,
			Long:      &Rates{Input: 4_000_000, CacheRead: 200_000, CacheWrite: 5_000_000, Output: 15_000_000},
		},
		"openai/gpt-6-luna": {
			Rates:     Rates{Input: 100_000, CacheRead: 10_000, CacheWrite: 125_000, Output: 500_000},
			LongAbove: 272_000,
			Long:      &Rates{Input: 200_000, CacheRead: 20_000, CacheWrite: 250_000, Output: 750_000},
		},
	}
}

// EstimateTokens 粗估 token 數：英數每 4 個 byte 算 1，其他文字每個字算 2。
// 刻意高估中文，用來做輸入上限與缺少用量時的補記，不能拿來對帳。
func EstimateTokens(texts ...string) int64 {
	var ascii, other int64
	for _, text := range texts {
		for _, r := range text {
			if r < 0x80 {
				ascii++
			} else {
				other++
			}
		}
	}
	return (ascii+3)/4 + other*2
}

// Entry 是一次 HTTP 嘗試。被驗證退回的回答也有一筆，因為一樣要付錢。
type Entry struct {
	Time      time.Time
	RequestID string
	Tenant    string
	Feature   string
	Provider  string
	Model     string
	Round     int // 第幾輪結構化輸出，從 1 開始
	Call      int // 這個請求的第幾次 HTTP 呼叫，從 1 開始
	Outcome   string
	Source    Source
	Usage     provider.Usage
	Cost      PicoUSD
	Priced    bool
	Latency   time.Duration
}

// Recorder 必須可以同時被多個 goroutine 呼叫。
type Recorder interface{ Record(Entry) }

// Ledger 是放在記憶體的帳本，程序結束就消失。
type Ledger struct {
	mu      sync.Mutex
	entries []Entry
}

func (l *Ledger) Record(e Entry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, e)
}

func (l *Ledger) Entries() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.entries)
}

// Total 把確定與估算的金額分開，避免估算值混進可以對帳的數字。
type Total struct {
	Calls     int
	Exact     PicoUSD
	Estimated PicoUSD
	Unpriced  int // 有用量但沒有價格的筆數
}

// Totals 依 key 加總，例如依租戶或依功能。
func (l *Ledger) Totals(key func(Entry) string) map[string]Total {
	totals := map[string]Total{}
	for _, e := range l.Entries() {
		t := totals[key(e)]
		t.Calls++
		switch {
		case e.Source == SourceNone:
		case !e.Priced:
			t.Unpriced++
		case e.Source == SourceExact:
			t.Exact += e.Cost
		default:
			t.Estimated += e.Cost
		}
		totals[key(e)] = t
	}
	return totals
}
