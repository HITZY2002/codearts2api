package pool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codearts2api/internal/auth"
	"codearts2api/internal/upstream"
)

type checkinClientFunc func(context.Context, upstream.SignCredential) (upstream.CheckinResult, error)

func (f checkinClientFunc) Checkin(ctx context.Context, cred upstream.SignCredential) (upstream.CheckinResult, error) {
	return f(ctx, cred)
}

func TestCheckinSerializesAndKeepsInferenceHealthy(t *testing.T) {
	var calls, active, peak atomic.Int32
	client := checkinClientFunc(func(ctx context.Context, cred upstream.SignCredential) (upstream.CheckinResult, error) {
		calls.Add(1)
		n := active.Add(1)
		if n > peak.Load() {
			peak.Store(n)
		}
		defer active.Add(-1)
		if cred.SecurityToken != "token" || cred.AccessKeyID != "ak" {
			t.Error("wrong credential snapshot")
		}
		time.Sleep(10 * time.Millisecond)
		return upstream.CheckinResult{}, errors.New("activity unavailable")
	})
	a := auth.New("u1", "user", "domain", "token", "ak", "sk", time.Now().Add(2*time.Hour).Format(time.RFC3339), "", "")
	p, err := New([]*auth.Auth{a}, Config{ErrThreshold: 1, CheckinClient: client}, "")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = p.Checkin(context.Background(), "u1") }()
	}
	wg.Wait()
	if calls.Load() != 3 || peak.Load() != 1 {
		t.Fatalf("calls=%d peak=%d", calls.Load(), peak.Load())
	}
	st := p.List()[0]
	if !p.Healthy("u1") || st["err_count"] != 0 || st["active_concurrent"] != 0 {
		t.Fatalf("activity error damaged inference: %+v", st)
	}
	if st["checkin"].(*CheckinStatus).OK {
		t.Fatal("failed checkin reported as success")
	}
	p.Disable("u1", "manual")
	if _, err := p.Checkin(context.Background(), "u1"); err == nil || calls.Load() != 3 {
		t.Fatal("disabled account was claimed")
	}
}

func TestCheckinExposesReturnedCreditsWithoutLocalCumulativeFallback(t *testing.T) {
	client := checkinClientFunc(func(ctx context.Context, cred upstream.SignCredential) (upstream.CheckinResult, error) {
		return upstream.CheckinResult{OK: true, Credits: 4000, Message: "领取成功（4000 积分）"}, nil
	})
	a := auth.New("u1", "user", "domain", "token", "ak", "sk", time.Now().Add(2*time.Hour).Format(time.RFC3339), "", "")
	p, err := New([]*auth.Auth{a}, Config{ErrThreshold: 1, CheckinClient: client}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Checkin(context.Background(), "u1"); err != nil {
		t.Fatal(err)
	}
	st := p.List()[0]
	cs := st["checkin"].(*CheckinStatus)
	if !cs.OK || cs.Credits != 4000 {
		t.Fatalf("checkin status = %+v, want ok with 4000 this-claim credits", cs)
	}
	// 旧字段保持 main 语义：credits 不是历史领取额累加，Stats 的 credits 仍是健康数。
	if got := st["credits"]; got != int64(0) {
		t.Fatalf("legacy credits field = %v, want int64(0)", got)
	}
	if _, healthy, _, _, credits := p.Stats(); healthy != 1 || credits != 1 {
		t.Fatalf("stats healthy=%d credits=%d, want 1/1 (legacy health count)", healthy, credits)
	}
}

func TestCheckinDoesNotInferCreditsFromConfirmedCampaignTitle(t *testing.T) {
	// 上游对已确认活动只回文案和 title；其中的 4000 是历史奖励说明，不是本次到账。
	client := checkinClientFunc(func(ctx context.Context, cred upstream.SignCredential) (upstream.CheckinResult, error) {
		return upstream.CheckinResult{
			OK:      true,
			Message: "新用户注册送 4000 积分: 已领取",
			Campaigns: []upstream.CreditClaimResult{{
				CampaignID: 4, Title: "新用户注册送 4000 积分", OK: true, Status: "CONFIRMED", Message: "已领取",
			}},
		}, nil
	})
	a := auth.New("u1", "user", "domain", "token", "ak", "sk", time.Now().Add(2*time.Hour).Format(time.RFC3339), "", "")
	p, err := New([]*auth.Auth{a}, Config{ErrThreshold: 1, CheckinClient: client}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Checkin(context.Background(), "u1"); err != nil {
		t.Fatal(err)
	}
	st := p.List()[0]
	cs := st["checkin"].(*CheckinStatus)
	if cs.Credits != 0 {
		t.Fatalf("checkin credits = %v, want 0 for an already-confirmed campaign", cs.Credits)
	}
	if got := st["credits"]; got != int64(0) {
		t.Fatalf("legacy credits field = %v, want int64(0): title must not become a grant", got)
	}
}

func TestListDistinguishesUnknownZeroAndStaleCredits(t *testing.T) {
	a := auth.New("u1", "user", "domain", "token", "ak", "sk", time.Now().Add(2*time.Hour).Format(time.RFC3339), "", "")
	p, err := New([]*auth.Auth{a}, Config{ErrThreshold: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	st := p.List()[0]
	if st["credits_total"] != nil || st["credits_used"] != nil || st["credits_remain"] != nil {
		t.Fatalf("no snapshot must be null/unknown: %+v", st)
	}
	if st["credits"] != int64(0) {
		t.Fatalf("legacy credits field = %v, want int64(0)", st["credits"])
	}

	// 上游真实零余额是 measured zero，不是未知。
	p.accounts[0].mu.Lock()
	p.accounts[0].creditsStat = &upstream.CreditStat{FetchedAt: time.Now().Unix()}
	p.accounts[0].mu.Unlock()
	st = p.List()[0]
	if st["credits_total"] != 0.0 || st["credits_used"] != 0.0 || st["credits_remain"] != 0.0 {
		t.Fatalf("measured zero snapshot rendered as %+v", st)
	}
	if st["credits_stale"] != false {
		t.Fatalf("fresh zero snapshot marked stale: %+v", st)
	}

	// 后续抓取失败保留上一份成功快照，并明确标记 stale/error。
	p.accounts[0].mu.Lock()
	p.accounts[0].creditsErr = "upstream timeout"
	p.accounts[0].mu.Unlock()
	st = p.List()[0]
	if st["credits_total"] != 0.0 || st["credits_remain"] != 0.0 {
		t.Fatalf("fetch error dropped last good balance: %+v", st)
	}
	if st["credits_stale"] != true || st["credits_err"] == "" {
		t.Fatalf("fetch error not disclosed as stale: %+v", st)
	}
}

func TestConcurrentStateWritesSerialize(t *testing.T) {
	state := filepath.Join(t.TempDir(), "pool.json")
	a := auth.New("u1", "user", "domain", "token", "ak", "sk", time.Now().Add(2*time.Hour).Format(time.RFC3339), "", "")
	p, err := New([]*auth.Auth{a}, Config{ErrThreshold: 1}, state)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.AddUsage("u1", 1, 1, 0, true)
		}()
	}
	for i := 0; i < 8; i++ {
		name := fmt.Sprintf("u%d", i+2)
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			p.AddAccount(auth.New(name, name, "domain", "token", "ak", "sk", time.Now().Add(2*time.Hour).Format(time.RFC3339), "", ""))
		}(name)
	}
	wg.Wait()
	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(raw) {
		t.Fatalf("corrupted state file after concurrent writes: %s", raw)
	}
	if got := len(p.List()); got != 9 {
		t.Fatalf("accounts = %d, want 9", got)
	}
}
