// Package pool 管理 CodeArts 账号池：token 校验/自动刷新、冷却、禁用与轮转。
package pool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"sync"
	"time"

	"codearts2api/internal/auth"
	"codearts2api/internal/upstream"
)

// CoolKind 冷却原因。
type CoolKind int

const (
	CoolSoft CoolKind = iota
	CoolErr
	CoolPlan
)

// Account 一个上游账号。
type Account struct {
	Name         string `json:"name"`
	UID          string `json:"uid"`
	UserName     string `json:"user_name"`
	DefaultModel string `json:"default_model"`

	Auth   *auth.Auth       `json:"-"`
	Client *upstream.Client `json:"-"`

	mu        sync.Mutex
	refreshMu sync.Mutex
	checkinMu sync.Mutex
	checkin   *CheckinStatus
	// 以下计数全部来自上游 usage，不做本地估算。
	tokPrompt     int64 // prompt_tokens 累计
	tokCompletion int64 // completion_tokens 累计
	tokCached     int64 // cached_tokens 累计
	calls         int64 // 成功调用次数
	// creditsStat 是上游 statistics/plugin 的积分快照（内存态，不持久化）。
	creditsStat       *upstream.CreditStat
	creditsErr        string
	lastValidated     time.Time
	errCount          int
	coolUntil         time.Time
	coolKind          CoolKind
	disabled          bool
	manualDisabled    bool
	disabledReason    string
	lastErr           string
	activeConcurrent  int       // 当前活跃并发请求数
	maxConcurrent     int       // 最大允许并发数
	keepaliveLastPing time.Time // 最后保活心跳时间
}

// KeepaliveClient 允许注入保活探测客户端（默认使用账号 Client）。
type KeepaliveClient interface {
	CreditStatistics(context.Context, upstream.SignCredential) (*upstream.CreditStat, map[string]any, error)
}

// Config 池配置。
type Config struct {
	ErrThreshold    int
	ErrCooldown     time.Duration
	SoftCooldown    time.Duration
	RefreshSkew     time.Duration        // token 到期前多久自动刷新
	UpstreamTimeout time.Duration        // 上游请求超时（默认 120s）
	MaxConcurrent   int                  // 单账号最大并发数（默认 1）
	KeepaliveWindow time.Duration        // 保活心跳窗口，超过此时间无活动则发送心跳
	LoginConfig     upstream.LoginConfig // OAuth/refresh 端点；零值使用生产默认
	CheckinClient   CheckinClient        // 可选活动客户端；nil 使用账号 Client
	KeepaliveClient KeepaliveClient      // 可选保活客户端；nil 使用账号 Client
}

// Pool 账号池。
type Pool struct {
	cfg        Config
	state      string
	mu         sync.Mutex
	accounts   []*Account
	pickCursor int
}

// AuthSnapshot 线程安全地返回账号 Auth 指针。
func (a *Account) AuthSnapshot() *auth.Auth {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Auth
}

// UserNameSnapshot 线程安全地返回账号昵称。
func (a *Account) UserNameSnapshot() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.UserName
}

// New 构建池。
func New(auths []*auth.Auth, cfg Config, stateFile string) (*Pool, error) {
	if cfg.ErrThreshold <= 0 {
		cfg.ErrThreshold = 3
	}
	if cfg.ErrCooldown <= 0 {
		cfg.ErrCooldown = 10 * time.Minute
	}
	if cfg.SoftCooldown <= 0 {
		cfg.SoftCooldown = 60 * time.Second
	}
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = 30 * time.Minute
	}
	if cfg.UpstreamTimeout <= 0 {
		cfg.UpstreamTimeout = 120 * time.Second
	}
	if cfg.MaxConcurrent <= 0 {
		// 上游单账号最多 3 个并发会话（TM.00001041），但会话槽位释放慢，
		// 串行（1）最稳，避免撞限。可按多账号情况调高。
		cfg.MaxConcurrent = 1
	}
	if cfg.KeepaliveWindow <= 0 {
		cfg.KeepaliveWindow = 10 * time.Minute // 10 分钟无活动则保活
	}
	if cfg.LoginConfig.ClientID == "" {
		cfg.LoginConfig = upstream.DefaultLoginConfig()
	}
	p := &Pool{cfg: cfg, state: stateFile}
	for _, a := range auths {
		uid := a.UserIDSnapshot()
		uname := a.UserName
		acct := &Account{
			Name:              uid,
			UID:               uid,
			UserName:          uname,
			Auth:              a,
			Client:            upstream.New(cfg.UpstreamTimeout),
			maxConcurrent:     cfg.MaxConcurrent,
			keepaliveLastPing: time.Now(),
		}
		p.accounts = append(p.accounts, acct)
	}
	p.loadState()
	return p, nil
}

// Accounts 返回全部账号快照切片（避免与同步/增删共享底层数组）。
func (p *Pool) Accounts() []*Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*Account, len(p.accounts))
	copy(out, p.accounts)
	return out
}

// Get 按名字取账号。
func (p *Pool) Get(name string) *Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name == name {
			return a
		}
	}
	return nil
}

// AddAccount 动态添加账号（WebUI 登录成功后调用）。
func (p *Pool) AddAccount(a *auth.Auth) *Account {
	uid := a.UserIDSnapshot()
	acct := &Account{
		Name:              uid,
		UID:               uid,
		UserName:          a.UserName,
		Auth:              a,
		Client:            upstream.New(p.cfg.UpstreamTimeout),
		maxConcurrent:     p.cfg.MaxConcurrent,
		keepaliveLastPing: time.Now(),
	}
	p.mu.Lock()
	for i, existing := range p.accounts {
		if existing.Name == acct.Name {
			existing.mu.Lock()
			existing.Auth = a
			existing.UserName = a.UserName
			existing.maxConcurrent = p.cfg.MaxConcurrent
			existing.lastValidated = time.Time{}
			existing.disabled = false
			existing.manualDisabled = false
			existing.disabledReason = ""
			existing.lastErr = ""
			existing.mu.Unlock()
			// 状态文件写入与账号增删共用 p.mu，避免并发 rename 同一个 .tmp。
			p.saveStateLocked()
			p.mu.Unlock()
			return existing
		}
		p.accounts[i] = existing
	}
	p.accounts = append(p.accounts, acct)
	p.saveStateLocked()
	p.mu.Unlock()
	log.Printf("pool account added name=%s uid=%s", acct.Name, uid)
	return acct
}

// List 状态快照（脱敏；字段对齐 WorkBuddy 面板）。
func (p *Pool) List() []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]map[string]any, 0, len(p.accounts))
	now := time.Now()
	for _, a := range p.accounts {
		a.mu.Lock()
		cooling := !a.disabled && now.Before(a.coolUntil)
		until := ""
		if cooling {
			until = a.coolUntil.Format(time.RFC3339)
		}
		reason := a.disabledReason
		if reason == "" {
			reason = a.lastErr
		}
		var checkinCopy *CheckinStatus
		if a.checkin != nil {
			cp := *a.checkin
			checkinCopy = &cp
		}
		authz := a.Auth
		var tokenRemaining, expiresAt string
		if authz != nil {
			tokenRemaining = authz.Remaining().Round(time.Minute).String()
			expiresAt = authz.ExpiresAt().Format(time.RFC3339)
		}
		out = append(out, map[string]any{
			"name":               a.Name,
			"uid":                a.UID,
			"nickname":           a.UserName,
			"user_name":          a.UserName,
			"default_model":      a.DefaultModel,
			"credits":            int64(0), // 保留旧字段；累计领取额不再作为余额
			"credits_total":      creditTotal(a.creditsStat),
			"credits_used":       creditUsed(a.creditsStat),
			"credits_remain":     creditRemain(a.creditsStat),
			"credits_expiring":   creditExpiring(a.creditsStat),
			"credits_breakdown":  creditBreakdown(a.creditsStat),
			"credits_fetched_at": creditFetchedAt(a.creditsStat),
			"credits_err":        a.creditsErr,
			"credits_stale":      a.creditsStat != nil && a.creditsErr != "",
			"tokens_prompt":      a.tokPrompt,
			"tokens_completion":  a.tokCompletion,
			"tokens_cached":      a.tokCached,
			"calls":              a.calls,
			"checkin":            checkinCopy,
			"disabled":           a.disabled,
			"manual_disabled":    a.manualDisabled,
			"cooling":            cooling,
			"until":              until,
			"err_count":          a.errCount,
			"reason":             reason,
			"last_error":         a.lastErr,
			"active_concurrent":  a.activeConcurrent,
			"max_concurrent":     a.maxConcurrent,
			"token_remaining":    tokenRemaining,
			"expires_at":         expiresAt,
		})
		a.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["uid"].(string) < out[j]["uid"].(string) })
	return out
}

// CreditTTL 控制积分快照的缓存时长：面板刷新走缓存，避免每次开页都打上游。
const CreditTTL = 45 * time.Second

// RefreshCredits 拉取单个账号的积分余额（上游 statistics/plugin）。
// 快照只保存在内存；失败时保留上一份成功快照并记录错误。
func (p *Pool) RefreshCredits(ctx context.Context, name string) *upstream.CreditStat {
	a := p.Get(name)
	if a == nil {
		return nil
	}
	// Auth/Client 的替换都在 a.mu 下进行；先取快照，再在池锁外访问上游。
	a.mu.Lock()
	client, authz := a.Client, a.Auth
	a.mu.Unlock()
	if client == nil || authz == nil {
		return nil
	}
	token, ak, sk := authz.Credentials()
	st, _, err := client.CreditStatistics(ctx, upstream.SignCredential{
		SecurityToken: token, AccessKeyID: ak, SecretAccessKey: sk,
	})
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == nil && st == nil {
		err = fmt.Errorf("upstream returned empty credit snapshot")
	}
	if err != nil {
		a.creditsErr = truncateErr(err)
		return a.creditsStat
	}
	a.creditsErr = ""
	a.creditsStat = st
	return st
}

// RefreshCreditsStale 并发刷新所有过期快照（TTL 内直接复用）。
func (p *Pool) RefreshCreditsStale(ctx context.Context) {
	p.refreshCredits(ctx, false)
}

// RefreshCreditsAll 强制刷新所有启用账号的快照，忽略 TTL（面板「刷新余额」）。
func (p *Pool) RefreshCreditsAll(ctx context.Context) {
	p.refreshCredits(ctx, true)
}

func (p *Pool) refreshCredits(ctx context.Context, force bool) {
	var wg sync.WaitGroup
	for _, a := range p.Accounts() {
		a.mu.Lock()
		st := a.creditsStat
		enabled := !a.disabled
		name := a.Name
		a.mu.Unlock()
		fresh := st != nil && time.Since(time.Unix(st.FetchedAt, 0)) < CreditTTL
		if !enabled || (fresh && !force) {
			continue
		}
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			p.RefreshCredits(c, name)
		}(name)
	}
	wg.Wait()
}

func creditTotal(st *upstream.CreditStat) any {
	if st == nil {
		return nil
	}
	return st.Total
}

func creditUsed(st *upstream.CreditStat) any {
	if st == nil {
		return nil
	}
	return st.Used
}

func creditRemain(st *upstream.CreditStat) any {
	if st == nil {
		return nil
	}
	return st.Remain
}

func creditExpiring(st *upstream.CreditStat) any {
	if st == nil {
		return nil
	}
	return st.Expiring
}

func creditFetchedAt(st *upstream.CreditStat) any {
	if st == nil {
		return nil
	}
	return st.FetchedAt
}

func creditBreakdown(st *upstream.CreditStat) any {
	if st == nil {
		return nil
	}
	return map[string]any{
		"basic":      map[string]any{"total": st.Basic.Total, "used": st.Basic.Used, "remain": st.Basic.Remain},
		"bonus":      map[string]any{"total": st.Bonus.Total, "used": st.Bonus.Used, "remain": st.Bonus.Remain},
		"on_demand":  map[string]any{"total": st.OnDemand.Total, "used": st.OnDemand.Used, "remain": st.OnDemand.Remain},
		"expires_at": st.ExpiresAt,
	}
}

func truncateErr(err error) string {
	msg := err.Error()
	if len(msg) > 160 {
		return msg[:160]
	}
	return msg
}

// AddUsage 累加一次成功调用的真实 token 用量（来源：上游响应 usage，不估算）。
// usageKnown=false 时只记录成功次数，绝不把缺失 usage 写成 0 令牌。
func (p *Pool) AddUsage(name string, prompt, completion, cached int, usageKnown bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name == name || a.UID == name {
			a.mu.Lock()
			if usageKnown {
				a.tokPrompt += int64(prompt)
				a.tokCompletion += int64(completion)
				a.tokCached += int64(cached)
			}
			a.calls++
			a.mu.Unlock()
			p.saveStateLocked()
			return
		}
	}
}

// Stats 汇总。
func (p *Pool) Stats() (total, healthy, disabled, cooling int, credits int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for _, a := range p.accounts {
		total++
		a.mu.Lock()
		if a.disabled {
			disabled++
		} else if now.Before(a.coolUntil) {
			cooling++
		} else {
			healthy++
		}
		a.mu.Unlock()
	}
	credits = int64(healthy) // 面板「积分合计」位复用为健康数（保持 main 兼容）
	return
}

// Enable 解禁账号。
func (p *Pool) Enable(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name == name || a.UID == name {
			a.mu.Lock()
			a.disabled = false
			a.manualDisabled = false
			a.disabledReason = ""
			a.lastErr = ""
			a.mu.Unlock()
			p.saveStateLocked()
			return true
		}
	}
	return false
}

// DisableManual 手动禁用账号，自动续期不会覆盖该状态。
func (p *Pool) DisableManual(name, reason string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name == name || a.UID == name {
			a.mu.Lock()
			a.disabled = true
			a.manualDisabled = true
			a.disabledReason = reason
			a.lastErr = reason
			a.mu.Unlock()
			log.Printf("pool manual disable account=%s reason=%s", a.Name, reason)
			p.saveStateLocked()
			return true
		}
	}
	return false
}

// ClearCooldown 清冷却及错误计数。
func (p *Pool) ClearCooldown(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name == name || a.UID == name {
			a.mu.Lock()
			a.coolUntil = time.Time{}
			a.coolKind = CoolSoft
			a.errCount = 0
			a.lastErr = ""
			a.mu.Unlock()
			p.saveStateLocked()
			return true
		}
	}
	return false
}

// ClearAllCooldowns 清理所有当前处于冷却或有错误计数的账号，返回清理数量。
func (p *Pool) ClearAllCooldowns() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	cleared := 0
	for _, a := range p.accounts {
		a.mu.Lock()
		had := !a.coolUntil.IsZero() || a.errCount > 0 || a.coolKind != CoolSoft
		if had {
			a.coolUntil = time.Time{}
			a.coolKind = CoolSoft
			a.errCount = 0
			if !a.disabled {
				a.lastErr = ""
			}
			cleared++
		}
		a.mu.Unlock()
	}
	if cleared > 0 {
		p.saveStateLocked()
	}
	return cleared
}

// Remove 从池中移除指定账号。
func (p *Pool) Remove(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, a := range p.accounts {
		if a.Name == name || a.UID == name {
			p.accounts = append(p.accounts[:i], p.accounts[i+1:]...)
			if p.pickCursor >= len(p.accounts) {
				p.pickCursor = 0
			}
			p.saveStateLocked()
			log.Printf("pool account removed name=%s", a.Name)
			return true
		}
	}
	return false
}

// SyncToDir 用磁盘 auths 全量对齐。
func (p *Pool) SyncToDir(auths []*auth.Auth) {
	p.mu.Lock()
	defer p.mu.Unlock()
	byUID := map[string]*Account{}
	for _, a := range p.accounts {
		byUID[a.UID] = a
	}
	next := make([]*Account, 0, len(auths))
	for _, a := range auths {
		uid := a.UserIDSnapshot()
		if existing, ok := byUID[uid]; ok {
			existing.mu.Lock()
			existing.Auth = a
			existing.UserName = a.UserName
			existing.maxConcurrent = p.cfg.MaxConcurrent
			existing.mu.Unlock()
			next = append(next, existing)
			delete(byUID, uid)
		} else {
			next = append(next, &Account{
				Name:              uid,
				UID:               uid,
				UserName:          a.UserName,
				Auth:              a,
				Client:            upstream.New(p.cfg.UpstreamTimeout),
				maxConcurrent:     p.cfg.MaxConcurrent,
				keepaliveLastPing: time.Now(),
			})
		}
	}
	p.accounts = next
	if len(p.accounts) == 0 || p.pickCursor >= len(p.accounts) {
		p.pickCursor = 0
	}
	p.saveStateLocked()
}

// PickExcluding 挑一个健康账号（按并发利用率与游标均衡轮转）。
func (p *Pool) PickExcluding(tried map[string]bool) *Account {
	return p.PickWhere(tried, nil)
}

// PickWhere 挑一个满足 match 的健康账号（按并发利用率升序与游标轮转）。
// match 在 p.mu 持锁期间执行，不得回调任何 Pool 方法以免自锁死锁。
func (p *Pool) PickWhere(tried map[string]bool, match func(*Account) bool) *Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.accounts)
	if n == 0 {
		return nil
	}
	now := time.Now()
	bestIdx := -1
	bestRatio := 0
	var bestAcct *Account
	for off := 0; off < n; off++ {
		idx := (p.pickCursor + off) % n
		a := p.accounts[idx]
		if tried != nil && (tried[a.Name] || tried[a.UID]) {
			continue
		}
		a.mu.Lock()
		healthy := !a.disabled && now.After(a.coolUntil)
		active := a.activeConcurrent
		maxC := a.maxConcurrent
		a.mu.Unlock()
		if !healthy {
			continue
		}
		if match != nil && !match(a) {
			continue
		}
		if maxC <= 0 {
			maxC = 1
		}
		ratio := (active * 1000) / maxC
		if bestAcct == nil || ratio < bestRatio {
			bestAcct = a
			bestRatio = ratio
			bestIdx = idx
			if ratio == 0 {
				break
			}
		}
	}
	if bestAcct != nil {
		p.pickCursor = (bestIdx + 1) % n
	}
	return bestAcct
}

// AcquireAlternateLock 原子地挑选一个未尝试过、满足可选过滤条件、健康且本地并发槽位空闲的账号，
// 并按并发利用率与游标轮转，在返回前占住该槽位。tried 同时按账号名和 UID 过滤。
// match 回调在 p.mu 持锁期间执行，不得调用任何 Pool 方法以免死锁。
func (p *Pool) AcquireAlternateLock(tried map[string]bool, match ...func(*Account) bool) *Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.accounts)
	if n == 0 {
		return nil
	}
	now := time.Now()
	bestIdx := -1
	bestRatio := 0
	var bestAcct *Account
	for off := 0; off < n; off++ {
		idx := (p.pickCursor + off) % n
		a := p.accounts[idx]
		if tried != nil && (tried[a.Name] || tried[a.UID]) {
			continue
		}
		a.mu.Lock()
		active := a.activeConcurrent
		maxC := a.maxConcurrent
		ok := !a.disabled && now.After(a.coolUntil) && active < maxC
		a.mu.Unlock()
		if !ok {
			continue
		}
		matched := true
		for _, fn := range match {
			if fn != nil && !fn(a) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		if maxC <= 0 {
			maxC = 1
		}
		ratio := (active * 1000) / maxC
		if bestAcct == nil || ratio < bestRatio {
			bestAcct = a
			bestRatio = ratio
			bestIdx = idx
			if ratio == 0 {
				break
			}
		}
	}
	if bestAcct == nil {
		return nil
	}
	bestAcct.mu.Lock()
	if bestAcct.disabled || !now.After(bestAcct.coolUntil) || bestAcct.activeConcurrent >= bestAcct.maxConcurrent {
		bestAcct.mu.Unlock()
		return nil
	}
	bestAcct.activeConcurrent++
	bestAcct.mu.Unlock()
	p.pickCursor = (bestIdx + 1) % n
	return bestAcct
}

// Validate 校验并（必要时）自动刷新 token。带 5 分钟缓存。
func (p *Pool) Validate(a *Account) (bool, error) {
	return p.ValidateContext(context.Background(), a)
}

// ValidateContext 校验并在必要时刷新 token，支持调用方 context 取消。
func (p *Pool) ValidateContext(ctx context.Context, a *Account) (bool, error) {
	a.mu.Lock()
	if a.disabled {
		a.mu.Unlock()
		return false, nil
	}
	if time.Since(a.lastValidated) < 5*time.Minute {
		a.mu.Unlock()
		return true, nil
	}
	a.mu.Unlock()

	authz := a.AuthSnapshot()
	if authz == nil {
		p.Disable(a.Name, "missing auth credentials")
		return false, nil
	}
	if authz.Expired() && authz.Refresh() == "" {
		p.Disable(a.Name, "token expired; re-login required")
		return false, nil
	}
	if authz.ExpiringSoon(p.cfg.RefreshSkew) || authz.Expired() {
		if authz.Refresh() == "" {
			// 没有 refresh_token（华为云 ticket 通道不返回），不立即 disable，
			// 未过期时只打告警；到期后由上面的分支明确标记为需重新登录。
			log.Printf("pool token account=%s expiring soon (remaining=%s) but no refresh_token, re-login required",
				a.Name, authz.Remaining().Round(time.Minute))
			a.mu.Lock()
			a.lastValidated = time.Now()
			a.mu.Unlock()
			return true, nil
		}
		if err := p.refreshAccountToken(ctx, a, true, p.cfg.RefreshSkew); err != nil {
			var expired *upstream.RefreshTokenExpiredError
			if errors.As(err, &expired) {
				p.Disable(a.Name, "refresh_token expired; re-login required")
				return false, nil
			}
			// 网络/5xx 属于可重试错误：保持账号可调度，由后续
			// watchdog tick 重试，不得把短暂故障固化为永久禁用。
			return false, err
		}
	}
	a.mu.Lock()
	a.lastValidated = time.Now()
	a.mu.Unlock()
	return true, nil
}

// Cooldown 冷却账号。
func (p *Pool) Cooldown(name string, kind CoolKind, dur time.Duration, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name != name {
			continue
		}
		a.mu.Lock()
		a.coolUntil = time.Now().Add(dur)
		a.coolKind = kind
		a.lastErr = reason
		a.mu.Unlock()
		log.Printf("pool cooldown account=%s kind=%d dur=%s reason=%s", name, kind, dur, reason)
	}
	p.saveStateLocked()
}

// NoteError 累计错误。
func (p *Pool) NoteError(name string, threshold int, cooldown time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name != name {
			continue
		}
		a.mu.Lock()
		a.errCount++
		if a.errCount >= threshold {
			a.coolUntil = time.Now().Add(cooldown)
			a.coolKind = CoolErr
			a.lastErr = "consecutive errors"
		}
		a.mu.Unlock()
	}
	p.saveStateLocked()
}

// NoteSuccess 清零错误计数。
func (p *Pool) NoteSuccess(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name == name {
			a.mu.Lock()
			a.errCount = 0
			a.mu.Unlock()
		}
	}
}

// Disable 禁用账号。
func (p *Pool) Disable(name, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name == name {
			a.mu.Lock()
			a.disabled = true
			a.disabledReason = reason
			a.lastErr = reason
			a.mu.Unlock()
			log.Printf("pool disable account=%s reason=%s", name, reason)
		}
	}
	p.saveStateLocked()
}

// Healthy 查询账号可用。
// Busy 报告账号当前是否有活跃请求占用并发槽位（供探测等后台任务让位）。
func (p *Pool) Busy(name string) bool {
	p.mu.Lock()
	var target *Account
	for _, a := range p.accounts {
		if a.Name == name {
			target = a
			break
		}
	}
	p.mu.Unlock()
	if target == nil {
		return false
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	return target.activeConcurrent > 0
}

func (p *Pool) Healthy(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name == name {
			a.mu.Lock()
			h := !a.disabled && time.Now().After(a.coolUntil)
			a.mu.Unlock()
			return h
		}
	}
	return false
}

// Enabled 报告账号是否启用；冷却期间仍需续期。
func (p *Pool) Enabled(name string) bool {
	a := p.Get(name)
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.disabled
}

// AcquireLock 尝试获取账号的并发请求锁。返回 true 表示成功，false 表示已达上限。
func (p *Pool) AcquireLock(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name != name {
			continue
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.activeConcurrent >= a.maxConcurrent {
			log.Printf("pool concurrent limit reached account=%s current=%d max=%d",
				name, a.activeConcurrent, a.maxConcurrent)
			return false
		}
		a.activeConcurrent++
		return true
	}
	return false
}

// ReleaseLock 释放账号的并发请求锁，并唤醒等待槽位的请求。
func (p *Pool) ReleaseLock(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name == name {
			a.mu.Lock()
			if a.activeConcurrent > 0 {
				a.activeConcurrent--
			}
			a.mu.Unlock()
			break
		}
	}
	// 唤醒等待槽位的 AcquireLockWait（轮询方式无需 broadcast，此处保留语义占位）。
}

// AcquireLockWait 阻塞等待账号并发槽位，超时返回 false。
func (p *Pool) AcquireLockWait(name string, timeout time.Duration) bool {
	return p.AcquireLockWaitCtx(context.Background(), name, timeout)
}

// AcquireLockWaitCtx 阻塞等待账号并发槽位，支持 context 取消与超时控制。
// timeout=0 时等价于非阻塞 AcquireLock。
func (p *Pool) AcquireLockWaitCtx(ctx context.Context, name string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		p.mu.Lock()
		acquired := false
		for _, a := range p.accounts {
			if a.Name != name {
				continue
			}
			a.mu.Lock()
			if a.activeConcurrent < a.maxConcurrent {
				a.activeConcurrent++
				acquired = true
			}
			a.mu.Unlock()
			break
		}
		p.mu.Unlock()
		if acquired {
			return true
		}
		if timeout <= 0 || time.Now().After(deadline) {
			return false
		}
		timer := time.NewTimer(100 * time.Millisecond)
		if ctx != nil {
			select {
			case <-ctx.Done():
				timer.Stop()
				return false
			case <-timer.C:
			}
		} else {
			<-timer.C
		}
	}
}

// NeedKeepalive 检查账号是否需要保活心跳。
func (p *Pool) NeedKeepalive(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name != name {
			continue
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		// 超过 KeepaliveWindow 无活动则需保活
		return time.Since(a.keepaliveLastPing) > p.cfg.KeepaliveWindow
	}
	return false
}

// PingKeepalive 更新账号的保活心跳时间。
func (p *Pool) PingKeepalive(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name == name {
			a.mu.Lock()
			a.keepaliveLastPing = time.Now()
			a.mu.Unlock()
			break
		}
	}
}

// CheckAndRefreshTokenWithin 在剩余有效期低于 skew 时主动刷新 token。
func (p *Pool) CheckAndRefreshTokenWithin(name string, skew time.Duration) error {
	return p.CheckAndRefreshTokenWithinContext(context.Background(), name, skew)
}

// CheckAndRefreshTokenWithinContext 在剩余有效期低于 skew 时主动刷新 token，支持 context 控制。
func (p *Pool) CheckAndRefreshTokenWithinContext(ctx context.Context, name string, skew time.Duration) error {
	if skew <= 0 {
		skew = time.Hour
	}
	acct := p.Get(name)
	if acct == nil {
		return fmt.Errorf("account not found: %s", name)
	}

	authz := acct.AuthSnapshot()
	if authz == nil {
		return fmt.Errorf("missing auth credentials: %s", name)
	}
	remaining := authz.Remaining()
	hasRefresh := authz.Refresh() != ""

	if remaining > skew {
		return nil
	}
	if !hasRefresh {
		// ticket 登录不返回 refresh_token，跳过无意义的周期刷新。
		return nil
	}
	log.Printf("pool proactive refresh account=%s remaining=%s skew=%s",
		name, remaining.Round(time.Minute), skew)
	return p.refreshAccountToken(ctx, acct, true, skew)
}

// CheckAndRefreshToken 检查 token 是否快过期并主动刷新（比 scheduler 更积极）。
func (p *Pool) CheckAndRefreshToken(name string) error {
	return p.CheckAndRefreshTokenWithin(name, time.Hour)
}

// RefreshToken 手动刷新指定账号的 token。
func (p *Pool) RefreshToken(name string) error {
	return p.RefreshTokenContext(context.Background(), name)
}

// RefreshTokenContext 刷新指定账号的 token，支持 context 超时/取消。
func (p *Pool) RefreshTokenContext(ctx context.Context, name string) error {
	acct := p.Get(name)
	if acct == nil {
		return fmt.Errorf("account not found: %s", name)
	}
	return p.refreshAccountToken(ctx, acct, false, 0)
}

func (p *Pool) refreshAccountToken(ctx context.Context, acct *Account, onlyIfExpiring bool, skew time.Duration) error {
	acct.refreshMu.Lock()
	defer acct.refreshMu.Unlock()

	authz := acct.AuthSnapshot()
	if authz == nil {
		return fmt.Errorf("missing auth credentials")
	}
	if onlyIfExpiring && !authz.ExpiringSoon(skew) && !authz.Expired() {
		return nil
	}
	refreshToken := authz.Refresh()
	if refreshToken == "" {
		return fmt.Errorf("no refresh_token available")
	}
	dpopPrivateJWK := authz.DPoPPrivateJWK()
	if dpopPrivateJWK["d"] == "" {
		return fmt.Errorf("no DPoP private key available; re-login required")
	}
	loginCfg := p.cfg.LoginConfig
	if cid := authz.ClientIDOr(""); cid != "" {
		loginCfg.ClientID = cid
	}
	acct.mu.Lock()
	client := acct.Client
	acct.mu.Unlock()
	if client == nil {
		client = upstream.New(p.cfg.UpstreamTimeout)
	}

	resp, err := client.RefreshToken(ctx, loginCfg, refreshToken, authz.Verifier(), upstream.DPoPPrivateJWK(dpopPrivateJWK))
	if err != nil {
		return fmt.Errorf("refresh failed: %w", err)
	}

	if err := authz.UpdateCredentials(
		resp.Credentials.SecurityToken,
		resp.Credentials.AccessKeyID,
		resp.Credentials.SecretAccessKey,
		resp.Credentials.Expiration,
		resp.RefreshToken,
	); err != nil {
		return fmt.Errorf("save token: %w", err)
	}
	acct.mu.Lock()
	if !acct.manualDisabled {
		acct.disabled = false
		acct.disabledReason = ""
		acct.lastErr = ""
	}
	acct.lastValidated = time.Now()
	acct.mu.Unlock()
	log.Printf("pool token refreshed account=%s", acct.Name)
	return nil
}

// Keepalive 对长时间未活动的健康账号发送轻量级保活请求并刷新积分快照。
func (p *Pool) Keepalive(ctx context.Context, name string) error {
	a := p.Get(name)
	if a == nil {
		return fmt.Errorf("account not found: %s", name)
	}
	a.mu.Lock()
	disabled := a.disabled
	cooling := time.Now().Before(a.coolUntil)
	authz := a.Auth
	client := p.cfg.KeepaliveClient
	if client == nil {
		client = a.Client
	}
	a.mu.Unlock()
	if disabled {
		return fmt.Errorf("account disabled")
	}
	if cooling {
		return fmt.Errorf("account cooling")
	}
	if authz == nil || client == nil {
		return fmt.Errorf("account missing client/auth")
	}
	token, ak, sk := authz.Credentials()
	st, _, err := client.CreditStatistics(ctx, upstream.SignCredential{
		SecurityToken: token, AccessKeyID: ak, SecretAccessKey: sk,
	})
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		a.creditsErr = truncateErr(err)
		return err
	}
	if st != nil {
		a.creditsStat = st
	}
	a.creditsErr = ""
	a.keepaliveLastPing = time.Now()
	return nil
}

// RefreshAllTokens 批量刷新所有临期 token（用于 cron 或脚本）。
func (p *Pool) RefreshAllTokens() int {
	count := 0
	for _, acct := range p.Accounts() {
		if err := p.CheckAndRefreshToken(acct.Name); err == nil {
			count++
		}
	}
	return count
}

// Acquire 尝试获取账号并发 slot（返回 true 表示成功，调用方需随后 Release）。
func (p *Pool) Acquire(name string) bool {
	p.mu.Lock()
	var target *Account
	for _, a := range p.accounts {
		if a.Name == name {
			target = a
			break
		}
	}
	p.mu.Unlock()
	if target == nil {
		return false
	}
	target.mu.Lock()
	defer target.mu.Unlock()

	// 检查是否超过最大并发限制
	if target.activeConcurrent >= target.maxConcurrent {
		return false
	}
	// 检查是否正在冷却
	if !time.Now().After(target.coolUntil) {
		return false
	}
	// 增加活跃计数
	target.activeConcurrent++
	target.keepaliveLastPing = time.Now()
	return true
}

// Release 释放账号并发 slot。
func (p *Pool) Release(name string) {
	p.mu.Lock()
	var target *Account
	for _, a := range p.accounts {
		if a.Name == name {
			target = a
			break
		}
	}
	p.mu.Unlock()
	if target == nil {
		return
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	if target.activeConcurrent > 0 {
		target.activeConcurrent--
	}
}

// CheckKeepalive 检查是否需要保活心跳。
func (p *Pool) CheckKeepalive(name string) bool {
	p.mu.Lock()
	var target *Account
	for _, a := range p.accounts {
		if a.Name == name {
			target = a
			break
		}
	}
	p.mu.Unlock()
	if target == nil {
		return false
	}
	target.mu.Lock()
	defer target.mu.Unlock()

	// 如果超过保活窗口无活动，需要保活
	needsKeepalive := time.Since(target.keepaliveLastPing) > p.cfg.KeepaliveWindow
	if needsKeepalive {
		target.keepaliveLastPing = time.Now()
	}
	return needsKeepalive
}

// SetKeepalive 手动更新保活时间。
func (p *Pool) SetKeepalive(name string) {
	p.mu.Lock()
	var target *Account
	for _, a := range p.accounts {
		if a.Name == name {
			target = a
			break
		}
	}
	p.mu.Unlock()
	if target == nil {
		return
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	target.keepaliveLastPing = time.Now()
}

// GetConcurrentStats 获取账号并发统计信息。
func (p *Pool) GetConcurrentStats() []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()

	out := make([]map[string]any, 0, len(p.accounts))
	now := time.Now()
	for _, a := range p.accounts {
		a.mu.Lock()
		cooling := !a.disabled && now.Before(a.coolUntil)
		concurrent := a.activeConcurrent
		maxConc := a.maxConcurrent
		lastPing := a.keepaliveLastPing
		a.mu.Unlock()

		out = append(out, map[string]any{
			"name":              a.Name,
			"uid":               a.UID,
			"user_name":         a.UserName,
			"active_concurrent": concurrent,
			"max_concurrent":    maxConc,
			"utilization":       float64(concurrent) / float64(maxConc),
			"last_keepalive":    lastPing.Format(time.RFC3339),
			"cooling":           cooling,
			"disabled":          a.disabled,
		})
	}
	return out
}

// TryAcquire 尝试获取账号的并发槽位，成功返回 true 并增加计数。
func (p *Pool) TryAcquire(name string) bool {
	p.mu.Lock()
	var target *Account
	for _, a := range p.accounts {
		if a.Name == name {
			target = a
			break
		}
	}
	p.mu.Unlock()

	if target == nil {
		return false
	}

	target.mu.Lock()
	defer target.mu.Unlock()

	if target.disabled || time.Now().Before(target.coolUntil) {
		return false
	}

	if target.activeConcurrent >= target.maxConcurrent {
		log.Printf("pool concurrent limit reached account=%s active=%d max=%d",
			name, target.activeConcurrent, target.maxConcurrent)
		return false
	}

	target.activeConcurrent++
	target.keepaliveLastPing = time.Now()
	return true
}

// NeedsKeepalive 检查账号是否需要保活心跳。
func (p *Pool) NeedsKeepalive(name string) bool {
	p.mu.Lock()
	var target *Account
	for _, a := range p.accounts {
		if a.Name == name {
			target = a
			break
		}
	}
	p.mu.Unlock()

	if target == nil {
		return false
	}

	target.mu.Lock()
	defer target.mu.Unlock()

	// 超过窗口期无活动则需保活
	return time.Since(target.keepaliveLastPing) > p.cfg.KeepaliveWindow
}

// UpdateKeepalive 更新账号的最后保活时间。
func (p *Pool) UpdateKeepalive(name string) {
	p.mu.Lock()
	var target *Account
	for _, a := range p.accounts {
		if a.Name == name {
			target = a
			break
		}
	}
	p.mu.Unlock()

	if target != nil {
		target.mu.Lock()
		target.keepaliveLastPing = time.Now()
		target.mu.Unlock()
	}
}

// SetMaxConcurrent 设置账号的最大并发数。
func (p *Pool) SetMaxConcurrent(name string, max int) {
	p.mu.Lock()
	var target *Account
	for _, a := range p.accounts {
		if a.Name == name {
			target = a
			break
		}
	}
	p.mu.Unlock()

	if target != nil {
		target.mu.Lock()
		target.maxConcurrent = max
		target.mu.Unlock()
	}
}

func (p *Pool) loadState() {
	if p.state == "" {
		return
	}
	raw, err := os.ReadFile(p.state)
	if err != nil {
		return
	}
	var data []struct {
		Name           string    `json:"name"`
		ErrCount       int       `json:"err_count"`
		CoolUntil      time.Time `json:"cool_until"`
		Disabled       bool      `json:"disabled"`
		ManualDisabled bool      `json:"manual_disabled"`
		Reason         string    `json:"reason"`
		LastErr        string    `json:"last_error"`
		TokPrompt      int64     `json:"tokens_prompt"`
		TokCompletion  int64     `json:"tokens_completion"`
		TokCached      int64     `json:"tokens_cached"`
		Calls          int64     `json:"calls"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return
	}
	for _, a := range p.accounts {
		for _, s := range data {
			if s.Name == a.Name {
				a.mu.Lock()
				a.errCount = s.ErrCount
				a.coolUntil = s.CoolUntil
				a.disabled = s.Disabled
				a.manualDisabled = s.ManualDisabled
				a.disabledReason = s.Reason
				a.lastErr = s.LastErr
				a.tokPrompt = s.TokPrompt
				a.tokCompletion = s.TokCompletion
				a.tokCached = s.TokCached
				a.calls = s.Calls
				a.mu.Unlock()
			}
		}
	}
}

// saveStateLocked 序列化并原子替换状态文件；调用方必须持有 p.mu，
// 这样临时文件写入/rename 不会与账号增删或其他状态写入并发。
func (p *Pool) saveStateLocked() {
	if p.state == "" {
		return
	}
	type entry struct {
		Name           string    `json:"name"`
		ErrCount       int       `json:"err_count"`
		CoolUntil      time.Time `json:"cool_until"`
		Disabled       bool      `json:"disabled"`
		ManualDisabled bool      `json:"manual_disabled,omitempty"`
		Reason         string    `json:"reason"`
		LastErr        string    `json:"last_error"`
		TokPrompt      int64     `json:"tokens_prompt"`
		TokCompletion  int64     `json:"tokens_completion"`
		TokCached      int64     `json:"tokens_cached"`
		Calls          int64     `json:"calls"`
	}
	out := make([]entry, 0, len(p.accounts))
	for _, a := range p.accounts {
		a.mu.Lock()
		out = append(out, entry{
			Name:           a.Name,
			ErrCount:       a.errCount,
			CoolUntil:      a.coolUntil,
			Disabled:       a.disabled,
			ManualDisabled: a.manualDisabled,
			Reason:         a.disabledReason,
			LastErr:        a.lastErr,
			TokPrompt:      a.tokPrompt,
			TokCompletion:  a.tokCompletion,
			TokCached:      a.tokCached,
			Calls:          a.calls,
		})
		a.mu.Unlock()
	}
	raw, _ := json.MarshalIndent(out, "", "  ")
	tmp := p.state + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, p.state)
}
