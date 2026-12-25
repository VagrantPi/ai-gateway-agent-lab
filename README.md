# ai-gateway-agent-lab

[![CI](https://github.com/VagrantPi/ai-gateway-agent-lab/actions/workflows/ci.yml/badge.svg)](https://github.com/VagrantPi/ai-gateway-agent-lab/actions/workflows/ci.yml)

12 週 AI 後端實戰專案，用 Go 撰寫。理論部分在 [learn-agent](https://github.com/VagrantPi/learn-agent)，這裡把它做成可以測試的真實程式。

**目前進度：Sprint 1，LLM client 封裝層。** 它用同一個介面呼叫 Claude 與 OpenAI-compatible 服務，並處理重試、換供應商、結構化輸出、成本計量與追蹤。

## 快速開始

需要 Go 1.25 以上。不需要 API key；第一次執行會下載 Go 套件，之後完全離線。

```bash
go run ./cmd/demo             # 連到離線的假供應商
go run ./cmd/demo -v          # 同時印出結構化 log
go test -race ./...           # 所有測試都用 mock server
make check                    # 格式、go.mod、go vet、測試
```

demo 的輸出：

```text
1. 正常
   成功：A-1 TWD 1200（anthropic，1 輪，1 次呼叫）
2. 限流一次，重試後成功
   成功：A-1 TWD 1200（anthropic，1 輪，2 次呼叫）
3. 額度用完，不重試，直接換供應商
   成功：A-1 TWD 1200（openai，1 輪，2 次呼叫）
4. 付款期限不合理，回饋後修正
   成功：A-1 TWD 1200（anthropic，2 輪，2 次呼叫）
5. 一直修不好，停止並回報錯誤
   失敗：結構化輸出沒有通過檢查：試了 3 輪，還有 1 項
6. 被截斷，就算內容剛好是合法 JSON 也不採用
   失敗：回答被截斷（anthropic stop=max_tokens）
帳本
   anthropic：10 次呼叫，exact $0.003200000000，estimated $0.000000000000，未定價 0 次
   openai：1 次呼叫，exact $0.000400000000，estimated $0.000000000000，未定價 0 次
```

## 架構

```mermaid
flowchart TD
    App[你的程式] -->|Generate / GenerateJSON| Client
    Client[client<br/>總預算、重試、換供應商、修復]
    Client --> Retry[retry<br/>退避與 jitter]
    Client --> Schema[schema<br/>驗證與錯誤回饋]
    Client --> Meter[meter<br/>token 與成本]
    Client --> Telemetry[telemetry<br/>log 與 OTel span]
    Client --> Provider{{provider.Provider}}
    Provider --> Anthropic[anthropic<br/>Messages API]
    Provider --> OpenAI[openai<br/>Chat Completions]
    Anthropic --> HTTP[httpx]
    OpenAI --> HTTP
    HTTP --> API[(真的 API 或 mockllm)]
```

```text
cmd/demo/              離線示範，加 -live 才呼叫真的 API
examples/              發票 schema 與業務檢查
internal/
  client/              組合以下套件，對外的入口
  provider/            共用型別、能力旗標、錯誤分類
    anthropic/         Claude Messages API
    openai/            OpenAI-compatible Chat Completions
    httpx/             送出 HTTP、限制回應大小、遮蔽 key
  schema/              JSON Schema 驗證，以及依供應商改寫
  retry/  meter/  telemetry/
  mockllm/             懂兩家格式的假供應商，會照文件拒絕錯誤的參數
```

## 核心介面

adapter 只負責「送一次、翻譯格式」。重試與換家都在 `client`，所以新增供應商只要實作這個介面：

```go
type Provider interface {
	Name() string
	Capabilities(model string) Capabilities
	Generate(ctx context.Context, req Request) (*Response, error)
}
```

取得結構化輸出：

```go
s, err := schema.Compile("invoice", examples.InvoiceSchema)
// ...
res, err := client.GenerateJSON(ctx, c, client.JSONCall[examples.Invoice]{
	Call:       client.Call{Tenant: "acme", Feature: "invoice", Messages: messages},
	Schema:     s,
	Check:      examples.CheckInvoice, // 業務規則，例如期限不能早於開立日
	MaxRetries: 2,                     // 最多 3 輪
})
switch {
case errors.Is(err, client.ErrTruncated): // 提高上限或縮短任務
case errors.Is(err, client.ErrRefused): // 交給人處理
case errors.Is(err, client.ErrValidation): // 降級，不要使用內容
}
```

完整的組裝方式見 [cmd/demo/main.go](cmd/demo/main.go)。套件放在 `internal/`，只給這個 repo 使用。

## 行為規則

### 停止原因

| 統一後 | Claude | OpenAI | 處理方式 |
|---|---|---|---|
| `end_turn` | `end_turn` | `stop` | 正常結果 |
| `tool_use` | `tool_use` | `tool_calls` | 回傳工具呼叫；結構化輸出時算錯誤 |
| `max_tokens` | `max_tokens`、`model_context_window_exceeded` | `length` | `ErrTruncated` |
| `refusal` | `refusal` | `content_filter`、`message.refusal` | `ErrRefused` |
| `other` | `pause_turn`、`schema_enforcement_failed` 與未知值 | 未知值 | `ErrUnexpectedStop` |

截斷的回答不解析、不拼接，也不會用相同的上限重試。拒答不會換一家再問，避免繞過安全機制。

### 錯誤

| 種類 | 同一家重試 | 換下一家 |
|---|---|---|
| 限流、過載、5xx、逾時、斷線、看不懂的回應 | 會 | 重試用完後會 |
| 額度或花費上限用完、key 錯誤、模型不存在、模型不支援工具 | 不會 | 會 |
| 請求本身有問題（400、413） | 不會 | 不會 |
| 呼叫端取消 | 不會 | 不會 |

- 額度用完也會回 429，所以要看錯誤碼，不能只看狀態碼
- 會遵守 `Retry-After` 與 `x-should-retry`。等待時間超過剩餘預算時不等，直接換下一家
- 總時間與總呼叫次數由重試、換家、修復三層共用，不會相乘

### 結構化輸出

依序檢查：停止原因 → 完整的 JSON → JSON Schema → 業務規則。同一階段的錯誤會一次收集完，回饋給模型修正。輪數用完就回傳錯誤與 `nil`，不會交出沒通過的內容。

兩家支援的 schema 語法不同，所以送出前會改寫，例如 Claude 不接受 `minimum`，就移到欄位說明。**本機永遠用你原本的 schema 驗證。**

### 計量

- `exact`：token 數由供應商回報。`estimated`：逾時或沒有回報，用文字長度粗估。`none`：請求明確失敗，沒有用量
- 不管哪一種，**金額都是用價格表算的估計值**，不是帳單
- 每次 HTTP 呼叫記一筆，被驗證退回的也算。金額用整數儲存，單位是 10⁻¹² 美元
- 沒有價格的模型會標成未定價，不會當成免費

### 可觀測性

每個請求有一個外層 span，每次 HTTP 呼叫各有一個 `chat {model}` span，屬性依照 OpenTelemetry GenAI 規範。用 `client.WithTracerProvider` 接上你的 exporter；沒設定時使用全域的 provider，預設不輸出。

log 與 span 只有中繼資料，不含 prompt、回答與 API key。`StopError.Partial` 與 `ValidationError.Violations` 可能含有模型輸出，寫進 log 前請自行判斷。

## 參數相容性

依 2026-12-26 的官方文件整理。

| | Claude（API 版本 `2026-10-21`） | OpenAI `gpt-6.2-sol`、`gpt-6-luna` | 沒登錄的 OpenAI-compatible 模型 |
|---|---|---|---|
| `temperature`、`top_p`、`top_k` | 所有模型都回 400，不送 | 不送 | 不送 |
| 輸出上限欄位 | `max_tokens` | `max_completion_tokens` | `max_completion_tokens` |
| 原生 JSON Schema | 有 | 有 | 改用文字說明 |
| 工具 | 有 | 這個 adapter 不提供，會回錯誤 | 會回錯誤 |

- 取樣參數是偏好，不支援就略過，並寫進 `Result.Warnings`
- 工具會改變任務的意思，所以不支援時回錯誤，不會默默拿掉
- 能力表過期時，供應商若回 400 並指名某個取樣參數，client 會拿掉它再送一次
- 其他服務若支援更多功能，用 `openai.Config.Models` 登錄。例如舊服務只認得 `max_tokens`：

```go
openai.Config{
	Name:    "my-llm",
	BaseURL: "https://llm.example.com/v1",
	APIKey:  key,
	Models: map[string]provider.Capabilities{
		"my-model": {Temperature: true, TopP: true, Tools: true, MaxTokensField: "max_tokens"},
	},
}
```

## 呼叫真的 API

只有 `-live` 會讀環境變數，而且會產生費用。

| 變數 | 說明 |
|---|---|
| `ANTHROPIC_API_KEY`、`ANTHROPIC_MODEL` | 使用 Claude 時兩個都要填 |
| `OPENAI_API_KEY`、`OPENAI_MODEL` | 使用 OpenAI 時兩個都要填 |
| `OPENAI_BASE_URL` | 選填，要包含 `/v1`。必須是 https，本機位址除外 |

```bash
cp .env.example .env          # 填入 key，.env 不會進 git
set -a; source .env; set +a
go run ./cmd/demo -live
```

兩家都填時先用 Claude，失敗才換 OpenAI。

## 已知限制

- **還沒有用真的 API key 測過。** 請求格式依官方文件撰寫，mock 也照文件拒絕錯誤參數，但這不能證明真的 API 會接受
- 重試可能重複計費：逾時的請求，供應商可能已經做完
- token 估算很粗略，刻意高估中文，不能拿來對帳。輸入上限也用這個估算值
- Claude 有一種花費上限會回 400，目前無法和一般的 400 區分，所以不會換供應商
- 價格表只有四個模型，不含批次、優先處理與區域加價，而且會過期
- 帳本只存在記憶體，程式結束就消失。要保存請自己實作 `meter.Recorder`
- 還沒有：streaming、工具結果的多輪往返、prompt caching 設定、circuit breaker、OpenAI Responses API
- OpenTelemetry GenAI 規範還在開發中，屬性名稱可能會改。名稱集中在 `internal/telemetry`

## 後續規劃

1. Queue workflow
2. MCP 與帶權限過濾的 pgvector 檢索
3. 100 筆 trace 與 eval
4. OpenTelemetry 匯出到 Arize Phoenix
5. Promptfoo CI 門檻
