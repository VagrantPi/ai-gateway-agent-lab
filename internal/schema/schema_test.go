package schema_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/VagrantPi/ai-gateway-agent-lab/examples"
	"github.com/VagrantPi/ai-gateway-agent-lab/internal/schema"
)

const good = `{"reason":"第一行","invoice_no":"A-1","issued_on":"2026-12-01","due_on":"2026-12-31","currency":"TWD","total":1200}`

func invoice(t *testing.T) *schema.Schema {
	t.Helper()
	s, err := schema.Compile("invoice", examples.InvoiceSchema)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestValidate(t *testing.T) {
	s := invoice(t)
	if got := s.Validate(good); len(got) != 0 {
		t.Fatalf("合格的發票：%v", got)
	}
	tests := []struct{ name, text, path string }{
		{"不是 JSON", "好的，以下是結果", "/"},
		{"包了 Markdown", "```json\n" + good + "\n```", "/"},
		{"後面多了說明", good + " 以上", "/"},
		{"兩份 JSON", good + good, "/"},
		{"被切一半", good[:40], "/"},
		{"少了必填", strings.Replace(good, `"reason":"第一行",`, "", 1), "/"},
		{"多了欄位", strings.Replace(good, "{", `{"note":"x",`, 1), "/"},
		{"型別錯誤", strings.Replace(good, "1200", `"1200"`, 1), "/total"},
		{"有小數", strings.Replace(good, "1200", "12.5", 1), "/total"},
		{"低於下限", strings.Replace(good, "1200", "0", 1), "/total"},
		{"超過上限", strings.Replace(good, "1200", "10000001", 1), "/total"},
		{"不在 enum", strings.Replace(good, "TWD", "EUR", 1), "/currency"},
		{"不存在的日期", strings.Replace(good, "2026-12-31", "2026-02-30", 1), "/due_on"},
	}
	for _, tt := range tests {
		got := s.Validate(tt.text)
		if len(got) != 1 || got[0].Path != tt.path || got[0].Message == "" {
			t.Errorf("%s：%v，預期 1 項，位置 %s", tt.name, got, tt.path)
		}
	}
	all := s.Validate(`{"reason":1,"invoice_no":"","issued_on":"x","currency":"EUR","total":0}`)
	if len(all) != 6 {
		t.Errorf("要一次列出全部 6 項，收到 %d：%v", len(all), all)
	}
}

func TestCompileRejects(t *testing.T) {
	for name, raw := range map[string]string{
		"not-json": `{`, "not-object": `true`, "bad-keyword": `{"type":"nope"}`,
		"remote": `{"$ref":"https://example.com/a.json"}`, "file": `{"$ref":"file:///etc/passwd"}`, "空 格": `{}`,
	} {
		if _, err := schema.Compile(name, []byte(raw)); err == nil {
			t.Errorf("%s 應該失敗", name)
		}
	}
}

func TestDecodeMismatchIsViolation(t *testing.T) {
	_, got := schema.Decode[examples.Invoice](strings.Replace(good, "1200", "1200.0", 1))
	if len(got) != 1 || got[0].Path != "/total" {
		t.Errorf("1200.0 符合 integer，但放不進 int64，要算不符合：%v", got)
	}
}

func TestFeedbackIsBounded(t *testing.T) {
	many := make([]schema.Violation, 50)
	for i := range many {
		many[i] = schema.Violation{Path: "/a", Message: strings.Repeat("字", 1000)}
	}
	got := schema.Feedback(many)
	if strings.Count(got, "\n- ")+0 != 21 || !strings.Contains(got, "還有 30 項") || len([]rune(got)) > 7000 {
		t.Errorf("說明太長或沒有截短：%d 字", len([]rune(got)))
	}
}

func TestAdapt(t *testing.T) {
	const closed = `"additionalProperties":false`
	tests := []struct {
		name, in  string
		dialect   schema.Dialect
		want      string
		supported bool
	}{
		{"Claude 刪掉範圍並寫進說明", `{"type":"object",` + closed + `,"required":["n"],"properties":{"n":{"type":"integer","minimum":1,"maximum":5,"description":"數量"}}}`, schema.Anthropic,
			`{"type":"object",` + closed + `,"required":["n"],"properties":{"n":{"type":"integer","description":"數量（限制：minimum=1、maximum=5）"}}}`, true},
		{"OpenAI 保留範圍", `{"type":"object",` + closed + `,"required":["n"],"properties":{"n":{"type":"integer","minimum":1}}}`, schema.OpenAI,
			`{"type":"object",` + closed + `,"required":["n"],"properties":{"n":{"type":"integer","minimum":1}}}`, true},
		{"叫 minimum 的欄位不是關鍵字，順序也不變", `{"type":"object",` + closed + `,"properties":{"pattern":{"type":"string"},"minimum":{"type":"integer"}},"required":["pattern","minimum"]}`, schema.Anthropic,
			`{"type":"object",` + closed + `,"properties":{"pattern":{"type":"string"},"minimum":{"type":"integer"}},"required":["pattern","minimum"]}`, true},
		{"巢狀與陣列都要處理", `{"type":"object",` + closed + `,"properties":{"a":{"type":"array","minItems":2,"items":{"anyOf":[{"type":"number","multipleOf":2},{"type":"null"}]}}}}`, schema.Anthropic,
			`{"type":"object",` + closed + `,"properties":{"a":{"type":"array","items":{"anyOf":[{"type":"number","description":"（限制：multipleOf=2）"},{"type":"null"}]},"description":"（限制：minItems=2）"}}}`, true},
		{"const 換成 enum", `{"type":"object",` + closed + `,"required":["a"],"properties":{"a":{"const":"x","x-order":1}}}`, schema.OpenAI,
			`{"type":"object",` + closed + `,"required":["a"],"properties":{"a":{"enum":["x"]}}}`, true},
		{"OpenAI 不收選填欄位", `{"type":"object",` + closed + `,"required":[],"properties":{"a":{"type":"string"}}}`, schema.OpenAI, "", false},
		{"沒有關閉額外欄位", `{"type":"object","properties":{}}`, schema.Anthropic, "", false},
		{"允許額外欄位", `{"type":"object","additionalProperties":true,"properties":{}}`, schema.Anthropic, "", false},
		{"巢狀物件也要關閉", `{"type":"object",` + closed + `,"properties":{"a":{"type":["object","null"]}}}`, schema.Anthropic, "", false},
		{"oneOf 刪掉會改變意思", `{"type":"object",` + closed + `,"properties":{"a":{"oneOf":[{"type":"string"}]}}}`, schema.Anthropic, "", false},
		{"$ref", `{"type":"object",` + closed + `,"properties":{"a":{"$ref":"#"}}}`, schema.Anthropic, "", false},
		{"anyOf 不可以和 type 並列", `{"type":"object",` + closed + `,"properties":{"a":{"type":"string","anyOf":[{"type":"string"}]}}}`, schema.Anthropic, "", false},
		{"最外層不是 object", `{"type":"array","items":{"type":"string"}}`, schema.Anthropic, "", false},
	}
	for _, tt := range tests {
		got, ok := schema.Adapt(json.RawMessage(tt.in), tt.dialect)
		if ok != tt.supported || string(got) != tt.want {
			t.Errorf("%s：ok=%v\n收到 %s\n預期 %s", tt.name, ok, got, tt.want)
		}
	}
}
