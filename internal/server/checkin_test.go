package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"codearts2api/internal/auth"
	"codearts2api/internal/pool"
	"codearts2api/internal/upstream"
)

type adminCheckinClient struct{ calls int }

func (c *adminCheckinClient) Checkin(context.Context, upstream.SignCredential) (upstream.CheckinResult, error) {
	c.calls++
	return upstream.CheckinResult{OK: true, Credits: 1000, Message: "领取成功（1000 积分）"}, nil
}

func TestAdminCheckinClaimsInsteadOfKeepalive(t *testing.T) {
	c := &adminCheckinClient{}
	a := auth.New("u1", "user", "domain", "token", "ak", "sk", time.Now().Add(2*time.Hour).Format(time.RFC3339), "", "")
	p, err := pool.New([]*auth.Auth{a}, pool.Config{CheckinClient: c}, "")
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Config{Pool: p, APIKey: "test-key"})
	for _, tc := range []struct {
		body, key     string
		status, calls int
	}{
		{`{}`, "", http.StatusUnauthorized, 0},
		{`{"uid":"missing"}`, "test-key", http.StatusNotFound, 0},
		{`{"uid":"u1"}`, "test-key", http.StatusOK, 1},
		{`{}`, "test-key", http.StatusOK, 2},
	} {
		req := httptest.NewRequest(http.MethodPost, "/admin/api/checkin", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status || c.calls != tc.calls {
			t.Fatalf("status=%d calls=%d body=%s", rec.Code, c.calls, rec.Body.String())
		}
		if rec.Code == http.StatusOK {
			var response struct {
				OK      bool           `json:"ok"`
				Results []actionResult `json:"results"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || !response.OK || len(response.Results) != 1 || response.Results[0].Credits != 1000 {
				t.Fatalf("invalid claim response: %s", rec.Body.String())
			}
		}
	}
}

func newTelemetryTestHandler(t *testing.T) (*Handler, *pool.Pool) {
	t.Helper()
	a := auth.New("u1", "user", "domain", "token", "ak", "sk", time.Now().Add(2*time.Hour).Format(time.RFC3339), "", "")
	p, err := pool.New([]*auth.Auth{a}, pool.Config{ErrThreshold: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Config{Pool: p, HistoryLimit: 10})
	return h, p
}

func accountByUID(t *testing.T, p *pool.Pool, uid string) map[string]any {
	t.Helper()
	for _, a := range p.List() {
		if a["uid"] == uid {
			return a
		}
	}
	t.Fatalf("account %s not found", uid)
	return nil
}

func TestRecordCallCountsOnlyRealUpstreamUsage(t *testing.T) {
	h, p := newTelemetryTestHandler(t)
	rec := httptest.NewRecorder()
	tw := &telemetryWriter{ResponseWriter: rec}
	tw.WriteHeader(http.StatusOK)
	_, _ = tw.Write([]byte("data"))
	usage := map[string]any{
		"prompt_tokens":         float64(11),
		"completion_tokens":     float64(7),
		"prompt_tokens_details": map[string]any{"cached_tokens": float64(3)},
	}
	h.recordCall("glm-5.2", "u1", false, tw, time.Now().Add(-5*time.Millisecond), usage, true, "")

	recs := h.hist.List(10)
	if len(recs) != 1 {
		t.Fatalf("history records = %d, want 1", len(recs))
	}
	if !recs[0].UsageKnown || !recs[0].Success || recs[0].PromptTokens != 11 || recs[0].CompletionTokens != 7 || recs[0].CachedTokens != 3 {
		t.Fatalf("record = %+v, want measured usage 11/7/3", recs[0])
	}
	a := accountByUID(t, p, "u1")
	if a["tokens_prompt"] != int64(11) || a["tokens_completion"] != int64(7) || a["tokens_cached"] != int64(3) || a["calls"] != int64(1) {
		t.Fatalf("account aggregates = %+v", a)
	}
	sum := summarize(h.hist.List(10))
	if sum["prompt_tokens"] != 11 || sum["completion_tokens"] != 7 || sum["cached_tokens"] != 3 {
		t.Fatalf("summary = %+v, want measured token totals", sum)
	}
	if sum["unknown_usage_calls"] != 0 || sum["success_count"] != 1 {
		t.Fatalf("summary = %+v, want 0 unknown and 1 success", sum)
	}
}

func TestRecordCallKeepsUnknownUsageOutOfAggregates(t *testing.T) {
	h, p := newTelemetryTestHandler(t)
	tw := &telemetryWriter{ResponseWriter: httptest.NewRecorder()}
	tw.WriteHeader(http.StatusOK)
	h.recordCall("glm-5.2", "u1", false, tw, time.Now().Add(-5*time.Millisecond), nil, true, "")

	rec := h.hist.List(1)[0]
	if rec.UsageKnown {
		t.Fatalf("missing upstream usage must stay unknown: %+v", rec)
	}
	if rec.PromptTokens != 0 || rec.CompletionTokens != 0 || rec.CachedTokens != 0 {
		t.Fatalf("unknown usage was materialized as zeros: %+v", rec)
	}
	a := accountByUID(t, p, "u1")
	if a["tokens_prompt"] != int64(0) || a["tokens_completion"] != int64(0) || a["calls"] != int64(1) {
		t.Fatalf("unknown usage polluted account aggregates: %+v", a)
	}
	sum := summarize(h.hist.List(10))
	if sum["unknown_usage_calls"] != 1 || sum["prompt_tokens"] != 0 || sum["completion_tokens"] != 0 {
		t.Fatalf("summary = %+v, want unknown counted and no measured tokens", sum)
	}
}

func TestRecordCallMarksHTTP200StreamFailure(t *testing.T) {
	h, p := newTelemetryTestHandler(t)
	tw := &telemetryWriter{ResponseWriter: httptest.NewRecorder()}
	tw.WriteHeader(http.StatusOK)
	_, _ = tw.Write([]byte("data: partial\n\n"))
	h.recordCall("glm-5.2", "u1", true, tw, time.Now().Add(-5*time.Millisecond), nil, false, "stream broke after 200")

	rec := h.hist.List(1)[0]
	if rec.Success {
		t.Fatalf("HTTP 200 followed by stream error recorded as success: %+v", rec)
	}
	if rec.Status != http.StatusOK || rec.Error != "stream broke after 200" {
		t.Fatalf("record = %+v, want status 200 with stream error", rec)
	}
	a := accountByUID(t, p, "u1")
	if a["calls"] != int64(0) || a["tokens_prompt"] != int64(0) {
		t.Fatalf("failed stream counted as successful usage: %+v", a)
	}
	if sum := summarize(h.hist.List(10)); sum["success_count"] != 0 {
		t.Fatalf("summary = %+v, want no successful calls", sum)
	}
}
