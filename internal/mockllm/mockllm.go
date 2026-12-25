// Package mockllm 是離線的假供應商，同時懂 Claude Messages 與 OpenAI Chat Completions。
//
// 它會照官方文件拒絕錯誤的請求，例如 Claude 收到 temperature 就回 400。
// 所以 adapter 送錯參數時測試會失敗，而不是默默通過。它不能證明真的 API 會接受這些請求。
package mockllm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

// Reply 是一次回應的劇本。
type Reply struct {
	Status int // 0 等於 200
	Header map[string]string
	Body   string
	Delay  time.Duration // 回應前先等待，用來觸發逾時
}

// Request 是收到的請求。
type Request struct {
	Path   string
	Header http.Header
	Raw    string
	Body   map[string]any
}

type Server struct {
	URL      string
	server   *httptest.Server
	stop     chan struct{}
	mu       sync.Mutex
	replies  []Reply
	requests []Request
}

// New 依序回傳 replies。用完之後會回 500，讓多出來的呼叫很明顯。
func New(replies ...Reply) *Server {
	s := &Server{replies: replies, stop: make(chan struct{})}
	s.server = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.server.URL
	return s
}

func (s *Server) Close() {
	close(s.stop)
	s.server.Close()
}

func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var body map[string]any
	err := decoder.Decode(&body)

	s.mu.Lock()
	s.requests = append(s.requests, Request{Path: r.URL.Path, Header: r.Header.Clone(), Raw: string(raw), Body: body})
	var param, problem string
	switch {
	case err != nil:
		problem = "body is not JSON"
	case r.URL.Path == "/v1/messages":
		param, problem = checkAnthropic(r.Header, body)
	case strings.HasSuffix(r.URL.Path, "/chat/completions"):
		param, problem = checkOpenAI(r.Header, body)
	default:
		problem = "unknown path"
	}
	reply := Reply{Status: 500, Body: `{"error":{"type":"mock_exhausted","message":"no more replies"}}`}
	if problem != "" {
		message, _ := json.Marshal(problem)
		reply = Reply{Status: 400, Body: fmt.Sprintf(`{"type":"error","error":{"type":"invalid_request_error","param":%q,"message":%s}}`, param, message)}
	} else if len(s.replies) > 0 {
		reply, s.replies = s.replies[0], s.replies[1:]
	}
	s.mu.Unlock()

	if reply.Delay > 0 {
		select {
		case <-time.After(reply.Delay):
		case <-r.Context().Done():
			return
		case <-s.stop:
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	for k, v := range reply.Header {
		w.Header().Set(k, v)
	}
	if reply.Status != 0 {
		w.WriteHeader(reply.Status)
	}
	_, _ = io.WriteString(w, reply.Body)
}

func checkAnthropic(h http.Header, body map[string]any) (param, problem string) {
	if h.Get("x-api-key") == "" || h.Get("anthropic-version") != "2026-10-21" {
		return "", "missing headers"
	}
	for _, name := range []string{"temperature", "top_p", "top_k"} {
		if _, ok := body[name]; ok {
			return "", name + " is not supported" // 真的 API 沒有 param 欄位
		}
	}
	if _, ok := body["max_tokens"]; !ok {
		return "", "max_tokens is required"
	}
	if config, ok := body["output_config"].(map[string]any); ok {
		format, _ := config["format"].(map[string]any)
		return "", checkSchema(format["schema"], []string{"minimum", "maximum", "multipleOf", "maxItems", "oneOf", "not", "$ref"}, false)
	}
	return "", ""
}

func checkOpenAI(h http.Header, body map[string]any) (param, problem string) {
	if !strings.HasPrefix(h.Get("Authorization"), "Bearer ") {
		return "", "missing key"
	}
	if model, _ := body["model"].(string); strings.HasPrefix(model, "gpt-6") {
		for _, name := range []string{"temperature", "top_p", "top_k", "max_tokens"} {
			if _, ok := body[name]; ok {
				return name, "unsupported parameter"
			}
		}
	}
	if format, ok := body["response_format"].(map[string]any); ok {
		config, _ := format["json_schema"].(map[string]any)
		return "response_format", checkSchema(config["schema"], []string{"allOf", "not", "if", "oneOf"}, true)
	}
	return "", ""
}

// checkSchema 只看 schema 的位置，欄位剛好叫 minimum 不算錯。
func checkSchema(value any, forbidden []string, requireAll bool) string {
	node, ok := value.(map[string]any)
	if !ok {
		return "schema must be an object"
	}
	for _, keyword := range forbidden {
		if _, found := node[keyword]; found {
			return keyword + " is not supported"
		}
	}
	if properties, ok := node["properties"].(map[string]any); ok {
		if node["additionalProperties"] != false {
			return "additionalProperties must be false"
		}
		required, _ := node["required"].([]any)
		if requireAll && len(required) != len(properties) {
			return "all properties must be required"
		}
		for _, child := range properties {
			if problem := checkSchema(child, forbidden, requireAll); problem != "" {
				return problem
			}
		}
	}
	if items, ok := node["items"]; ok {
		return checkSchema(items, forbidden, requireAll)
	}
	return ""
}

func quote(s string) string {
	out, _ := json.Marshal(s)
	return string(out)
}

// AnthropicText 是一則 Claude 的文字回答，用量固定是輸入 100、輸出 20。
func AnthropicText(stop, text string) Reply {
	return Reply{Body: fmt.Sprintf(`{"id":"msg_1","model":"claude-mock","stop_reason":%s,"content":[{"type":"text","text":%s}],"usage":{"input_tokens":100,"output_tokens":20}}`, quote(stop), quote(text))}
}

// OpenAIText 是一則 OpenAI 的文字回答，用量固定是輸入 100、輸出 20。
func OpenAIText(finish, text string) Reply {
	return Reply{Body: fmt.Sprintf(`{"id":"chatcmpl_1","model":"gpt-mock","choices":[{"finish_reason":%s,"message":{"content":%s,"refusal":null}}],"usage":{"prompt_tokens":100,"completion_tokens":20}}`, quote(finish), quote(text))}
}

// Failure 是一則錯誤。details 是 Claude 放細部錯誤碼的位置，OpenAI 讀 code。
func Failure(status int, code string, header map[string]string) Reply {
	return Reply{Status: status, Header: header, Body: fmt.Sprintf(`{"type":"error","error":{"type":"mock_error","code":%s,"message":"mock failure","details":{"error_code":%s}}}`, quote(code), quote(code))}
}
