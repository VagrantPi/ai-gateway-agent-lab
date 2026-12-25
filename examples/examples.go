// Package examples 放 demo 與測試共用的發票範例。
package examples

import (
	_ "embed"

	"github.com/VagrantPi/ai-gateway-agent-lab/internal/schema"
)

//go:embed invoice.schema.json
var InvoiceSchema []byte

type Invoice struct {
	Reason    string `json:"reason"`
	InvoiceNo string `json:"invoice_no"`
	IssuedOn  string `json:"issued_on"`
	DueOn     string `json:"due_on"`
	Currency  string `json:"currency"`
	Total     int64  `json:"total"`
}

// CheckInvoice 是 schema 表達不了的規則：欄位之間的關係，以及依幣別不同的上限。
func CheckInvoice(v Invoice) []schema.Violation {
	var out []schema.Violation
	if v.DueOn < v.IssuedOn { // 都通過 format: date，所以可以直接比字串
		out = append(out, schema.Violation{Path: "/due_on", Message: "付款期限不可以早於開立日期"})
	}
	if v.Currency == "USD" && v.Total > 100_000 {
		out = append(out, schema.Violation{Path: "/total", Message: "美元發票不可以超過 100000"})
	}
	return out
}
