package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codearts2api/internal/auth"
	"codearts2api/internal/pool"
	"codearts2api/internal/upstream"
)

func newMockSSEHandler(body string, status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if status >= 400 {
			http.Error(w, body, status)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}
}

func TestQueueRotationSkipsAccountsWithoutModel(t *testing.T) {
	var acct1Hits, acct2Hits, acct3Hits atomic.Int32
	srv1 := httptest.NewServer(newMockSSEHandler(`{"error_code":"TM.00001041","error_msg":"concurrent limit"}`, http.StatusTooManyRequests))
	defer srv1.Close()
	srv2 := httptest.NewServer(newMockSSEHandler("data: {\"choices\":[{\"delta\":{\"content\":\"wrong\"}}]}\n\ndata: [DONE]\n\n", http.StatusOK))
	defer srv2.Close()
	srv3 := httptest.NewServer(newMockSSEHandler("data: {\"choices\":[{\"delta\":{\"content\":\"right\"}}]}\n\ndata: [DONE]\n\n", http.StatusOK))
	defer srv3.Close()

	a1 := &auth.Auth{UserID: "u-q1", CloudDragonTok: "tok1", AccessKeyID: "ak1", SecretAccessKey: "sk1"}
	a2 := &auth.Auth{UserID: "u-q2", CloudDragonTok: "tok2", AccessKeyID: "ak2", SecretAccessKey: "sk2"}
	a3 := &auth.Auth{UserID: "u-q3", CloudDragonTok: "tok3", AccessKeyID: "ak3", SecretAccessKey: "sk3"}
	p, err := pool.New([]*auth.Auth{a1, a2, a3}, pool.Config{MaxConcurrent: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	p.Get("u-q1").Client = upstream.NewWithChatEndpoint(time.Second, srv1.URL)
	p.Get("u-q2").Client = upstream.NewWithChatEndpoint(time.Second, srv2.URL)
	p.Get("u-q3").Client = upstream.NewWithChatEndpoint(time.Second, srv3.URL)

	// Wrap clients' servers with hit counters via original servers? Replace clients with counting servers:
	cSrv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		acct1Hits.Add(1)
		http.Error(w, `{"error_code":"TM.00001041","error_msg":"limit"}`, http.StatusTooManyRequests)
	}))
	defer cSrv1.Close()
	cSrv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		acct2Hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"from-2\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer cSrv2.Close()
	cSrv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		acct3Hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"from-3\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer cSrv3.Close()
	p.Get("u-q1").Client = upstream.NewWithChatEndpoint(time.Second, cSrv1.URL)
	p.Get("u-q2").Client = upstream.NewWithChatEndpoint(time.Second, cSrv2.URL)
	p.Get("u-q3").Client = upstream.NewWithChatEndpoint(time.Second, cSrv3.URL)

	upstream.SetAccountModels("u-q1", []upstream.ModelInfo{{ID: "special-model"}})
	upstream.SetAccountModels("u-q2", []upstream.ModelInfo{{ID: "GLM-5.2"}})
	upstream.SetAccountModels("u-q3", []upstream.ModelInfo{{ID: "special-model"}})

	h := NewHandler(Config{
		Pool:             p,
		MaxRotate:        3,
		QueueMaxAttempts: 1,
		QueueRetryDelay:  time.Millisecond,
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"special-model","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if acct1Hits.Load() != 1 || acct2Hits.Load() != 0 || acct3Hits.Load() != 1 {
		t.Fatalf("hits q1=%d q2=%d q3=%d, want 1/0/1", acct1Hits.Load(), acct2Hits.Load(), acct3Hits.Load())
	}
}

func TestStickyAccountClearedOnGatewayTransientAndUpstream5xx(t *testing.T) {
	var hits1, hits2 atomic.Int32
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits1.Add(1)
		http.Error(w, `{"error_code":"InferHub.APIG.0101.404","error_msg":"The API does not exist or has not been published"}`, http.StatusNotFound)
	}))
	defer srv1.Close()
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits2.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok-from-2\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv2.Close()

	a1 := &auth.Auth{UserID: "u-st1", CloudDragonTok: "tok1", AccessKeyID: "ak1", SecretAccessKey: "sk1"}
	a2 := &auth.Auth{UserID: "u-st2", CloudDragonTok: "tok2", AccessKeyID: "ak2", SecretAccessKey: "sk2"}
	p, err := pool.New([]*auth.Auth{a1, a2}, pool.Config{}, "")
	if err != nil {
		t.Fatal(err)
	}
	p.Get("u-st1").Client = upstream.NewWithChatEndpoint(time.Second, srv1.URL)
	p.Get("u-st2").Client = upstream.NewWithChatEndpoint(time.Second, srv2.URL)

	h := NewHandler(Config{Pool: p, MaxRotate: 3})
	chatID := "0123456789abcdef0123456789abcdef"
	h.convMu.Lock()
	h.convAcct[chatID] = "u-st1"
	h.convMu.Unlock()

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"conversation_id":"`+chatID+`","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if hits1.Load() != 1 || hits2.Load() != 1 {
		t.Fatalf("sticky retry hits1=%d hits2=%d, want 1/1 (sticky should clear on failure)", hits1.Load(), hits2.Load())
	}
}

func TestOAuthCallbackHostSyncsSessionPort(t *testing.T) {
	p, _ := pool.New(nil, pool.Config{}, "")
	h := NewHandler(Config{
		Pool:              p,
		AuthDir:           t.TempDir(),
		Listen:            ":7866",
		OAuthCallbackHost: "https://proxy.example.com:8443/codearts",
	})
	req := httptest.NewRequest(http.MethodPost, "/admin/api/oauth/start", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var res struct {
		SessionID string `json:"session_id"`
		AuthURL   string `json:"auth_url"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	u, err := url.Parse(res.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("port"); got != "8443" {
		t.Fatalf("auth_url port = %q, want 8443", got)
	}
	sess := h.oauth.get(res.SessionID)
	if sess == nil || sess.Port != 8443 {
		t.Fatalf("session port = %+v, want 8443", sess)
	}
}

func TestOAuthCallbackRejectsOpenRedirectAndEscapesErrorHTML(t *testing.T) {
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "<script>alert(1)</script>", http.StatusBadRequest)
	}))
	defer sts.Close()

	p, _ := pool.New(nil, pool.Config{}, "")
	loginCfg := upstream.DefaultLoginConfig()
	loginCfg.STSHost = sts.URL
	h := NewHandler(Config{
		Pool:        p,
		AuthDir:     t.TempDir(),
		LoginConfig: loginCfg,
		OAuthClient: upstream.New(time.Second),
	})
	h.oauth.put(&oauthSession{ID: "s1", TicketID: "t1", Verifier: "v1", Port: 7866, CreatedAt: time.Now()})

	evilReq := httptest.NewRequest(http.MethodGet, "/oauth/callback?secret=sec&redirect="+url.QueryEscape("https://evil.example.com/phish?ticket_id=t1"), nil)
	evilRec := httptest.NewRecorder()
	h.ServeHTTP(evilRec, evilReq)
	if evilRec.Code != http.StatusBadRequest {
		t.Fatalf("open redirect status = %d, want 400", evilRec.Code)
	}

	xssReq := httptest.NewRequest(http.MethodGet, "/oauth/callback?code=bad&ticket_id=t1", nil)
	xssRec := httptest.NewRecorder()
	h.ServeHTTP(xssRec, xssReq)
	if strings.Contains(xssRec.Body.String(), "<script>alert(1)</script>") {
		t.Fatalf("unescaped error in HTML response: %s", xssRec.Body.String())
	}
	if csp := xssRec.Header().Get("Content-Security-Policy"); csp == "" {
		t.Fatal("expected Content-Security-Policy header on callback HTML")
	}
}

func TestClientCancellationDoesNotPenalizeAccount(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	a := &auth.Auth{UserID: "u-cancel", CloudDragonTok: "tok", AccessKeyID: "ak", SecretAccessKey: "sk"}
	p, err := pool.New([]*auth.Auth{a}, pool.Config{ErrThreshold: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	p.Get("u-cancel").Client = upstream.NewWithChatEndpoint(5*time.Second, srv.URL)
	h := NewHandler(Config{Pool: p})

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if !p.Healthy("u-cancel") {
		t.Fatal("account was cooled/disabled after client cancellation")
	}
}

func TestDeveloperRoleAndImagePartsForwarded(t *testing.T) {
	var sentBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sentBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	a := &auth.Auth{UserID: "u-img", CloudDragonTok: "tok", AccessKeyID: "ak", SecretAccessKey: "sk"}
	p, _ := pool.New([]*auth.Auth{a}, pool.Config{}, "")
	p.Get("u-img").Client = upstream.NewWithChatEndpoint(time.Second, srv.URL)
	h := NewHandler(Config{Pool: p})

	payload := `{
		"model":"GLM-5.2",
		"messages":[
			{"role":"developer","content":"be terse"},
			{"role":"user","content":[
				{"type":"text","text":"look:"},
				{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}
			]}
		]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	msgs, _ := sentBody["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("sent msgs=%#v, want 2", msgs)
	}
	if m0, _ := msgs[0].(map[string]any); m0["role"] != "system" {
		t.Fatalf("developer role mapped to %v, want system", m0["role"])
	}
	m1, _ := msgs[1].(map[string]any)
	parts, _ := m1["content"].([]any)
	if len(parts) != 2 {
		t.Fatalf("expected multipart image content, got %#v", m1["content"])
	}
}

func TestAvailKeyCanonicalizesAliases(t *testing.T) {
	if k1, k2 := availKey("u1", "GLM-5.2"), availKey("u1", "snap-chat"); k1 != k2 {
		t.Fatalf("availKey mismatch: %q vs %q", k1, k2)
	}
	if k1, k2 := availKey("u1", "GLM-5.2"), availKey("u1", " glm-5.2 "); k1 != k2 {
		t.Fatalf("availKey case/space mismatch: %q vs %q", k1, k2)
	}
}

func TestConcurrentConversationFlushUnderRace(t *testing.T) {
	convFile := filepath.Join(t.TempDir(), "chats.json")
	srv := httptest.NewServer(newMockSSEHandler("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n", http.StatusOK))
	defer srv.Close()

	a := &auth.Auth{UserID: "u-conv", CloudDragonTok: "tok", AccessKeyID: "ak", SecretAccessKey: "sk"}
	p, _ := pool.New([]*auth.Auth{a}, pool.Config{MaxConcurrent: 8}, "")
	p.Get("u-conv").Client = upstream.NewWithChatEndpoint(time.Second, srv.URL)
	h := NewHandler(Config{Pool: p, ConvStateFile: convFile})

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"conversation_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa`+string(rune('0'+i))+`","messages":[{"role":"user","content":"hi"}]}`))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
		}(i)
	}
	wg.Wait()
	h.FlushConversationState()
	if _, err := os.Stat(convFile); err != nil {
		t.Fatalf("expected flushed conversation state file: %v", err)
	}
}

func TestAdminRoutesDisableClearAllDeleteAndTrailingSlash(t *testing.T) {
	authDir := t.TempDir()
	a1 := auth.New("u-del1", "n1", "d", "tok1", "ak", "sk", time.Now().Add(time.Hour).Format(time.RFC3339), "", "")
	if err := auth.SaveNew(authDir, a1); err != nil {
		t.Fatal(err)
	}
	authFile := a1.PathSnapshot()
	a2 := auth.New("u-cool2", "n2", "d", "tok2", "ak", "sk", time.Now().Add(time.Hour).Format(time.RFC3339), "", "")
	p, err := pool.New([]*auth.Auth{a1, a2}, pool.Config{}, "")
	if err != nil {
		t.Fatal(err)
	}
	p.Cooldown("u-cool2", pool.CoolSoft, time.Minute, "test")
	h := NewHandler(Config{Pool: p, AuthDir: authDir})

	// GET /admin/ serves UI
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "html") {
		t.Fatalf("GET /admin/ status=%d", rec.Code)
	}

	// Clear all cooldowns
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/api/accounts/clear-cooldown", bytes.NewReader([]byte(`{}`))))
	if rec.Code != http.StatusOK || !p.Healthy("u-cool2") {
		t.Fatalf("clear-cooldown all failed: status=%d healthy=%v body=%s", rec.Code, p.Healthy("u-cool2"), rec.Body.String())
	}

	// Manual disable
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/api/accounts/disable", bytes.NewReader([]byte(`{"uid":"u-del1","reason":"op"}`))))
	if rec.Code != http.StatusOK || p.Enabled("u-del1") {
		t.Fatalf("manual disable failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Delete account removes pool entry and auth file
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/api/accounts/delete", bytes.NewReader([]byte(`{"uid":"u-del1"}`))))
	if rec.Code != http.StatusOK || p.Get("u-del1") != nil {
		t.Fatalf("delete failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(authFile); !os.IsNotExist(err) {
		t.Fatalf("expected auth file %s removed, err=%v", authFile, err)
	}
}
