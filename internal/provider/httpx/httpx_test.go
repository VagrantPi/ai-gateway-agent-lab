package httpx

import (
	"net/http"
	"testing"
	"time"
)

func TestParseBaseURL(t *testing.T) {
	for _, ok := range []string{"https://api.example.com/v1/", "http://localhost:8000", "http://127.0.0.1:1", "http://[::1]:1"} {
		if _, err := ParseBaseURL(ok); err != nil {
			t.Errorf("%s：%v", ok, err)
		}
	}
	for _, bad := range []string{"", "api.example.com", "http://api.example.com", "http://localhost.evil.com", "ftp://localhost", "https://u:p@a.com", "https://a.com?x=1"} {
		if _, err := ParseBaseURL(bad); err == nil {
			t.Errorf("%s 應該被拒絕", bad)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name, ms, after string
		want            time.Duration
	}{
		{"沒有標頭", "", "", 0},
		{"秒", "", "3", 3 * time.Second},
		{"毫秒優先", "250", "3", 250 * time.Millisecond},
		{"毫秒讀不懂就看秒", "soon", "3", 3 * time.Second},
		{"日期", "", now.Add(10 * time.Second).Format(http.TimeFormat), 10 * time.Second},
		{"過去的日期", "", now.Add(-time.Hour).Format(http.TimeFormat), 0},
		{"負數", "", "-5", 0},
		{"很大的數字不可以溢位", "", "9223372036854775807", 24 * time.Hour},
	}
	for _, tt := range tests {
		h := http.Header{}
		h.Set("retry-after-ms", tt.ms)
		h.Set("retry-after", tt.after)
		if got := RetryAfter(h, now); got != tt.want {
			t.Errorf("%s：%v，預期 %v", tt.name, got, tt.want)
		}
	}
}
