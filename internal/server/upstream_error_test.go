package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codearts2api/internal/auth"
	"codearts2api/internal/pool"
	"codearts2api/internal/upstream"
)

// 华为 APIG 网关级的 502（InferHub.APIG.0101.404 "The API does not exist or
// has not been published in the environment"）是与账号无关的平台侧抖动。
//
// 实测线上（2026-11-30 23:27 / 23:44 / 2026-12-01 00:19 / 00:33 四波）：
// 同一个请求轮转账号时，每个账号都拿到同样的 502，于是 handleUpstreamError
// 走 `ae.Status >= 500` 分支把**整池账号依次冷却 10 分钟**，CPA 侧此后
// 全部 codearts 模型都返回 503 no_healthy_account。
//
// 正确行为：记录日志，不冷却账号、不标记模型不可用、也不结束轮转。
func TestGateway502DoesNotCoolAccount(t *testing.T) {
	a := &auth.Auth{UserID: "u-gw", UserName: "u-gw", AccessKeyID: "AK", SecretAccessKey: "SK", CloudDragonTok: "ST"}
	p, err := pool.New([]*auth.Auth{a}, pool.Config{}, "")
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Config{Pool: p, Upstream: upstream.New(time.Second), ErrCooldown: time.Minute, ErrThreshold: 1})

	err502 := &upstream.ApiError{
		Code: 502, Status: 502, Path: "/api/v2/chat/completions",
		Message: "InferHub.APIG.0101.404 The API does not exist or has not been published in the environment",
	}
	if h.handleUpstreamError(p.Get("u-gw"), "glm-5.3", err502) {
		t.Error("网关抖动不是模型级不可用，不该返回 true 结束轮转")
	}
	if !p.Healthy("u-gw") {
		t.Error("网关级 502 不得冷却账号：轮转会因此把整池账号挨个冷却")
	}
	if st, _ := modelAvailability("u-gw", "glm-5.3"); st == availUnusable {
		t.Error("网关抖动不得把模型标记为不可用（会误下架 30 分钟）")
	}

	// 真正的账号级故障（非网关签名）仍然必须冷却。
	err503 := &upstream.ApiError{Code: 503, Status: 503, Path: "/api/v2/chat/completions", Message: "upstream unavailable: connection reset"}
	h.handleUpstreamError(p.Get("u-gw"), "glm-5.3", err503)
	if p.Healthy("u-gw") {
		t.Error("普通 5xx 仍应冷却账号，不能被网关豁免顺手放过")
	}
}

// 华为云 WAF 风控页同样是平台侧抖动：502 + HTML（CloudWAF / 访问被拦截）。
// 2026-12-01 01:19、01:38 两波实测，4 个账号里 3 个在 3 秒内依次冷却 10 分钟，
// 期间全部 codearts 模型 503。WAF 拦截与账号凭据无关，换账号只会再被拦一次。
//
// handleUpstreamError 的 bool 只表示「模型级不可用」，WAF 不属于该语义；请求级
// 终止（不再换号绕行）由 chatCompletions 的 terminal 分支负责，见
// TestCloudWAFBlockIsTerminal。
func TestCloudWAF502DoesNotCoolAccount(t *testing.T) {
	a := &auth.Auth{UserID: "u-waf", UserName: "u-waf", AccessKeyID: "AK", SecretAccessKey: "SK", CloudDragonTok: "ST"}
	p, err := pool.New([]*auth.Auth{a}, pool.Config{}, "")
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Config{Pool: p, Upstream: upstream.New(time.Second), ErrCooldown: time.Minute, ErrThreshold: 1})

	body := `InferHub.MaaS.003002002.502 <!DOCTYPE html><html style="height:100%;width:100%"><head>` +
		`<meta http-equiv="Content-Type" content="text/html; charset=utf-8" />` +
		`<meta http-equiv="Server" content="CloudWAF" />` +
		`<title id="title">访问被拦截！</title></head><body onload="bindall()"></body></html>`
	errWAF := &upstream.ApiError{Code: 502, Status: 502, Path: "/api/v2/chat/completions", Message: body}

	if !isExplicitWAFBlockError(errWAF) {
		t.Fatal("typed ApiError 的 CloudWAF 签名应被识别为显式拦截")
	}
	if h.handleUpstreamError(p.Get("u-waf"), "glm-5.3-flash", errWAF) {
		t.Error("WAF 风控不是模型级不可用，不应返回 true")
	}
	if !p.Healthy("u-waf") {
		t.Error("WAF 502 不得冷却账号")
	}
	if st, _ := modelAvailability("u-waf", "glm-5.3-flash"); st == availUnusable {
		t.Error("WAF 502 不得把模型标记为不可用")
	}
}

const (
	gatewayAPIGErrorData = `{"error_code":"InferHub.APIG.0101.404","error_msg":"The API does not exist or has not been published in the environment"}`
	gatewayWAFErrorData  = `{"error_code":"InferHub.MaaS.003002002.502","error_msg":"访问被拦截！<meta http-equiv=\"Server\" content=\"CloudWAF\" />"}`
)

// gatewaySSEBody 构造上游 SSE：可选先发一段正文，再发结构化平台错误。
// 首帧即错误时 preflightSSE 会返回 *upstream.ApiError；正文之后再报错时，
// handler 只能在 AggregateRaw/StreamCapture 里拿到 *upstream.UpstreamError。
func gatewaySSEBody(afterChunk bool, errData string) string {
	var b strings.Builder
	if afterChunk {
		b.WriteString("data: {\"text\":\"partial\"}\n\n")
	}
	b.WriteString("event: done\ndata: " + errData + "\n\n")
	return b.String()
}

func newGatewayUpstream(t *testing.T, status int, body string, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		if status != http.StatusOK {
			w.WriteHeader(status)
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newGatewayHandler(t *testing.T, uuidPrefix, upstreamURL string, accounts int) (*Handler, *pool.Pool) {
	t.Helper()
	auths := make([]*auth.Auth, accounts)
	for i := range auths {
		name := fmt.Sprintf("%s-%d", uuidPrefix, i)
		auths[i] = auth.New(name, name, "domain", "token", "ak", "sk", time.Now().Add(time.Hour).Format(time.RFC3339), "", "")
	}
	p, err := pool.New(auths, pool.Config{MaxConcurrent: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, acct := range p.Accounts() {
		acct.Client = upstream.NewWithChatEndpoint(5*time.Second, upstreamURL)
	}
	h := NewHandler(Config{
		Pool:         p,
		Upstream:     upstream.New(time.Second),
		ErrCooldown:  time.Minute,
		ErrThreshold: 1,
		MaxRotate:    accounts,
	})
	return h, p
}

func runGatewayChat(t *testing.T, h *Handler, stream bool) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"model":"glm-5.2","stream":%t,"messages":[{"role":"user","content":"hi"}]}`, stream)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertGatewayHealthy(t *testing.T, p *pool.Pool, model, context string) {
	t.Helper()
	for _, acct := range p.Accounts() {
		if !p.Healthy(acct.Name) {
			t.Errorf("%s: account %s must stay healthy", context, acct.Name)
		}
		if st, reason := modelAvailability(acct.UID, model); st == availUnusable {
			t.Errorf("%s: model must not be marked unusable, reason=%q", context, reason)
		}
	}
}

// APIG.0101.404 在首帧就出现时由 preflightSSE 转成 typed *upstream.ApiError。
// 与账号无关，两个账号各打一次后仍应全部健康，最终返回 503 而不是冷却整池。
func TestGatewayAPIGPreflightAPIErrorKeepsAccountHealthy(t *testing.T) {
	const model = "glm-5.2"
	var calls atomic.Int32
	srv := newGatewayUpstream(t, http.StatusOK, gatewaySSEBody(false, gatewayAPIGErrorData), &calls)
	h, p := newGatewayHandler(t, "u-apig-preflight", srv.URL, 2)

	rec := runGatewayChat(t, h, true)

	assertGatewayHealthy(t, p, model, "APIG preflight")
	if got := calls.Load(); got != 2 {
		t.Errorf("APIG 与账号无关，应继续轮转两个账号；upstream calls=%d", got)
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("轮转耗尽后应为 503，got=%d body=%s", rec.Code, rec.Body.String())
	}
}

// APIG.0101.404 出现在首个正文分片之后：非流式走 AggregateRaw，流式走
// StreamCapture，两者都必须拿到 *upstream.UpstreamError 且不得罚账号/模型。
func TestGatewayAPIGAfterStreamChunkKeepsAccountHealthy(t *testing.T) {
	const model = "glm-5.2"
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			var calls atomic.Int32
			srv := newGatewayUpstream(t, http.StatusOK, gatewaySSEBody(true, gatewayAPIGErrorData), &calls)
			h, p := newGatewayHandler(t, fmt.Sprintf("u-apig-after-%t", stream), srv.URL, 2)

			rec := runGatewayChat(t, h, stream)

			assertGatewayHealthy(t, p, model, "APIG after chunk")
			if stream {
				if got := calls.Load(); got != 1 {
					t.Errorf("流式首包后失败无法换号；upstream calls=%d", got)
				}
				if !strings.Contains(rec.Body.String(), "partial") {
					t.Errorf("首个分片应已下发，body=%s", rec.Body.String())
				}
			} else if got := calls.Load(); got != 2 {
				t.Errorf("非流式聚合失败仍可轮转；upstream calls=%d", got)
			}
		})
	}
}

// 显式 CloudWAF 拦截是本次请求的终点：不得继续换号绕行，也不得改动账号健康。
// 首帧错误是 typed *upstream.ApiError，正文之后错误是 *upstream.UpstreamError；两者都要覆盖。
func TestCloudWAFBlockIsTerminal(t *testing.T) {
	const model = "glm-5.2"
	for _, tc := range []struct {
		name       string
		stream     bool
		afterChunk bool
	}{
		{"preflight_nonstream", false, false},
		{"after_chunk_nonstream", false, true},
		{"preflight_stream", true, false},
		{"after_chunk_stream", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := newGatewayUpstream(t, http.StatusOK, gatewaySSEBody(tc.afterChunk, gatewayWAFErrorData), &calls)
			h, p := newGatewayHandler(t, "u-waf-"+tc.name, srv.URL, 2)

			rec := runGatewayChat(t, h, tc.stream)

			assertGatewayHealthy(t, p, model, "CloudWAF "+tc.name)
			if got := calls.Load(); got != 1 {
				t.Errorf("WAF 拦截必须终止本次请求，不得换号绕行；upstream calls=%d", got)
			}
			if tc.stream && tc.afterChunk {
				// SSE 头已发出，只能在流内返回上游错误。
				if rec.Code != http.StatusOK {
					t.Errorf("流式已开始后状态码固定为 200，got=%d", rec.Code)
				}
				if !strings.Contains(rec.Body.String(), "event: error") {
					t.Errorf("应下发流内错误事件，body=%s", rec.Body.String())
				}
			} else if rec.Code != http.StatusBadGateway {
				t.Errorf("WAF 拦截应直接返回上游失败 502，got=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

// 普通 5xx（无平台签名）必须保留原有账号健康处罚，HTTP 状态与 SSE 内嵌错误
// 两种载体都不能被网关豁免顺手放过。
func TestUpstreamErrorOrdinary5xxStillCoolsAccount(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"http_502", http.StatusBadGateway, "upstream unavailable: connection reset"},
		{"sse_after_chunk", http.StatusOK, gatewaySSEBody(true, `{"error_code":"InferHub.MaaS.003002002.500","error_msg":"upstream service error"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := newGatewayUpstream(t, tc.status, tc.body, &calls)
			h, p := newGatewayHandler(t, "u-ordinary-"+tc.name, srv.URL, 1)

			rec := runGatewayChat(t, h, false)

			if p.Healthy(p.Accounts()[0].Name) {
				t.Error("普通 5xx 仍应冷却账号")
			}
			if rec.Code != http.StatusServiceUnavailable {
				t.Errorf("无可用账号时应为 503，got=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

// 401 是 auth 级结论，必须优先于平台级文本分类：即使上游把 APIG/WAF 文案
// 塞进 401 响应，也仍走原有 Disable 分支，不能当成网关抖动放过。
func TestGatewayAPIError401KeepsAuthDisablePrecedence(t *testing.T) {
	const apigText = "InferHub.APIG.0101.404 The API does not exist or has not been published in the environment"
	const wafText = `InferHub.MaaS.003002002.502 访问被拦截！<meta http-equiv="Server" content="CloudWAF" />`
	for _, tc := range []struct {
		name   string
		status int
		code   int
		msg    string
	}{
		{"status_401_apig_text", 401, 502, apigText},
		{"code_401_waf_text", 502, 401, wafText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "u-401-" + tc.name
			a := &auth.Auth{UserID: name, UserName: name, AccessKeyID: "AK", SecretAccessKey: "SK", CloudDragonTok: "ST"}
			p, err := pool.New([]*auth.Auth{a}, pool.Config{}, "")
			if err != nil {
				t.Fatal(err)
			}
			h := NewHandler(Config{Pool: p, Upstream: upstream.New(time.Second), ErrCooldown: time.Minute, ErrThreshold: 1})

			err401 := &upstream.ApiError{Code: tc.code, Status: tc.status, Path: "/api/v2/chat/completions", Message: tc.msg}
			if isGatewayTransientError(err401) {
				t.Error("typed 401 不得被 gateway 文本分类吸收")
			}
			if isExplicitWAFBlockError(err401) {
				t.Error("typed 401 不得被 WAF 文本分类吸收")
			}
			if h.handleUpstreamError(p.Get(name), "glm-5.2", err401) {
				t.Error("401 不是模型级不可用")
			}
			if p.Enabled(name) {
				t.Error("typed 401 必须保持原有 auth/disable 优先级")
			}
		})
	}
}

func TestGatewayTransientClassifier(t *testing.T) {
	yes := []string{
		"InferHub.APIG.0101.404 The API does not exist or has not been published in the environment",
		"inferhub.apig.0101.404 The API does not exist",
		"The API does not exist or has not been published in the environment",
		// 华为云 WAF 风控页（2026-12-01 01:19 / 01:38 实测，整池 3 个账号 3 秒内
		// 被依次冷却 10 分钟）：502 + HTML，`<meta http-equiv="Server" content="CloudWAF" />`。
		`InferHub.MaaS.003002002.502 <!DOCTYPE html><html style="height:100%;width:100%"><head><meta http-equiv="Server" content="CloudWAF" /><title id="title">访问被拦截！</title></head><body onload="bindall()">`,
		"InferHub.MaaS.003002002.502 访问被拦截",
	}
	no := []string{
		"InferHub.002002009.404 The model is not registered",
		"TM.00001041 并发会话数已达上限(3个)",
		"dial tcp: i/o timeout",
		"upstream unavailable: connection reset",
		"InferHub.MaaS.003002002.500 upstream service error",
		"",
	}
	for _, s := range yes {
		if !isGatewayTransientMessage(s) {
			t.Errorf("应判为网关抖动: %q", s)
		}
	}
	for _, s := range no {
		if isGatewayTransientMessage(s) {
			t.Errorf("不应判为网关抖动: %q", s)
		}
	}
}
