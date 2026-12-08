package scheduler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"codearts2api/internal/auth"
	"codearts2api/internal/pool"
	"codearts2api/internal/upstream"
)

type failingCheckinClient struct{ calls int }

func (f *failingCheckinClient) Checkin(context.Context, upstream.SignCredential) (upstream.CheckinResult, error) {
	f.calls++
	return upstream.CheckinResult{}, errors.New("temporary activity failure")
}

func TestAutoCheckinOptOutAndRetry(t *testing.T) {
	c := &failingCheckinClient{}
	a := auth.New("u1", "user", "domain", "token", "ak", "sk", time.Now().Add(2*time.Hour).Format(time.RFC3339), "", "")
	p, err := pool.New([]*auth.Auth{a}, pool.Config{CheckinClient: c}, "")
	if err != nil {
		t.Fatal(err)
	}
	New(Config{Pool: p}).Tick(context.Background())
	if c.calls != 0 {
		t.Fatal("auto claim ran while opted out")
	}
	s := New(Config{Pool: p, CreditsAutoClaim: true})
	s.Tick(context.Background())
	s.Tick(context.Background())
	if c.calls != 2 || !p.Healthy("u1") {
		t.Fatalf("retry failed or account damaged: calls=%d", c.calls)
	}
	p.Disable("u1", "manual")
	s.Tick(context.Background())
	if c.calls != 2 {
		t.Fatal("disabled account was claimed")
	}
}

type blockingCheckinClient struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingCheckinClient) Checkin(ctx context.Context, _ upstream.SignCredential) (upstream.CheckinResult, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return upstream.CheckinResult{OK: true}, nil
	case <-ctx.Done():
		return upstream.CheckinResult{}, ctx.Err()
	}
}

type fakeKeepaliveClient struct {
	calls int
}

func (f *fakeKeepaliveClient) CreditStatistics(context.Context, upstream.SignCredential) (*upstream.CreditStat, map[string]any, error) {
	f.calls++
	return &upstream.CreditStat{Total: 100, Used: 0, Remain: 100, FetchedAt: time.Now().Unix()}, nil, nil
}

func TestStalledCheckinDoesNotBlockNextAccountRefresh(t *testing.T) {
	dpopPrivateJWK, err := upstream.NewDPoPPrivateJWK()
	if err != nil {
		t.Fatal(err)
	}
	var refreshedBeforeCheckinFinishes bool
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshedBeforeCheckinFinishes = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"credentials":{"securitytoken":"new-tok","access":"ak","secret":"sk","expires_at":"2099-01-01T00:00:00Z"},"refresh_token":"new-rt"}`))
	}))
	defer sts.Close()

	loginCfg := upstream.DefaultLoginConfig()
	loginCfg.STSHost = sts.URL
	a1 := auth.New("u1", "u1", "d", "tok1", "ak", "sk",
		time.Now().Add(2*time.Hour).Format(time.RFC3339), "", "")
	a2 := auth.New("u2", "u2", "d", "tok2", "ak", "sk",
		time.Now().Add(10*time.Minute).Format(time.RFC3339), "refresh-u2", "verifier", dpopPrivateJWK)

	bc := &blockingCheckinClient{started: make(chan struct{}, 2), release: make(chan struct{})}
	p, err := pool.New([]*auth.Auth{a1, a2}, pool.Config{CheckinClient: bc, RefreshSkew: 30 * time.Minute, LoginConfig: loginCfg}, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	done := make(chan struct{})
	go func() {
		New(Config{Pool: p, CreditsAutoClaim: true, RefreshSkew: 30 * time.Minute}).Tick(ctx)
		close(done)
	}()

	<-bc.started
	if !refreshedBeforeCheckinFinishes {
		close(bc.release)
		<-done
		t.Fatal("expected pass 1 token refresh for u2 before checkin phase started")
	}
	close(bc.release)
	<-done
}

func TestKeepaliveTickPingsIdleAccountsOnly(t *testing.T) {
	kc := &fakeKeepaliveClient{}
	a1 := auth.New("u-idle", "n1", "d", "t1", "ak", "sk", time.Now().Add(time.Hour).Format(time.RFC3339), "", "")
	a2 := auth.New("u-busy", "n2", "d", "t2", "ak", "sk", time.Now().Add(time.Hour).Format(time.RFC3339), "", "")
	p, err := pool.New([]*auth.Auth{a1, a2}, pool.Config{KeepaliveClient: kc, KeepaliveWindow: time.Millisecond}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !p.AcquireLock("u-busy") {
		t.Fatal("AcquireLock(u-busy) failed")
	}
	defer p.ReleaseLock("u-busy")
	time.Sleep(5 * time.Millisecond)

	s := New(Config{Pool: p, KeepaliveInterval: time.Minute})
	s.KeepaliveTick(context.Background())
	if kc.calls != 1 {
		t.Fatalf("KeepaliveTick calls = %d, want 1 (busy account must be skipped)", kc.calls)
	}
}
