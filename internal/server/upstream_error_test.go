package server

import (
	"context"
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

// 福利模型摘头重试成功后，客户端要记住「这模型别走福利路由」，否则每次请求
// 都要先吃一趟 502 再降级——延迟翻倍且会被上游当成异常流量。
func TestBenefitFallbackRememberedPerModel(t *testing.T) {
	var benefitHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if r.Header.Get(upstream.HeaderMaasType) == upstream.MaasBenefit {
			atomic.AddInt32(&benefitHits, 1)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "InferHub.APIG.0101.404 The API does not exist or has not been published in the environment")
			return
		}
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"role":"assistant","content":"ok"}}]}`+"\n\n")
	}))
	defer srv.Close()

	c := upstream.NewWithChatEndpoint(5*time.Second, srv.URL)
	cred := upstream.SignCredential{AccessKeyID: "AK", SecretAccessKey: "SK", SecurityToken: "ST"}
	for i := 0; i < 3; i++ {
		rc, err := c.ChatStreamWithOptions(context.Background(), strings.Repeat("d", 32),
			[]upstream.ChatMessage{{Role: "user", Content: "hi"}}, "", cred, "u", "glm-5.3-flash", upstream.ChatOptions{}, true)
		if err != nil {
			t.Fatalf("第 %d 次调用失败：%v", i+1, err)
		}
		_, _ = io.Copy(io.Discard, rc)
		rc.Close()
	}
	if n := atomic.LoadInt32(&benefitHits); n != 1 {
		t.Fatalf("降级结论应被记住：3 次调用只该有 1 次带福利头，实际 %d", n)
	}
}

// 华为云 WAF 风控页同样是平台侧抖动：502 + HTML（CloudWAF / 访问被拦截）。
// 2026-12-01 01:19、01:38 两波实测，4 个账号里 3 个在 3 秒内依次冷却 10 分钟，
// 期间全部 codearts 模型 503。WAF 拦截与账号凭据无关，换账号只会再被拦一次。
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

	if h.handleUpstreamError(p.Get("u-waf"), "glm-5.3-flash", errWAF) {
		t.Error("WAF 风控不是模型级不可用，不该返回 true 结束轮转")
	}
	if !p.Healthy("u-waf") {
		t.Error("WAF 502 不得冷却账号")
	}
	if st, _ := modelAvailability("u-waf", "glm-5.3-flash"); st == availUnusable {
		t.Error("WAF 502 不得把模型标记为不可用")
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
