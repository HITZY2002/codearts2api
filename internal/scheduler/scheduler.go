// Package scheduler 提供 token 自动续期和活动积分自动领取。
//
// 增强功能：
// - 主动保活：定期发送轻量级请求保持会话活跃
// - 更积极的刷新策略：token 剩余少于 1 小时即主动刷新
package scheduler

import (
	"context"
	"log"
	"sync"
	"time"

	"codearts2api/internal/pool"
)

// Config 调度器配置。
type Config struct {
	Pool              *pool.Pool
	Enabled           bool
	CreditsAutoClaim  bool          // 自动领取每日签到/新手积分，与 Token 模型福利独立
	PollInterval      time.Duration // 默认 30m
	RefreshSkew       time.Duration // 到期前多久刷新，默认 30m
	KeepaliveInterval time.Duration // 保活心跳间隔，默认 15m
}

// Scheduler 定时任务。
type Scheduler struct {
	cfg Config
}

// New 构造调度器。
func New(cfg Config) *Scheduler {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 30 * time.Minute
	}
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = 30 * time.Minute
	}
	if cfg.KeepaliveInterval <= 0 {
		cfg.KeepaliveInterval = 15 * time.Minute // 15 分钟保活一次
	}
	return &Scheduler{cfg: cfg}
}

// Run 启动定时循环。
func (s *Scheduler) Run(ctx context.Context) {
	if !s.cfg.Enabled {
		log.Printf("token watchdog disabled")
		return
	}
	log.Printf("token watchdog enabled: poll=%s refresh_skew=%s keepalive=%s",
		s.cfg.PollInterval, s.cfg.RefreshSkew, s.cfg.KeepaliveInterval)

	// 立即执行一次
	s.Tick(ctx)

	pollTicker := time.NewTicker(s.cfg.PollInterval)
	defer pollTicker.Stop()
	keepaliveTicker := time.NewTicker(s.cfg.KeepaliveInterval)
	defer keepaliveTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-pollTicker.C:
			s.Tick(ctx)
		case <-keepaliveTicker.C:
			s.KeepaliveTick(ctx)
		}
	}
}

// Tick 分两阶段执行：先校验与续期全部启用账号，再限流并发执行活动领取，避免慢签到阻塞后续账号续期。
func (s *Scheduler) Tick(ctx context.Context) {
	var checkinTargets []*pool.Account
	for _, acct := range s.cfg.Pool.Accounts() {
		if err := ctx.Err(); err != nil {
			return
		}
		if !s.cfg.Pool.Enabled(acct.Name) {
			continue
		}
		valCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		ok, _ := s.cfg.Pool.ValidateContext(valCtx, acct)
		cancel()
		if !ok {
			log.Printf("token account=%s invalid/disabled", acct.Name)
			continue
		}
		authz := acct.AuthSnapshot()
		if authz == nil {
			continue
		}
		remaining := authz.Remaining().Round(time.Minute)
		log.Printf("token account=%s ok remaining=%s", acct.Name, remaining)

		// ticket 登录不返回 refresh_token；这种账号跳过无意义的周期刷新。
		if authz.Refresh() != "" {
			refCtx, refCancel := context.WithTimeout(ctx, 30*time.Second)
			if err := s.cfg.Pool.CheckAndRefreshTokenWithinContext(refCtx, acct.Name, s.cfg.RefreshSkew); err != nil {
				log.Printf("proactive refresh failed account=%s err=%v", acct.Name, err)
			} else if remaining <= s.cfg.RefreshSkew {
				log.Printf("token refreshed account=%s new_remaining=%s", acct.Name,
					authz.Remaining().Round(time.Minute))
			}
			refCancel()
		}
		if s.cfg.CreditsAutoClaim {
			checkinTargets = append(checkinTargets, acct)
		}
	}

	if !s.cfg.CreditsAutoClaim || len(checkinTargets) == 0 {
		return
	}
	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup
	for _, acct := range checkinTargets {
		if err := ctx.Err(); err != nil {
			break
		}
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			claimCtx, cancel := context.WithTimeout(ctx, time.Minute)
			result, err := s.cfg.Pool.Checkin(claimCtx, name)
			cancel()
			if err != nil {
				log.Printf("credit checkin failed account=%s err=%v", name, err)
			} else {
				log.Printf("credit checkin account=%s ok=%t message=%s", name, result.OK, result.Message)
			}
		}(acct.Name)
	}
	wg.Wait()
}

// KeepaliveTick 对空闲且超窗的健康账号发送保活心跳。
func (s *Scheduler) KeepaliveTick(ctx context.Context) {
	for _, acct := range s.cfg.Pool.Accounts() {
		if err := ctx.Err(); err != nil {
			return
		}
		if !s.cfg.Pool.Enabled(acct.Name) || s.cfg.Pool.Busy(acct.Name) || !s.cfg.Pool.NeedKeepalive(acct.Name) {
			continue
		}
		kaCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if err := s.cfg.Pool.Keepalive(kaCtx, acct.Name); err != nil {
			log.Printf("keepalive account=%s err=%v", acct.Name, err)
		}
		cancel()
	}
}
