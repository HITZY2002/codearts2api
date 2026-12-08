package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"codearts2api/internal/upstream"
)

// issue #9：maxTokens 超过模型目录声明的输出上限（实测 DeepSeek-V4.1-Flash
// 为 64K）时，上游返回 InferHub.001001005「request param is invalid」。
// 网关应在选号前用目录里的 max_tokens 快速失败，给出可读 400，
// 而不是把参数错误透传给客户端、再让账号池背锅。

const testMaxOutModel = "glm-5.3-flash"

const testMaxOutLimit = 65536

func TestChatCompletionsRejectsMaxTokensAboveModelLimit(t *testing.T) {
	var attempts int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer backend.Close()
	h, p := toolChoiceTestHandler(t, backend.URL)
	for _, acct := range p.Accounts() {
		upstream.SetAccountModels(acct.UID, []upstream.ModelInfo{{
			ID:            testMaxOutModel,
			ContextWindow: 1048576,
			MaxTokens:     testMaxOutLimit,
			Benefit:       true,
		}})
	}

	for _, model := range []string{testMaxOutModel, strings.ToUpper(testMaxOutModel)} {
		payload := `{"model":"` + model + `","max_tokens":65537,"messages":[{"role":"user","content":"hi"}]}`
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("model=%s status=%d want 400, body=%s", model, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, "max_tokens") || !strings.Contains(body, "65536") {
			t.Fatalf("error should name the limit: %s", body)
		}
	}
	if got := atomic.LoadInt32(&attempts); got != 0 {
		t.Fatalf("oversized max_tokens reached upstream %d times, want 0", got)
	}
	assertToolChoicePoolHealthy(t, p)
}

func TestChatCompletionsAcceptsMaxTokensAtModelLimit(t *testing.T) {
	var attempts int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer backend.Close()
	h, p := toolChoiceTestHandler(t, backend.URL)
	for _, acct := range p.Accounts() {
		upstream.SetAccountModels(acct.UID, []upstream.ModelInfo{{
			ID:            testMaxOutModel,
			ContextWindow: 1048576,
			MaxTokens:     testMaxOutLimit,
			Benefit:       true,
		}})
	}

	body := `{"model":"` + testMaxOutModel + `","max_tokens":65536,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200, body=%s", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("upstream attempts=%d want 1", got)
	}
}

func TestChatCompletionsDoesNotGuessLimitWithoutCatalog(t *testing.T) {
	var attempts int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer backend.Close()
	h, _ := toolChoiceTestHandler(t, backend.URL)

	// 目录里没有该模型（或没有 max_tokens）时保持透传：不拿猜测值拦客户端。
	body := `{"model":"some-unlisted-model","max_tokens":100000,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200, body=%s", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("upstream attempts=%d want 1", got)
	}
}
