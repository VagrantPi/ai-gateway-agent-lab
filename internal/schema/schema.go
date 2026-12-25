// Package schema 負責結構化輸出的兩件事：
// 用完整的 JSON Schema 驗證模型的回答，以及把 schema 改寫成各家 API 收得下的樣子。
//
// 供應商收到的 schema 可能比較寬鬆，所以本機驗證永遠使用原本那一份。
package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// Violation 是一項不符合。Path 用 JSON Pointer 表示，根是「/」。
// Message 可能包含模型輸出的值，寫進 log 前要先想過。
type Violation struct {
	Path    string
	Message string
}

func (v Violation) String() string { return v.Path + "：" + v.Message }

type Schema struct {
	name     string
	raw      json.RawMessage
	compiled *jsonschema.Schema
}

var validName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Compile 在啟動時檢查 schema，寫錯會立刻知道，不用等到模型回答之後。
func Compile(name string, raw []byte) (*Schema, error) {
	if !validName.MatchString(name) {
		return nil, fmt.Errorf("schema: 名稱 %q 只能用英數、底線與連字號，最多 64 字", name)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("schema: %s 不是合法的 JSON：%w", name, err)
	}
	if _, ok := doc.(map[string]any); !ok {
		return nil, fmt.Errorf("schema: %s 的最外層要是 object", name)
	}
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat() // 沒有這行，format: date 只是註解，不會檢查
	compiler.UseLoader(noLoader{})
	url := "mem:///" + name + ".json"
	if err := compiler.AddResource(url, doc); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	compiled, err := compiler.Compile(url)
	if err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	return &Schema{name: name, raw: slices.Clone(raw), compiled: compiled}, nil
}

// noLoader 禁止 $ref 讀取檔案或網路。
type noLoader struct{}

func (noLoader) Load(url string) (any, error) {
	return nil, errors.New("不允許外部參照：" + url)
}

func (s *Schema) Name() string         { return s.name }
func (s *Schema) Raw() json.RawMessage { return slices.Clone(s.raw) }

var printer = message.NewPrinter(language.English)

// Validate 回傳全部的不符合之處。text 必須剛好是一份 JSON，前後多了說明文字也算錯。
func (s *Schema) Validate(text string) []Violation {
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
	if err != nil {
		return []Violation{{Path: "/", Message: "不是完整的 JSON，只能輸出 JSON 本身，不要加上說明或 Markdown"}}
	}
	err = s.compiled.Validate(value)
	if err == nil {
		return nil
	}
	var invalid *jsonschema.ValidationError
	if !errors.As(err, &invalid) {
		return []Violation{{Path: "/", Message: err.Error()}}
	}
	var violations []Violation
	collect(invalid, &violations)
	slices.SortStableFunc(violations, func(a, b Violation) int { return strings.Compare(a.Path, b.Path) })
	return slices.Compact(violations)
}

// collect 只取最底層的錯誤，上層只是「裡面有錯」的摘要。
func collect(e *jsonschema.ValidationError, into *[]Violation) {
	if len(e.Causes) == 0 {
		*into = append(*into, Violation{Path: pointer(e.InstanceLocation), Message: e.ErrorKind.LocalizedString(printer)})
		return
	}
	for _, cause := range e.Causes {
		collect(cause, into)
	}
}

func pointer(path []string) string {
	escape := strings.NewReplacer("~", "~0", "/", "~1")
	var b strings.Builder
	for _, part := range path {
		b.WriteString("/" + escape.Replace(part))
	}
	if b.Len() == 0 {
		return "/"
	}
	return b.String()
}

// Decode 把通過驗證的 JSON 放進 T。
// Schema 和 Go 型別可能不一致（例如 schema 允許 1.0，欄位卻是 int），這也算不符合。
func Decode[T any](text string) (T, []Violation) {
	var value T
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		var zero T
		path := "/"
		var mismatch *json.UnmarshalTypeError
		if errors.As(err, &mismatch) && mismatch.Field != "" {
			path += strings.ReplaceAll(mismatch.Field, ".", "/")
		}
		return zero, []Violation{{Path: path, Message: "型別和程式預期的不同"}}
	}
	return value, nil
}

const (
	maxReported      = 20
	maxMessageLength = 300
)

// Feedback 把不符合之處整理成給模型的修改說明。限制數量與長度，避免 prompt 越滾越大。
func Feedback(violations []Violation) string {
	var b strings.Builder
	b.WriteString("上一個回答沒有通過檢查。請修正下列全部問題，重新輸出完整的 JSON，不要加上其他文字：\n")
	for i, v := range violations {
		if i == maxReported {
			fmt.Fprintf(&b, "- 還有 %d 項沒有列出\n", len(violations)-maxReported)
			break
		}
		line := []rune(v.String())
		if len(line) > maxMessageLength {
			line = append(line[:maxMessageLength], '…')
		}
		b.WriteString("- " + string(line) + "\n")
	}
	return b.String()
}

// Instruction 是沒有原生支援時，改用文字要求模型遵守 schema。
func Instruction(raw json.RawMessage) string {
	return "只輸出一份符合下列 JSON Schema 的 JSON，不要加上說明或 Markdown：\n" + string(raw)
}
