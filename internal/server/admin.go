package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"codearts2api/internal/auth"
)

// adminOverview 面板总览。
func (h *Handler) adminOverview(w http.ResponseWriter, r *http.Request) {
	// 顺带刷新过期（>45s）的积分快照：面板一开就能看到上游真实余额。
	h.cfg.Pool.RefreshCreditsStale(r.Context())

	total, healthy, disabled, cooling, credits := h.cfg.Pool.Stats()
	models := h.modelList()
	ids := make([]map[string]any, 0, len(models))
	for _, m := range models {
		ids = append(ids, map[string]any{"id": m["id"]})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service": "codearts2api",
		"region":  "cn",
		"stats": map[string]any{
			"total":    total,
			"healthy":  healthy,
			"disabled": disabled,
			"cooling":  cooling,
			"credits":  credits,
		},
		"accounts": h.cfg.Pool.List(),
		"models":   ids,
		"schedule": map[string]any{
			"watch": h.cfg.WatchInfo,
		},
	})
}

type uidBody struct {
	UID     string `json:"uid"`
	Account string `json:"account"`
	Reason  string `json:"reason"`
}

func readUIDBody(r *http.Request) (uidBody, error) {
	var b uidBody
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return b, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return b, nil
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, err
	}
	if b.UID == "" {
		b.UID = b.Account
	}
	return b, nil
}

type actionResult struct {
	UID     string  `json:"uid"`
	OK      bool    `json:"ok"`
	Credits float64 `json:"credits,omitempty"`
	Message string  `json:"message,omitempty"`
}

// adminCredits 保留旧路由，校验/刷新登录态；不把它当作真实积分查询。
func (h *Handler) adminCredits(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "bad json: " + err.Error()})
		return
	}
	if body.UID != "" && h.cfg.Pool.Get(body.UID) == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "account not found"})
		return
	}
	targets := h.pickTargets(body.UID)
	results := make([]actionResult, 0, len(targets))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 5)
	for _, uid := range targets {
		uid := uid
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			acct := h.cfg.Pool.Get(uid)
			res := actionResult{UID: uid}
			if acct == nil {
				res.Message = "no account"
			} else if ok, err := h.cfg.Pool.ValidateContext(r.Context(), acct); err != nil {
				res.Message = err.Error()
			} else if !ok {
				res.Message = "token invalid"
			} else {
				res.OK = true
				res.Message = "ok"
			}
			mu.Lock()
			results = append(results, res)
			mu.Unlock()
		}()
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": allOK(results), "message": summaryMsg("刷新状态", results), "results": results,
	})
}

// adminCheckin 领取指定账号或全部启用账号的签到/新手活动积分（限流并发）。
func (h *Handler) adminCheckin(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "bad json: " + err.Error()})
		return
	}
	if body.UID != "" && h.cfg.Pool.Get(body.UID) == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "account not found"})
		return
	}
	targets := h.pickTargets(body.UID)
	results := make([]actionResult, len(targets))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 3)
	for i, uid := range targets {
		i, uid := i, uid
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-r.Context().Done():
				results[i] = actionResult{UID: uid, OK: false, Message: r.Context().Err().Error()}
				return
			}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
			result, cerr := h.cfg.Pool.Checkin(ctx, uid)
			cancel()
			res := actionResult{UID: uid, OK: result.OK, Credits: result.Credits, Message: result.Message}
			if cerr != nil {
				res.OK, res.Message = false, cerr.Error()
			}
			results[i] = res
		}()
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": allOK(results), "message": summaryMsg("签到/新手领取", results), "results": results,
	})
}

// adminKeepalive 刷新即将过期的 token 并发送轻量级会话保活。
func (h *Handler) adminKeepalive(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "bad json: " + err.Error()})
		return
	}
	if body.UID != "" && h.cfg.Pool.Get(body.UID) == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "account not found"})
		return
	}
	targets := h.pickTargets(body.UID)
	results := make([]actionResult, len(targets))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 5)
	for i, uid := range targets {
		i, uid := i, uid
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-r.Context().Done():
				results[i] = actionResult{UID: uid, OK: false, Message: r.Context().Err().Error()}
				return
			}
			defer func() { <-sem }()
			acct := h.cfg.Pool.Get(uid)
			res := actionResult{UID: uid}
			if acct == nil {
				res.Message = "no account"
				results[i] = res
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
			defer cancel()
			ok, verr := h.cfg.Pool.ValidateContext(ctx, acct)
			if verr != nil {
				res.Message = verr.Error()
			} else if !ok {
				res.Message = "token invalid"
			} else if kerr := h.cfg.Pool.Keepalive(ctx, uid); kerr != nil {
				res.Message = "validated; keepalive failed: " + kerr.Error()
			} else {
				res.OK = true
				res.Message = "refreshed/keepalive ok"
			}
			results[i] = res
		}()
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": allOK(results), "message": summaryMsg("保活", results), "results": results,
	})
}

func (h *Handler) adminReload(w http.ResponseWriter, r *http.Request) {
	if h.cfg.AuthDir == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "auth_dir 未配置"})
		return
	}
	auths, err := auth.LoadDir(h.cfg.AuthDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	h.cfg.Pool.SyncToDir(auths)
	invalidateDynamicModelsCache()
	total, healthy, _, _, _ := h.cfg.Pool.Stats()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "message": "已重载 auths", "loaded": len(auths), "total": total, "healthy": healthy,
	})
}

func (h *Handler) adminEnable(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil || body.UID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "uid required"})
		return
	}
	if !h.cfg.Pool.Enable(body.UID) {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "account not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已启用 " + body.UID})
}

func (h *Handler) adminDisable(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil || body.UID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "uid required"})
		return
	}
	reason := body.Reason
	if reason == "" {
		reason = "manual disable"
	}
	if !h.cfg.Pool.DisableManual(body.UID, reason) {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "account not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已禁用 " + body.UID})
}

func (h *Handler) adminClearCooldown(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "bad json: " + err.Error()})
		return
	}
	if body.UID == "" {
		cleared := h.cfg.Pool.ClearAllCooldowns()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"cleared": cleared,
			"message": "已清理 " + itoa(cleared) + " 个账号的冷却/错误计数",
		})
		return
	}
	if !h.cfg.Pool.ClearCooldown(body.UID) {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "account not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已清冷却 " + body.UID})
}

func (h *Handler) adminDeleteAccount(w http.ResponseWriter, r *http.Request) {
	body, err := readUIDBody(r)
	if err != nil || body.UID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "uid required"})
		return
	}
	acct := h.cfg.Pool.Get(body.UID)
	if acct == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "account not found"})
		return
	}
	authz := acct.AuthSnapshot()
	if authz != nil && h.cfg.AuthDir != "" {
		if p := authz.PathSnapshot(); p != "" {
			cleanDir := filepath.Clean(h.cfg.AuthDir)
			cleanPath := filepath.Clean(p)
			base := filepath.Base(cleanPath)
			if filepath.Dir(cleanPath) == cleanDir && strings.HasPrefix(base, "codearts-") && strings.HasSuffix(base, ".json") {
				if err := os.Remove(cleanPath); err != nil && !os.IsNotExist(err) {
					writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "message": "remove auth file failed: " + err.Error()})
					return
				}
			}
		}
	}
	h.cfg.Pool.Remove(body.UID)
	h.convMu.Lock()
	delete(h.chats, acct.Name)
	for convID, owner := range h.convAcct {
		if owner == acct.Name || owner == acct.UID {
			delete(h.convAcct, convID)
			delete(h.convUpdated, convID)
		}
	}
	h.convDirty = true
	h.convMu.Unlock()
	h.FlushConversationState()
	invalidateDynamicModelsCache()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已删除账号 " + acct.Name})
}

func (h *Handler) pickTargets(uid string) []string {
	if uid != "" {
		if h.cfg.Pool.Get(uid) == nil {
			return nil
		}
		return []string{uid}
	}
	out := make([]string, 0)
	for _, st := range h.cfg.Pool.List() {
		if disabled, _ := st["disabled"].(bool); disabled {
			continue
		}
		if u, ok := st["uid"].(string); ok && u != "" {
			out = append(out, u)
		}
	}
	return out
}

func allOK(results []actionResult) bool {
	if len(results) == 0 {
		return true
	}
	for _, r := range results {
		if !r.OK {
			return false
		}
	}
	return true
}

func summaryMsg(action string, results []actionResult) string {
	if len(results) == 0 {
		return action + ": 无目标账号"
	}
	ok, fail := 0, 0
	for _, r := range results {
		if r.OK {
			ok++
		} else {
			fail++
		}
	}
	if fail == 0 {
		return action + "完成: " + itoa(ok) + " 成功"
	}
	return action + "完成: " + itoa(ok) + " 成功 / " + itoa(fail) + " 失败"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// adminHistory 调用历史（最新在前）+ 最近若干条的聚合指标。
func (h *Handler) adminHistory(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	if h.hist == nil {
		writeJSON(w, http.StatusOK, map[string]any{"records": []CallRecord{}, "summary": map[string]any{}})
		return
	}
	records := h.hist.List(limit)
	writeJSON(w, http.StatusOK, map[string]any{
		"records": records,
		"summary": summarize(records),
	})
}

// adminCreditBalances 查询账号积分余额（真实上游数据）。?uid= 只刷一个，?refresh=1 强制刷新。
func (h *Handler) adminCreditBalances(w http.ResponseWriter, r *http.Request) {
	uid := r.URL.Query().Get("uid")
	force := r.URL.Query().Get("refresh") == "1"
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	if uid != "" {
		if force {
			h.cfg.Pool.RefreshCredits(ctx, uid)
		}
		for _, a := range h.cfg.Pool.List() {
			if a["uid"] == uid || a["name"] == uid {
				writeJSON(w, http.StatusOK, map[string]any{"account": a})
				return
			}
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "account not found"})
		return
	}
	if force {
		// 显式全局刷新必须绕过 CreditTTL；常规 overview 仍走 TTL 缓存。
		h.cfg.Pool.RefreshCreditsAll(ctx)
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": h.cfg.Pool.List()})
}
