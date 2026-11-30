package upstream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 2026-12-01 02:27 实测（4 个账号逐个复现）：
//
//	glm-5.3-flash 不带 maas_type: benefit → 正常 SSE
//	glm-5.3-flash 带   maas_type: benefit → InferHub.APIG.0101.404（502）
//
// 而同一个账号上，不带福利头调用完全正常。也就是说 maas_type: benefit 会把请求
// 路由到福利网关，而福利网关对 glm-5.3-flash 已不再提供服务。此时 502 与账号
// 无关、与并发无关，只与「带了这个头 + 这个模型」有关。
//
// 正确行为：识别出这个组合，自动去掉福利头重试一次；成功后记住该模型在该账号
// 上不走福利路由，后续请求直接不带（否则每次都要多打一趟 502）。
func TestBenefitHeaderGateway404RetriesPlain(t *testing.T) {
	var benefitCalls, plainCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if r.Header.Get(HeaderMaasType) == MaasBenefit {
			atomic.AddInt32(&benefitCalls, 1)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "InferHub.APIG.0101.404 The API does not exist or has not been published in the environment")
			return
		}
		atomic.AddInt32(&plainCalls, 1)
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"role":"assistant","content":"hi"}}]}`+"\n\n")
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	c.chatURL = srv.URL
	cred := SignCredential{AccessKeyID: "AK", SecretAccessKey: "SK", SecurityToken: "ST"}

	rc, err := c.ChatStreamWithOptions(context.Background(), strings.Repeat("a", 32),
		[]ChatMessage{{Role: "user", Content: "hi"}}, "", cred, "u", "glm-5.3-flash", ChatOptions{}, true)
	if err != nil {
		t.Fatalf("福利头 502 应自动降级为无头重试，实际返回错误：%v", err)
	}
	body, _ := io.ReadAll(rc)
	rc.Close()
	if !strings.Contains(string(body), "hi") {
		t.Fatalf("应拿到无头请求的流式内容，got=%q", body)
	}
	if atomic.LoadInt32(&benefitCalls) != 1 || atomic.LoadInt32(&plainCalls) != 1 {
		t.Fatalf("应恰好 1 次福利 + 1 次无头，实际 benefit=%d plain=%d", benefitCalls, plainCalls)
	}

	// 第二次调用：已记住该模型不走福利路由，应直接无头成功。
	if rc, err = c.ChatStreamWithOptions(context.Background(), strings.Repeat("b", 32),
		[]ChatMessage{{Role: "user", Content: "hi"}}, "", cred, "u", "glm-5.3-flash", ChatOptions{}, true); err != nil {
		t.Fatalf("第二次调用失败：%v", err)
	}
	_, _ = io.Copy(io.Discard, rc)
	rc.Close()
	if atomic.LoadInt32(&benefitCalls) != 1 {
		t.Fatalf("降级结论应被记住，福利头不应再发；benefitCalls=%d", benefitCalls)
	}
	if atomic.LoadInt32(&plainCalls) != 2 {
		t.Fatalf("第二次应直接走无头，plainCalls=%d", plainCalls)
	}
}

// 不带福利头时遇到同样的 502，说明是真正的网关抖动：不能无脑摘头重试
// （那会把请求打到错误的模型、或掩盖真实故障），必须原样返回错误。
func TestGateway404WithoutBenefitHeaderNotRetried(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "InferHub.APIG.0101.404 The API does not exist or has not been published in the environment")
	}))
	defer srv.Close()

	c := New(5 * time.Second)
	c.chatURL = srv.URL
	cred := SignCredential{AccessKeyID: "AK", SecretAccessKey: "SK", SecurityToken: "ST"}

	_, err := c.ChatStreamWithOptions(context.Background(), strings.Repeat("c", 32),
		[]ChatMessage{{Role: "user", Content: "hi"}}, "", cred, "u", "glm-5.3-flash", ChatOptions{}, false)
	if err == nil {
		t.Fatal("无头请求的网关 502 应原样返回")
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("无头请求不应重试，calls=%d", calls)
	}
}
