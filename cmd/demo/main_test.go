package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
)

// README 貼的輸出要和程式真的印出來的一樣。
func TestReadmeShowsRealOutput(t *testing.T) {
	var out bytes.Buffer
	if err := runMock(context.Background(), &out, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), out.String()) {
		t.Errorf("README 的範例輸出過期了，請換成：\n%s", out.String())
	}
}
