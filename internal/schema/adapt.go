package schema

import (
	"encoding/json"
	"slices"
	"strings"
)

// Dialect 描述某一家 API 收哪些 JSON Schema 關鍵字。
type Dialect struct {
	Keywords []string // 可以原樣送出的關鍵字
	Formats  []string // 可以送出的 format
	// AnyMinItems 是 false 時，minItems 只能是 0 或 1。
	AnyMinItems bool
	// RequireAll 要求每個 property 都列在 required。
	RequireAll bool
}

var commonFormats = []string{"date-time", "time", "date", "duration", "email", "hostname", "ipv4", "ipv6", "uuid"}

// 依 2026-12-26 的官方文件整理。
var (
	// Anthropic 不收數值與多數陣列限制，送了會回 400。
	// pattern 只支援一部分語法，所以也不送，交給本機驗證。
	Anthropic = Dialect{
		Keywords: []string{"title", "minItems", "default"},
		Formats:  append(slices.Clone(commonFormats), "uri"),
	}
	// OpenAI 的 strict 模式支援數值限制，但所有欄位都必須是 required。
	OpenAI = Dialect{
		Keywords: []string{
			"minLength", "maxLength", "pattern", "minimum", "maximum",
			"exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minItems", "maxItems",
		},
		Formats:     commonFormats,
		AnyMinItems: true,
		RequireAll:  true,
	}
)

// constraints 是刪掉後會放寬限制的關鍵字。刪除時要寫進 description，讓模型仍然知道。
var constraints = []string{
	"minLength", "maxLength", "pattern", "format", "minimum", "maximum", "exclusiveMinimum",
	"exclusiveMaximum", "multipleOf", "minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties",
}

// ignorable 是可以安靜刪掉的註解。
var ignorable = []string{"$schema", "$id", "$comment", "title", "default", "examples", "deprecated", "readOnly", "writeOnly"}

// Adapt 把 schema 改寫成 dialect 收得下的樣子。
// ok 是 false 代表結構本身不支援（例如 oneOf、$ref），呼叫端要改用文字說明。
func Adapt(raw json.RawMessage, d Dialect) (adapted json.RawMessage, ok bool) {
	root, err := parseOrdered(raw)
	if err != nil {
		return nil, false
	}
	node, ok := d.node(root)
	if !ok || !isObjectType(node) {
		return nil, false
	}
	out, err := json.Marshal(node)
	return out, err == nil
}

// node 只處理「schema 的位置」。properties 底下的 key 是欄位名稱，不是關鍵字，
// 所以剛好叫 minimum 的欄位不會被刪掉。
func (d Dialect) node(value any) (object, bool) {
	in, ok := value.(object)
	if !ok {
		return nil, false // true、false 這種寫法兩家都不支援
	}
	var out object
	var notes []string
	description := ""
	for _, m := range in {
		switch m.key {
		case "description":
			description, _ = m.value.(string)
		case "type", "enum", "required":
			out = append(out, m)
		case "const":
			out = append(out, member{"enum", []any{m.value}}) // 意思相同，兩家都收
		case "additionalProperties":
			if m.value != false {
				return nil, false
			}
			out = append(out, m)
		case "properties":
			properties, ok := m.value.(object)
			if !ok {
				return nil, false
			}
			adapted := object{}
			for _, p := range properties {
				child, ok := d.node(p.value)
				if !ok {
					return nil, false
				}
				adapted = append(adapted, member{p.key, child})
			}
			out = append(out, member{"properties", adapted})
		case "items":
			child, ok := d.node(m.value)
			if !ok {
				return nil, false
			}
			out = append(out, member{"items", child})
		case "anyOf":
			branches, ok := m.value.([]any)
			if !ok {
				return nil, false
			}
			adapted := []any{}
			for _, branch := range branches {
				child, ok := d.node(branch)
				if !ok {
					return nil, false
				}
				adapted = append(adapted, child)
			}
			out = append(out, member{"anyOf", adapted})
		default:
			switch {
			case d.keeps(m):
				out = append(out, m)
			case slices.Contains(constraints, m.key):
				text, err := json.Marshal(m.value)
				if err != nil {
					return nil, false
				}
				notes = append(notes, m.key+"="+string(text))
			case slices.Contains(ignorable, m.key), strings.HasPrefix(m.key, "x-"):
			default:
				return nil, false // $ref、oneOf、not、if……刪掉會改變意思
			}
		}
	}
	if _, mixed := out.get("anyOf"); mixed {
		if _, typed := out.get("type"); typed {
			return nil, false
		}
	}
	if isObjectType(out) && !d.closedObject(out) {
		return nil, false
	}
	if len(notes) > 0 {
		description = strings.TrimSpace(description + "（限制：" + strings.Join(notes, "、") + "）")
	}
	if description != "" {
		out = append(out, member{"description", description})
	}
	return out, true
}

func (d Dialect) keeps(m member) bool {
	switch m.key {
	case "format":
		format, _ := m.value.(string)
		return slices.Contains(d.Formats, format)
	case "minItems":
		n, _ := m.value.(json.Number)
		return d.AnyMinItems || n == "0" || n == "1"
	}
	return slices.Contains(d.Keywords, m.key)
}

func isObjectType(o object) bool {
	if _, ok := o.get("properties"); ok {
		return true
	}
	switch t, _ := o.get("type"); t := t.(type) {
	case string:
		return t == "object"
	case []any:
		return slices.Contains(t, any("object"))
	}
	return false
}

// closedObject 檢查兩家共同的要求：object 必須寫明 additionalProperties: false。
func (d Dialect) closedObject(o object) bool {
	if _, ok := o.get("additionalProperties"); !ok {
		return false
	}
	if !d.RequireAll {
		return true
	}
	properties, _ := o.get("properties")
	required, _ := o.get("required")
	names, _ := required.([]any)
	fields, _ := properties.(object)
	for _, p := range fields {
		if !slices.Contains(names, any(p.key)) {
			return false
		}
	}
	return true
}
