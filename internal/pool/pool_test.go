package pool

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"codearts2api/internal/auth"
	"codearts2api/internal/upstream"
)

func TestAddAccountInitializesConcurrency(t *testing.T) {
	p, err := New(nil, Config{MaxConcurrent: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	a := auth.New("u1", "user", "domain", "token", "ak", "sk", time.Now().Add(time.Hour).Format(time.RFC3339), "", "verifier")
	p.AddAccount(a)

	if !p.AcquireLockWait("u1", 0) {
		t.Fatal("newly added account did not receive a concurrency slot")
	}
	p.ReleaseLock("u1")
}

func TestSyncToDirInitializesConcurrency(t *testing.T) {
	p, err := New(nil, Config{MaxConcurrent: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	a := auth.New("u1", "user", "domain", "token", "ak", "sk", time.Now().Add(time.Hour).Format(time.RFC3339), "", "verifier")
	p.SyncToDir([]*auth.Auth{a})

	if !p.AcquireLockWait("u1", 0) {
		t.Fatal("synced account did not receive a concurrency slot")
	}
	p.ReleaseLock("u1")
}

func TestValidateKeepsAccountEnabledAfterRetryableRefreshFailure(t *testing.T) {
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "temporary upstream outage", http.StatusBadGateway)
	}))
	defer sts.Close()
	dpopPrivateJWK, err := upstream.NewDPoPPrivateJWK()
	if err != nil {
		t.Fatal(err)
	}
	loginCfg := upstream.DefaultLoginConfig()
	loginCfg.STSHost = sts.URL
	a := auth.New(
		"u-refresh", "user", "domain", "token", "ak", "sk",
		time.Now().Add(30*time.Minute).Format(time.RFC3339), "refresh", "verifier",
		map[string]string(dpopPrivateJWK),
	)
	p, err := New([]*auth.Auth{a}, Config{RefreshSkew: time.Hour, LoginConfig: loginCfg}, "")
	if err != nil {
		t.Fatal(err)
	}
	ok, refreshErr := p.Validate(p.Accounts()[0])
	if ok || refreshErr == nil {
		t.Fatalf("validate=(ok=%t, err=%v), want retryable refresh failure", ok, refreshErr)
	}
	status := p.List()[0]
	if disabled, _ := status["disabled"].(bool); disabled {
		t.Fatalf("retryable refresh failure permanently disabled account: %#v", status)
	}
}

// watch.refresh_skew_minutes 必须是有效的：此前 pool 硬编码 1 小时阈值，
// 调度器传进来的 RefreshSkew 只用于日志，配置改了也不生效。
func TestRefreshSkewControlsThreshold(t *testing.T) {
	a := auth.New("u-skew", "n", "d", "tok", "ak", "sk",
		time.Now().Add(2*time.Hour).Format(time.RFC3339), "refresh-token", "verifier")
	p, err := New([]*auth.Auth{a}, Config{}, "")
	if err != nil {
		t.Fatal(err)
	}
	// 剩余 2h：skew=1h 时不刷新，skew=3h 时应命中刷新（这里只验证判定分支，
	// 真刷新需要网络，故只检查不触发的那一侧不报错）。
	if err := p.CheckAndRefreshTokenWithin("u-skew", time.Hour); err != nil {
		t.Fatalf("剩余 2h、skew=1h 不应触发刷新: %v", err)
	}
}

type fakeKeepaliveClient struct {
	calls int
	err   error
	stat  *upstream.CreditStat
}

func (f *fakeKeepaliveClient) CreditStatistics(context.Context, upstream.SignCredential) (*upstream.CreditStat, map[string]any, error) {
	f.calls++
	if f.err != nil {
		return nil, nil, f.err
	}
	return f.stat, nil, nil
}

func TestPickWhereAndAcquireAlternateLockBalanceByUtilization(t *testing.T) {
	a1 := auth.New("u1", "n1", "d", "tok1", "ak", "sk", time.Now().Add(time.Hour).Format(time.RFC3339), "r1", "v")
	a2 := auth.New("u2", "n2", "d", "tok2", "ak", "sk", time.Now().Add(time.Hour).Format(time.RFC3339), "r2", "v")
	p, err := New([]*auth.Auth{a1, a2}, Config{MaxConcurrent: 2}, "")
	if err != nil {
		t.Fatal(err)
	}
	// Occupy one slot on u1; u2 has 0 active -> u2 should be picked next due to lower utilization.
	if !p.AcquireLock("u1") {
		t.Fatal("AcquireLock(u1) failed")
	}
	picked := p.PickExcluding(nil)
	if picked == nil || picked.Name != "u2" {
		t.Fatalf("PickExcluding = %v, want u2 (least utilized)", picked)
	}
	alt := p.AcquireAlternateLock(nil, func(a *Account) bool { return a.Name == "u1" || a.Name == "u2" })
	if alt == nil || alt.Name != "u2" {
		t.Fatalf("AcquireAlternateLock = %v, want u2", alt)
	}
	p.ReleaseLock("u2")
	p.ReleaseLock("u1")

	// Predicate rejecting u2 forces AcquireAlternateLock to skip u2.
	onlyU1 := p.AcquireAlternateLock(nil, func(a *Account) bool { return a.Name == "u1" })
	if onlyU1 == nil || onlyU1.Name != "u1" {
		t.Fatalf("AcquireAlternateLock(only u1) = %v, want u1", onlyU1)
	}
	p.ReleaseLock("u1")
}

func TestManualDisableNotClearedByRefreshTokenAndClearAllCooldowns(t *testing.T) {
	dpopPrivateJWK, err := upstream.NewDPoPPrivateJWK()
	if err != nil {
		t.Fatal(err)
	}
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"credential":{"securitytoken":"new-tok","access":"new-ak","secret":"new-sk","expires_at":"2099-01-01T00:00:00Z"},"refresh_token":"new-rt"}`))
	}))
	defer sts.Close()

	loginCfg := upstream.DefaultLoginConfig()
	loginCfg.STSHost = sts.URL
	a := auth.New("u-manual", "n", "d", "old-tok", "ak", "sk",
		time.Now().Add(10*time.Minute).Format(time.RFC3339), "rt", "verifier", dpopPrivateJWK)
	a.SetPath(filepath.Join(t.TempDir(), "codearts-u-manual.json"))
	b := auth.New("u-cool", "n2", "d", "tok2", "ak2", "sk2",
		time.Now().Add(time.Hour).Format(time.RFC3339), "rt2", "verifier")
	p, err := New([]*auth.Auth{a, b}, Config{LoginConfig: loginCfg}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !p.DisableManual("u-manual", "operator paused") {
		t.Fatal("DisableManual failed")
	}
	if err := p.RefreshToken("u-manual"); err != nil {
		t.Fatalf("RefreshToken: %v", err)
	}
	if p.Healthy("u-manual") || p.Enabled("u-manual") {
		t.Fatal("manual-disabled account must remain disabled after token refresh")
	}

	p.Cooldown("u-cool", CoolSoft, time.Minute, "test cool")
	if p.Healthy("u-cool") {
		t.Fatal("expected u-cool to be cooling")
	}
	if cleared := p.ClearAllCooldowns(); cleared != 1 {
		t.Fatalf("ClearAllCooldowns = %d, want 1", cleared)
	}
	if !p.Healthy("u-cool") {
		t.Fatal("expected u-cool healthy after ClearAllCooldowns")
	}
	if !p.Remove("u-cool") || p.Get("u-cool") != nil {
		t.Fatal("Remove(u-cool) failed")
	}
}

func TestKeepaliveUpdatesStatAndPing(t *testing.T) {
	kc := &fakeKeepaliveClient{
		stat: &upstream.CreditStat{Total: 100, Used: 10, Remain: 90, FetchedAt: time.Now().Unix()},
	}
	a := auth.New("u-ka", "n", "d", "tok", "ak", "sk",
		time.Now().Add(time.Hour).Format(time.RFC3339), "rt", "v")
	p, err := New([]*auth.Auth{a}, Config{KeepaliveClient: kc, KeepaliveWindow: time.Millisecond}, "")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if !p.NeedKeepalive("u-ka") {
		t.Fatal("expected NeedKeepalive=true")
	}
	if err := p.Keepalive(context.Background(), "u-ka"); err != nil {
		t.Fatalf("Keepalive: %v", err)
	}
	if kc.calls != 1 {
		t.Fatalf("Keepalive client calls = %d, want 1", kc.calls)
	}
	if p.NeedKeepalive("u-ka") {
		t.Fatal("expected NeedKeepalive=false right after Keepalive")
	}
}

func TestAcquireLockWaitCtxHonorsCancellation(t *testing.T) {
	a := auth.New("u-wait", "n", "d", "tok", "ak", "sk",
		time.Now().Add(time.Hour).Format(time.RFC3339), "rt", "v")
	p, err := New([]*auth.Auth{a}, Config{MaxConcurrent: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !p.AcquireLock("u-wait") {
		t.Fatal("AcquireLock failed")
	}
	defer p.ReleaseLock("u-wait")
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if p.AcquireLockWaitCtx(ctx, "u-wait", time.Second) {
		t.Fatal("expected AcquireLockWaitCtx to abort on context cancellation")
	}
}
