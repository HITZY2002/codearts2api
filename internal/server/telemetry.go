package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

// telemetryWriter 记录首次写出时间（= 首字延迟）与最终状态码。
type telemetryWriter struct {
	http.ResponseWriter
	mu         sync.Mutex
	streamMode bool
	first      time.Time
	code       int
}

// EnableStreamTTFT 开启流式首字模式：仅在真正输出 content/reasoning/tool_calls 时记录首字时间。
func (t *telemetryWriter) EnableStreamTTFT() {
	t.mu.Lock()
	t.streamMode = true
	t.mu.Unlock()
}

// MarkFirstAt 记录首次有效输出时间（仅保留最早的非零时刻）。
func (t *telemetryWriter) MarkFirstAt(ts time.Time) {
	if ts.IsZero() {
		return
	}
	t.mu.Lock()
	if t.first.IsZero() || ts.Before(t.first) {
		t.first = ts
	}
	t.mu.Unlock()
}

func (t *telemetryWriter) markFirst() {
	t.MarkFirstAt(time.Now())
}

func (t *telemetryWriter) WriteHeader(code int) {
	t.mu.Lock()
	if t.code == 0 {
		t.code = code
	}
	t.mu.Unlock()
	t.ResponseWriter.WriteHeader(code)
}

func (t *telemetryWriter) Write(b []byte) (int, error) {
	t.mu.Lock()
	streamMode := t.streamMode
	t.mu.Unlock()
	if !streamMode || hasStreamOutput(b) {
		t.markFirst()
	}
	return t.ResponseWriter.Write(b)
}

func hasStreamOutput(b []byte) bool {
	s := strings.TrimSpace(string(b))
	if !strings.HasPrefix(s, "data:") {
		return false
	}
	data := strings.TrimSpace(strings.TrimPrefix(s, "data:"))
	if data == "" || data == "[DONE]" {
		return false
	}
	return hasNonEmptyJSONField([]byte(data), "content") ||
		hasNonEmptyJSONField([]byte(data), "reasoning_content") ||
		bytes.Contains([]byte(data), []byte(`"tool_calls":[`))
}

func hasNonEmptyJSONField(raw []byte, key string) bool {
	needle := []byte(`"` + key + `"`)
	if !bytes.Contains(raw, needle) {
		return false
	}
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil {
		return false
	}
	choices, _ := payload["choices"].([]any)
	for _, ch := range choices {
		m, _ := ch.(map[string]any)
		delta, _ := m["delta"].(map[string]any)
		if v, ok := delta[key].(string); ok && v != "" {
			return true
		}
	}
	return false
}

// Flush 让 SSE 立刻下发，同时把首个字节当作首字时间。
func (t *telemetryWriter) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Status 未显式写过 header 时按 200 计。
func (t *telemetryWriter) Status() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.code == 0 {
		return http.StatusOK
	}
	return t.code
}

// FirstDuration 首字耗时；从未写出时返回总耗时，始终非负。
func (t *telemetryWriter) FirstDuration(start time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.first.IsZero() {
		if d := time.Since(start); d > 0 {
			return d
		}
		return 0
	}
	if d := t.first.Sub(start); d > 0 {
		return d
	}
	return 0
}

func num(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch x := v.(type) {
	case float64:
		return int(x)
	case float32:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
	}
	return 0
}

// usageNumbers 取 prompt / completion / 缓存命中 tokens；known 仅在 upstream
// 真的返回了对应字段时为 true，缺失 usage 不能伪装成实测 0。
func usageNumbers(usage map[string]any) (prompt, completion, cached int, known bool) {
	if usage == nil {
		return
	}
	if v, ok := usage["prompt_tokens"]; ok && v != nil {
		known = true
	}
	if v, ok := usage["completion_tokens"]; ok && v != nil {
		known = true
	}
	if v, ok := usage["cached_tokens"]; ok && v != nil {
		known = true
	}
	prompt = num(usage, "prompt_tokens")
	completion = num(usage, "completion_tokens")
	cached = num(usage, "cached_tokens")
	if d, ok := usage["prompt_tokens_details"].(map[string]any); ok {
		if v, ok := d["cached_tokens"]; ok && v != nil {
			known = true
		}
		cached = num(d, "cached_tokens")
	}
	return
}

// recordCall 落一条调用历史，并把上游 usage 的真实 token 数累加到账号。
// 不做任何本地估算：没有 usage 就只记状态，不记 token。
func (h *Handler) recordCall(model, account string, stream bool, tw *telemetryWriter, start time.Time, usage map[string]any, success bool, errMsg string) {
	prompt, completion, cached, usageKnown := usageNumbers(usage)
	rec := CallRecord{
		Time:             start,
		Model:            model,
		Account:          account,
		Stream:           stream,
		TTFTMs:           int(tw.FirstDuration(start) / time.Millisecond),
		TotalMs:          int(time.Since(start) / time.Millisecond),
		PromptTokens:     prompt,
		CompletionTokens: completion,
		CachedTokens:     cached,
		UsageKnown:       usageKnown,
		Success:          success,
		Status:           tw.Status(),
		Error:            errMsg,
	}
	if success && account != "" && h.cfg.Pool != nil {
		h.cfg.Pool.AddUsage(account, prompt, completion, cached, usageKnown)
	}
	if h.hist != nil {
		h.hist.Add(rec)
	}
}
