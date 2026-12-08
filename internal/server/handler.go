// Package server 暴露 OpenAI 兼容接口：/v1/chat/completions、/v1/models、/status、WebUI。
package server

import (
	"context"
	crand "crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"codearts2api/internal/auth"
	"codearts2api/internal/pool"
	"codearts2api/internal/upstream"
)

// Config handler 依赖。
type Config struct {
	Pool         *pool.Pool
	Upstream     *upstream.Client
	APIKey       string
	MaxRotate    int
	SoftCooldown time.Duration
	ErrThreshold int
	ErrCooldown  time.Duration
	// CodeArts 上游把并发会话/TPM 排队既可能返回 HTTP 400/429，
	// 也可能嵌在 HTTP 200 SSE 内。默认每 10s 重试一次、最多 30 次（约 5 分钟）。
	QueueRetryDelay  time.Duration
	QueueMaxAttempts int
	DefaultModel     string
	ConvStateFile    string
	WatchInfo        map[string]any
	AuthDir          string
	Listen           string
	// OAuthClient 短超时客户端，用于 WebUI 登录换取 token（可注入测试端点）。
	OAuthClient *upstream.Client
	// LoginConfig WebUI 登录配置（client_id 以官方客户端为准）。
	LoginConfig upstream.LoginConfig
	// OAuthCallbackHost 可选：覆盖授权链接回调 host（如 https://oneapi.example.com/codearts）。
	OAuthCallbackHost string
	// HistoryFile 调用历史 JSONL 路径；HistoryLimit 内存保留条数。
	HistoryFile  string
	HistoryLimit int
}

var dynamicModelsCache struct {
	sync.RWMutex
	ids      []upstream.ModelInfo
	fetched  time.Time
	lastFail time.Time
}

// staticModel 静态兜底模型：动态发现失败时 /v1/models 仍能列出实测可用模型。
type staticModel struct {
	ID            string
	ContextWindow int64
	Benefit       bool
}

// staticModels 静态兜底表：**只放实测确认可用的模型**。
//
// 上游的模型发现（agent-center / builtin）会列出当前账号未注册的模型，静态表
// 若照抄发现结果，就等于把 404 写进了兜底路径。以下清单来自 2026-09-15 真实账号
// 逐个调用验证（见 docs/reverse-engineering.md §7）：
//
//	✅ GLM-5.2、glm-5.2-sft-harmony、Qwen3-VL-235B
//	❌ GLM-5.2-ArkTS-SPARK、OpenPangu-2.0-Pro、OpenPangu-2.0-Flash（002002009.404）
var staticModels = []staticModel{
	{ID: "GLM-5.2", ContextWindow: 202752},
	{ID: "glm-5.2-sft-harmony", ContextWindow: 131072},
	{ID: "Qwen3-VL-235B", ContextWindow: 131072},
	// 限时福利（需领取；领取后实测可用，聊天自动带 maas_type: benefit）。
	//
	// deepseek-v4-flash-0731 / deepseek-v4-pro-0813 已从列表移除（2026-12-01）：
	// 4 个账号逐个实测全部 TM.000010051「您当前无权调用该模型」，福利网关也
	// 不再提供，留着只会让客户端以为可用、调一次错一次。真要回归，加回来即可。
	{ID: "glm-5.3-flash", ContextWindow: 1048576, Benefit: true},
}

const (
	dynamicModelsTTL        = time.Hour
	modelsFetchFailCooldown = 5 * time.Minute
)

const maxBodyBytes = 8 << 20

// streamFailureMessage 是写入调用历史/JSONL 的稳定错误摘要；上游原文只进服务端日志。
const streamFailureMessage = "upstream stream failed"

// Handler 主路由。
type Handler struct {
	cfg   Config
	mux   *http.ServeMux
	oauth *oauthStore

	convMu sync.Mutex
	chats  map[string]string // account → 最近 chat_id
	// 黏性路由：conversation_id → account_name（多轮续接锁定同一账号，减少上游并发会话占用）。
	convAcct    map[string]string
	convUpdated map[string]time.Time
	convDirty   bool
	convTimer   *time.Timer
	convSaveMu  sync.Mutex

	catalogFlightMu sync.Mutex
	catalogInFlight map[string]chan struct{}

	hist *History // 调用历史（模型/首字/命中率/扣减积分）
}

// NewHandler 构建 handler。
func NewHandler(cfg Config) *Handler {
	if cfg.MaxRotate <= 0 {
		cfg.MaxRotate = 3
	}
	if cfg.SoftCooldown <= 0 {
		cfg.SoftCooldown = 60 * time.Second
	}
	if cfg.ErrThreshold <= 0 {
		cfg.ErrThreshold = 3
	}
	if cfg.ErrCooldown <= 0 {
		cfg.ErrCooldown = 10 * time.Minute
	}
	if cfg.QueueRetryDelay <= 0 {
		cfg.QueueRetryDelay = 10 * time.Second
	}
	if cfg.QueueMaxAttempts <= 0 {
		// 上游并发/TPM 排队是瞬时的，但 180×10s = 30 分钟对交互式调用等于挂死；
		// 取 30 次（约 5 分钟）作为默认，可用 queue_max_attempts 调整。
		cfg.QueueMaxAttempts = 30
	}
	if cfg.DefaultModel == "" {
		cfg.DefaultModel = "glm-5.2"
	}
	if cfg.Upstream == nil {
		cfg.Upstream = upstream.New(120 * time.Second)
	}
	if cfg.OAuthClient == nil {
		cfg.OAuthClient = upstream.New(15 * time.Second)
	}
	if cfg.LoginConfig.ClientID == "" {
		cfg.LoginConfig = upstream.DefaultLoginConfig()
	}
	h := &Handler{
		cfg: cfg, mux: http.NewServeMux(), oauth: newOAuthStore(),
		chats:           map[string]string{},
		convAcct:        map[string]string{},
		convUpdated:     map[string]time.Time{},
		catalogInFlight: map[string]chan struct{}{},
		hist:            NewHistory(cfg.HistoryFile, cfg.HistoryLimit),
	}
	h.loadChats()
	h.mux.HandleFunc("POST /v1/chat/completions", h.withAuth(h.chatCompletions))
	h.mux.HandleFunc("GET /v1/models", h.withAuth(h.models))
	h.mux.HandleFunc("GET /status", h.withAuth(h.status))
	h.mux.HandleFunc("GET /healthz", h.healthz)
	// WorkBuddy 风格控制台（页面不鉴权，API 走 Bearer）
	h.mux.HandleFunc("GET /{$}", h.servePanel)
	h.mux.HandleFunc("GET /admin", h.servePanel)
	h.mux.HandleFunc("GET /admin/", h.servePanel)
	h.mux.HandleFunc("GET /panel", h.servePanel)
	h.mux.HandleFunc("GET /panel/", h.servePanel)
	h.mux.HandleFunc("GET /admin/api/overview", h.withAuth(h.adminOverview))
	h.mux.HandleFunc("GET /admin/api/history", h.withAuth(h.adminHistory))
	h.mux.HandleFunc("POST /admin/api/credits", h.withAuth(h.adminCredits))
	h.mux.HandleFunc("GET /admin/api/credits/balance", h.withAuth(h.adminCreditBalances))
	h.mux.HandleFunc("POST /admin/api/checkin", h.withAuth(h.adminCheckin))
	h.mux.HandleFunc("POST /admin/api/keepalive", h.withAuth(h.adminKeepalive))
	h.mux.HandleFunc("POST /admin/api/reload", h.withAuth(h.adminReload))
	h.mux.HandleFunc("POST /admin/api/accounts/enable", h.withAuth(h.adminEnable))
	h.mux.HandleFunc("POST /admin/api/accounts/disable", h.withAuth(h.adminDisable))
	h.mux.HandleFunc("POST /admin/api/accounts/clear-cooldown", h.withAuth(h.adminClearCooldown))
	h.mux.HandleFunc("POST /admin/api/accounts/delete", h.withAuth(h.adminDeleteAccount))
	h.mux.HandleFunc("POST /admin/api/oauth/start", h.withAuth(h.adminOAuthStart))
	h.mux.HandleFunc("POST /admin/api/oauth/poll", h.withAuth(h.adminOAuthPoll))
	h.mux.HandleFunc("POST /admin/api/oauth/import-callback", h.withAuth(h.adminOAuthImportCallback))
	h.mux.HandleFunc("GET /oauth/callback", h.oauthCallback)
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.cfg.APIKey != "" {
			authz := r.Header.Get("Authorization")
			const prefix = "Bearer "
			if len(authz) < len(prefix) || !strings.EqualFold(authz[:len(prefix)], prefix) {
				writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
				return
			}
			key := authz[len(prefix):]
			if subtle.ConstantTimeCompare([]byte(key), []byte(h.cfg.APIKey)) != 1 {
				writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
				return
			}
		}
		next(w, r)
	}
}

func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"accounts": h.cfg.Pool.List()})
}

// oauthCallback 本地回调：浏览器同机时由 portal 携带 code 跳到这里。
func (h *Handler) oauthCallback(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	secret := r.URL.Query().Get("secret")
	redirect := r.URL.Query().Get("redirect")
	log.Printf("oauth callback hit: has_code=%t has_secret=%t has_redirect=%t", code != "", secret != "", redirect != "")
	// portal 第一次回调：带 secret + redirect，要求 307 跳转（登录页链路的一部分）。
	if secret != "" && redirect != "" {
		u, err := url.Parse(redirect)
		portalRaw := h.cfg.LoginConfig.PortalHost
		if portalRaw == "" {
			portalRaw = upstream.PortalHost
		}
		portal, portalErr := url.Parse(portalRaw)
		if err != nil || portalErr != nil || u.Scheme != "https" || u.User != nil || !strings.EqualFold(u.Host, portal.Host) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("<h3>登录失败：非法的重定向地址</h3>"))
			return
		}
		// 用 redirect 里的 ticket_id 定位 pending login，并把华为云下发的 secret 换进去
		// （ticket 轮询必须用 portal 的 secret，而不是本地生成的）。
		if tid := u.Query().Get("ticket_id"); tid != "" {
			if h.oauth.enableTicketFallbackByTicket(tid, secret) {
				log.Printf("oauth callback: updated secret for ticket=%s", shortID(tid))
			}
		}
		http.Redirect(w, r, redirect, http.StatusTemporaryRedirect)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	if code == "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("<h3>登录失败：缺少 code</h3><p>请回到 WebUI 重新发起登录。</p>"))
		return
	}
	candidates := h.oauth.codeSessionCandidates(r.URL.Query().Get("ticket_id"), secret)
	if len(candidates) == 0 {
		// 没有匹配（浏览器在远端时 code 通道不可用），提示用 ticket 通道
		_, _ = w.Write([]byte("<h3>登录已提交，请回到 WebUI 等待结果。</h3>"))
		return
	}
	// portal 的回调可能不带任何配对信息（实测只带 code），因此逐个候选尝试。
	// 授权码与 PKCE verifier 一对一校验：用错只会 STS5.1805，不会消耗授权码。
	var (
		tok     *upstream.TokenResponse
		sess    *oauthSession
		lastErr error
	)
	for _, cand := range candidates {
		t, err := h.cfg.OAuthClient.ExchangeCode(r.Context(), h.cfg.LoginConfig, code, cand.Verifier, cand.Port, cand.DPoPPrivateKey)
		if err == nil {
			tok, sess, lastErr = t, cand, nil
			break
		}
		lastErr = err
	}
	if lastErr != nil {
		// STS5.1805 = 授权码与服务端保存的 PKCE verifier 对不上，最常见的成因是
		// 链接生成后服务重启过（会话只在内存里）或重复使用了旧链接。
		hint := ""
		if strings.Contains(lastErr.Error(), "STS5.1805") || strings.Contains(lastErr.Error(), "invalid authorization code") {
			hint = "<p>授权码已失效：请回到 WebUI 重新点「登录」获取新链接，" +
				"并确保从生成到完成授权期间服务没有重启。</p>"
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<h3>换取凭证失败：" + html.EscapeString(lastErr.Error()) + "</h3>" + hint))
		return
	}
	if err := h.saveLoginResult(tok, sess.Verifier, sess.DPoPPrivateKey); err != nil {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<h3>保存账号失败：" + html.EscapeString(err.Error()) + "</h3>"))
		return
	}
	h.oauth.complete(sess.ID)
	_, _ = w.Write([]byte("<h3>登录成功，可关闭此页面并回到 WebUI。</h3>"))
}

func tokName(t *upstream.TokenResponse) string {
	if t == nil {
		return ""
	}
	return t.UserName
}

func tokToken(t *upstream.TokenResponse) string {
	if t == nil {
		return ""
	}
	return t.Credentials.SecurityToken
}

// saveLoginResult 落盘 auth 并加入账号池。
func (h *Handler) saveLoginResult(tok *upstream.TokenResponse, codeVerifier string, dpopPrivateJWK ...upstream.DPoPPrivateJWK) error {
	if h.cfg.AuthDir == "" {
		return errors.New("auth_dir not configured")
	}
	cred := tok.Credentials
	var privateJWK map[string]string
	if len(dpopPrivateJWK) > 0 {
		privateJWK = map[string]string(dpopPrivateJWK[0])
	}
	a := auth.New(tok.UserID, tok.UserName, tok.DomainID,
		cred.SecurityToken, cred.AccessKeyID, cred.SecretAccessKey,
		cred.Expiration, tok.RefreshToken, codeVerifier)
	a.SetClientID(h.cfg.LoginConfig.ClientID)
	a.SetDPoPPrivateKey(privateJWK)

	// portal 回调只回传 code，不带身份；user_id 为空会让 auth.FileName() 退化成
	// codearts-unknown.json，账号池按 UserID 建索引就会加载不到（或与既有账号重复）。
	// 因此落盘前用 STS 凭证把身份补全，补全失败也要保证 user_id 有值。
	if a.UserID == "" || a.UserName == "" {
		uid, uname, domain := lookupIdentity(a)
		if uid == "" {
			// 兜底：refresh_token 里的 sub 是唯一且稳定的，避免写出 unknown 文件
			uid = identityFromRefreshToken(tok.RefreshToken)
			log.Printf("webui login: identity lookup failed, fallback user_id=%q", uid)
		}
		if uid != "" {
			a.UserID, a.UserName = uid, firstNonEmpty(uname, a.UserName)
			if domain != "" {
				a.DomainID = domain
			}
		}
	}
	tok.UserID = a.UserID
	tok.UserName = a.UserName
	if a.DomainID != "" {
		tok.DomainID = a.DomainID
	}
	if err := auth.SaveNew(h.cfg.AuthDir, a); err != nil {
		return err
	}
	if p := h.cfg.Pool.AddAccount(a); p != nil && p.AuthSnapshot() != nil {
		// 刚登录的账号先不探测：用户很可能马上就要用，探测占用的上游会话
		// 槽位释放很慢，会把第一个真实请求挤到排队。
		noteTraffic(a.UserID)
		invalidateDynamicModelsCache()
		log.Printf("webui login success user_id=%s name=%s", a.UserID, a.UserName)
	} else {
		log.Printf("webui login saved user_id=%s name=%s (pool add failed)", a.UserID, a.UserName)
	}
	return nil
}

// lookupIdentity 用刚拿到的 STS 凭证查身份（先 caller-identity，再 current/user）。
func lookupIdentity(a *auth.Auth) (uid, name, domain string) {
	cred := upstream.SignCredential{
		AccessKeyID:     a.AccessKeyID,
		SecretAccessKey: a.SecretAccessKey,
		SecurityToken:   a.CloudDragonTok,
	}
	if uid, name, domain, err := upstream.CallerIdentity(cred); err == nil && uid != "" {
		return uid, name, domain
	} else if err != nil {
		log.Printf("webui login: caller-identity: %v", err)
	}
	if uid, name, domain, err := upstream.CurrentUser(cred); err == nil && uid != "" {
		return uid, name, domain
	} else if err != nil {
		log.Printf("webui login: current/user: %v", err)
	}
	return "", "", ""
}

// identityFromRefreshToken 从 JWT 形式的 refresh_token 里取 sub 作为兜底 user_id。
func identityFromRefreshToken(tok string) string {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return ""
	}
	return claims.Sub
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// models
// ---------------------------------------------------------------------------

// models 返回模型列表：优先动态（缓存 1h），失败回退静态表（仅精确模型名）。
func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   h.modelList(),
	})
}

// modelList 动态获取模型列表并包装成 OpenAI 格式。
func (h *Handler) modelList() []map[string]any {
	entries := modelEntries(h.fetchDynamicModels())
	// 过滤掉「已知不可用」的模型：这些条目在客户端点开就是 404 / benefit not
	// found，列出来只会误导。必须作用在最终条目上——静态兜底表也会补位，
	// 只在动态结果上过滤会让被下架的模型又从静态表冒出来。
	// 未知（还没探测出结论）的保留：宁可让用户试，也别把可用模型藏起来。
	if len(entries) > 0 {
		kept := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			id, _ := e["id"].(string)
			if !h.modelKnownUnusable(id) {
				kept = append(kept, e)
			}
		}
		if len(kept) > 0 {
			entries = kept
		}
	}
	// 刚发现到的模型还没有可用性结论：后台补一轮探测，供后续请求过滤。
	// （首次请求返回的是「发现结果」，之后才收敛到「真实可用」。）
	h.probeUnknownAsync()
	return entries
}

// probeUnknownAsync 后台探测「还没有结论」的模型，不阻塞请求。
func (h *Handler) probeUnknownAsync() {
	availability.Lock()
	busy := availability.sweeping
	if !busy {
		availability.sweeping = true
	}
	availability.Unlock()
	if busy {
		return
	}
	go func() {
		defer func() {
			availability.Lock()
			availability.sweeping = false
			availability.Unlock()
		}()
		h.runProbes(h.pendingProbes())
	}()
}

// modelKnownUnusable 报告该模型是否在**所有**健康账号上都被判定为不可用。
// 只要有一个账号没结论或可用，就返回 false（列表保留该模型）。
func (h *Handler) modelKnownUnusable(model string) bool {
	unusable, _ := h.modelKnownUnusableReason(model)
	return unusable
}

func (h *Handler) modelKnownUnusableReason(model string) (bool, string) {
	anyKnown, allUnusable := false, true
	var firstReason string
	for _, acct := range h.cfg.Pool.Accounts() {
		if acct == nil || !h.cfg.Pool.Healthy(acct.Name) {
			continue
		}
		st, reason := modelAvailability(acct.UID, model)
		if st == availUnknown {
			return false, "" // 还没结论，别急着下架
		}
		anyKnown = true
		if st != availUnusable {
			allUnusable = false
		} else if firstReason == "" && reason != "" {
			firstReason = reason
		}
	}
	if anyKnown && allUnusable {
		return true, firstReason
	}
	return false, ""
}

// modelEntries 把账号模型目录 + 静态兜底包装成 OpenAI /v1/models 条目。
//
// 上游模型 ID 区分大小写：既列精确 ID（GLM-5.2），也补一条小写别名（glm-5.2，
// 老客户端习惯用小写），聊天时由 CanonicalModel 归一回精确 ID。
// 静态表只在动态目录缺失该 ID 时补位，顺序固定（动态已排序，静态按表序）。
func modelEntries(infos []upstream.ModelInfo) []map[string]any {
	out := make([]map[string]any, 0, len(infos)+len(staticModels))
	seen := map[string]bool{}
	add := func(id string, ctx, maxOut int64, benefit bool) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		if ctx == 0 {
			ctx = 131072 // 兜底
		}
		entry := map[string]any{
			"id":             id,
			"object":         "model",
			"created":        1753600000,
			"owned_by":       "codearts",
			"context_length": ctx,
		}
		if maxOut > 0 {
			entry["max_output_tokens"] = maxOut
		}
		if benefit {
			entry["benefit"] = true
		}
		out = append(out, entry)
	}
	// addAlias 精确 ID + 就近补一条小写别名（已是小写则跳过）。
	addAlias := func(id string, ctx, maxOut int64, benefit bool) {
		add(id, ctx, maxOut, benefit)
		if lower := strings.ToLower(id); lower != id {
			add(lower, ctx, maxOut, benefit)
		}
	}
	for _, mi := range infos {
		addAlias(mi.ID, mi.ContextWindow, mi.MaxTokens, mi.Benefit)
	}
	for _, sm := range staticModels {
		addAlias(sm.ID, sm.ContextWindow, 0, sm.Benefit)
	}
	return out
}

func invalidateDynamicModelsCache() {
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = nil
	dynamicModelsCache.fetched = time.Time{}
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
}

func (h *Handler) fetchAccountCatalogOnce(acct *pool.Account) ([]upstream.ModelInfo, error) {
	if acct == nil {
		return nil, errors.New("nil account")
	}
	authz := acct.AuthSnapshot()
	if authz == nil {
		return nil, errors.New("missing auth")
	}
	uid := acct.UID
	if !upstream.AccountCatalogStale(uid) {
		if infos, ok := upstream.AccountModels(uid); ok {
			return infos, nil
		}
	}
	h.catalogFlightMu.Lock()
	ch, inFlight := h.catalogInFlight[uid]
	if !inFlight {
		ch = make(chan struct{})
		h.catalogInFlight[uid] = ch
	}
	h.catalogFlightMu.Unlock()
	if inFlight {
		<-ch
		if infos, ok := upstream.AccountModels(uid); ok {
			return infos, nil
		}
		return nil, fmt.Errorf("concurrent catalog discovery failed for %s", uid)
	}
	defer func() {
		h.catalogFlightMu.Lock()
		delete(h.catalogInFlight, uid)
		h.catalogFlightMu.Unlock()
		close(ch)
	}()
	return h.cfg.Upstream.FetchModels(authz)
}

// fetchDynamicModels 刷新各账号模型目录并返回合并后的展示列表，缓存 1h。
//
// 目录按账号存放（限时福利按账号授予，账号之间不能互相污染），因此这里逐个健康
// 账号发现并写入其目录；发现失败的账号沿用旧目录或冷启动种子。
func (h *Handler) fetchDynamicModels() []upstream.ModelInfo {
	dynamicModelsCache.RLock()
	if len(dynamicModelsCache.ids) > 0 && time.Since(dynamicModelsCache.fetched) < dynamicModelsTTL {
		out := dynamicModelsCache.ids
		dynamicModelsCache.RUnlock()
		return out
	}
	// 失败负缓存：冷却期内不再请求上游。
	if !dynamicModelsCache.lastFail.IsZero() && time.Since(dynamicModelsCache.lastFail) < modelsFetchFailCooldown {
		dynamicModelsCache.RUnlock()
		return nil
	}
	dynamicModelsCache.RUnlock()

	var sets [][]upstream.ModelInfo
	attempted := 0
	for _, acct := range h.cfg.Pool.Accounts() {
		if acct == nil || acct.AuthSnapshot() == nil || !h.cfg.Pool.Healthy(acct.Name) {
			continue
		}
		if !upstream.AccountCatalogStale(acct.UID) {
			if infos, ok := upstream.AccountModels(acct.UID); ok {
				sets = append(sets, infos)
				continue
			}
		}
		attempted++
		infos, err := h.fetchAccountCatalogOnce(acct) // 成功即写入该账号目录
		if err != nil {
			log.Printf("model discovery failed for account %s: %v", acct.Name, err)
			continue
		}
		if len(infos) == 0 {
			log.Printf("model discovery returned no models for account %s", acct.Name)
			continue
		}
		sets = append(sets, infos)
	}
	infos := upstream.MergeModels(sets...)
	if len(infos) == 0 {
		if attempted > 0 {
			dynamicModelsCache.Lock()
			dynamicModelsCache.lastFail = time.Now()
			dynamicModelsCache.Unlock()
		}
		return nil
	}
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = infos
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{} // 成功则清空负缓存
	dynamicModelsCache.Unlock()
	return infos
}

// pickAccount 挑一个「目录里登记了这个模型」的健康账号（按利用率均衡），没有则先补齐目录或退回兼容账号轮转。
func (h *Handler) pickAccount(tried map[string]bool, model string) *pool.Account {
	want := strings.ToLower(upstream.CanonicalModel(model))
	if acct := h.pickByCatalog(tried, want); acct != nil {
		return acct
	}
	h.discoverMissingCatalogs(tried)
	if acct := h.pickByCatalog(tried, want); acct != nil {
		return acct
	}
	if acct := h.cfg.Pool.PickWhere(tried, func(a *pool.Account) bool {
		return h.accountCanServeModel(a, model)
	}); acct != nil {
		return acct
	}
	return h.cfg.Pool.PickWhere(tried, func(a *pool.Account) bool {
		st, _ := modelAvailability(a.UID, model)
		return st != availUnusable
	})
}

// pickByCatalog 在已发现目录的健康账号里均衡挑选能服务该模型的。
func (h *Handler) pickByCatalog(tried map[string]bool, wantLower string) *pool.Account {
	return h.cfg.Pool.PickWhere(tried, func(acct *pool.Account) bool {
		if acct == nil {
			return false
		}
		models, known := upstream.AccountModels(acct.UID)
		if !known || !catalogHas(models, wantLower) {
			return false
		}
		st, _ := modelAvailability(acct.UID, wantLower)
		return st != availUnusable
	})
}

// discoverMissingCatalogs 为「目录未知或已过期」的健康账号补一次模型发现（每次最多 1 个，避免冷路径串口卡顿）。
func (h *Handler) discoverMissingCatalogs(tried map[string]bool) {
	for _, acct := range h.cfg.Pool.Accounts() {
		if acct == nil || tried[acct.Name] || !h.cfg.Pool.Healthy(acct.Name) {
			continue
		}
		authz := acct.AuthSnapshot()
		if authz == nil || (acct.Client != nil && acct.Client.IsCustomChatEndpoint()) {
			continue
		}
		tok, _, _ := authz.Credentials()
		if tok == "" || !upstream.AccountCatalogStale(acct.UID) {
			continue
		}
		if _, err := h.fetchAccountCatalogOnce(acct); err != nil {
			log.Printf("lazy model discovery failed for account %s: %v", acct.Name, err)
		}
		break
	}
}

// accountCanServeModel 在不回调 Pool 锁的前提下校验账号是否可服务该模型。
func (h *Handler) accountCanServeModel(acct *pool.Account, model string) bool {
	if acct == nil {
		return false
	}
	if st, _ := modelAvailability(acct.UID, model); st == availUnusable {
		return false
	}
	return h.accountCanServe(acct, model)
}

// accountCanServe 报告账号目录里是否登记了该模型；账号不存在或目录未知时乐观放行
// （交给上游判定，不凭缺失的目录拒请求）。
func (h *Handler) accountCanServe(acct *pool.Account, model string) bool {
	if acct == nil {
		return true
	}
	models, known := upstream.AccountModels(acct.UID)
	if !known {
		return true
	}
	return catalogHas(models, strings.ToLower(upstream.CanonicalModel(model)))
}

// catalogHas 按小写 ID 在模型目录里查模型。
func catalogHas(models []upstream.ModelInfo, wantLower string) bool {
	for _, mi := range models {
		if strings.ToLower(mi.ID) == wantLower {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// chat
// ---------------------------------------------------------------------------

func (h *Handler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	callStart := time.Now()
	tw := &telemetryWriter{ResponseWriter: w}
	w = tw
	var (
		callModel  string
		callAcct   string
		callUsage  map[string]any
		callStream bool
		callOK     bool
		callErr    string
	)
	defer func() {
		if callModel == "" {
			return
		}
		if !callOK && callErr == "" && tw.Status() >= 400 {
			callErr = http.StatusText(tw.Status())
		}
		h.recordCall(callModel, callAcct, callStream, tw, callStart, callUsage, callOK, callErr)
	}()

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	if len(body) > maxBodyBytes {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 8MB limit")
		return
	}
	req, err := parseChatRequest(body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	tools, err := nativeTools(req.Tools, req.ToolChoice)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	affinity := r.Header.Get("X-Codearts-Chat-Id")
	if affinity == "" {
		affinity = r.Header.Get("X-Session-Affinity")
	}
	if affinity == "" {
		affinity = r.Header.Get("X-Session-Id")
	}
	if affinity == "" {
		affinity = r.Header.Get("Session-Id")
	}
	req.ConversationID = conversationIDFor(req, affinity)

	toolsOn := toolsActive(req)
	model := h.cfg.DefaultModel
	if req.Model != "" && req.Model != "auto" {
		model = req.Model
	}

	// OpenAI 线格式本身不携带会话 ID；conversationIDFor 用首条 user 消息
	// 为整条 Agent 工具链固定 CodeArts 内置 chat_id 与账号亲和。V2 接口
	// 不保留语义上下文，所以每轮仍重放完整 OpenAI 历史。
	callModel, callStream = model, req.Stream
	explicitChat := validChatID(req.ConversationID)
	stickyAcct := ""
	if explicitChat {
		h.convMu.Lock()
		stickyAcct = h.convAcct[req.ConversationID]
		h.convMu.Unlock()
	}
	msgs := buildUpstreamMessages(req, toolsOn)

	// max_tokens 超过模型目录声明的输出上限时，上游以 InferHub.001001005
	// 「request param is invalid」拒绝（issue #9：>64K 必现）。在选号前按目录
	// 快速失败并给出可读错误：不打上游，也不让参数错误连累账号健康。
	if req.MaxTokens != nil {
		if limit, ok := upstream.MaxOutputTokens(model); ok && int64(*req.MaxTokens) > limit {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request",
				fmt.Sprintf("max_tokens %d exceeds model %s max_output_tokens %d",
					*req.MaxTokens, upstream.CanonicalModel(model), limit))
			return
		}
	}

	// 已经确认「所有健康账号都用不了这个模型」时直接快速失败：不必再打上游、
	// 也不必把账号轮转一遍（轮转只会拿到同样的 not registered / benefit not found）。
	if unusable, reason := h.modelKnownUnusableReason(model); unusable {
		msg := "model " + model + " is not available on any configured account"
		if reason != "" {
			msg += ": " + reason
		}
		writeOpenAIError(w, http.StatusNotFound, "model_not_available", msg)
		return
	}

	tried := map[string]bool{}
	for _, acct := range h.cfg.Pool.Accounts() {
		if st, reason := modelAvailability(acct.UID, model); st == availUnusable && reason == modelAccessDeniedReason {
			tried[acct.Name] = true
		}
	}
	if tried[stickyAcct] {
		stickyAcct = ""
	}
	var lastErr error
	var modelAccessErr error
	// pending 是已经通过 queue 换号原子预占并发槽位的账号：下一轮直接复用它，
	// 不再调用 AcquireLockWait 二次占槽。
	var pending *pool.Account
	for i := 0; i < h.cfg.MaxRotate; i++ {
		var acct *pool.Account
		reserved := false
		if pending != nil {
			// 换号预占后到真正发起请求之间可能已被客户端取消；必须归还槽位再退出。
			if r.Context().Err() != nil {
				h.cfg.Pool.ReleaseLock(pending.Name)
				pending = nil
				writeOpenAIError(w, http.StatusServiceUnavailable, "client_cancelled", "client disconnected")
				return
			}
			acct = pending
			pending = nil
			reserved = true
		}
		if acct == nil && stickyAcct != "" {
			// 续接会话：锁定原账号（若仍健康且有资格服务当前模型）。
			acct = h.cfg.Pool.Get(stickyAcct)
			if acct == nil || !h.cfg.Pool.Healthy(stickyAcct) || !h.accountCanServeModel(acct, model) {
				stickyAcct = ""
				acct = h.pickAccount(tried, model)
			} else {
				tried[acct.Name] = true
			}
		}
		if acct == nil {
			acct = h.pickAccount(tried, model)
		}
		if acct == nil {
			break
		}
		tried[acct.Name] = true

		// 每轮最多持有一个槽位；所有释放路径都走这个闭包，避免排队重试、
		// 取消或重占失败时重复 Release 把别的请求的槽位减掉。
		slotHeld := reserved
		releaseSlot := func() {
			if slotHeld {
				h.cfg.Pool.ReleaseLock(acct.Name)
				slotHeld = false
			}
		}

		// 阻塞等待并发槽位（上游单账号并发会话释放慢，串行最稳），支持客户端断连即刻退出。
		if !reserved {
			if !h.cfg.Pool.AcquireLockWaitCtx(r.Context(), acct.Name, 180*time.Second) {
				if r.Context().Err() != nil {
					callErr = "client disconnected"
					writeOpenAIError(w, http.StatusServiceUnavailable, "client_cancelled", "client disconnected")
					return
				}
				log.Printf("account %s concurrent limit reached after wait, trying next", acct.Name)
				continue
			}
			slotHeld = true
		}

		ok, verr := h.cfg.Pool.ValidateContext(r.Context(), acct)
		if verr == nil && !ok {
			releaseSlot()
			lastErr = errors.New("token invalid")
			continue
		}
		if verr != nil {
			releaseSlot()
			if isClientDisconnect(r.Context(), verr) {
				callErr = "client disconnected"
				writeOpenAIError(w, http.StatusServiceUnavailable, "client_cancelled", "client disconnected")
				return
			}
			lastErr = verr
			continue
		}

		// 检查是否需要保活
		if h.cfg.Pool.NeedKeepalive(acct.Name) {
			h.cfg.Pool.PingKeepalive(acct.Name)
		}

		chatID := req.ConversationID
		// 上游要求 chat_id 为 32 位十六进制（UUID 去连字符）；无显式 id 时每次新建。
		if !validChatID(chatID) {
			chatID = randHex(32)
		}

		authz := acct.AuthSnapshot()
		if authz == nil {
			releaseSlot()
			lastErr = errors.New("missing auth credentials")
			continue
		}
		token, accessKeyID, secretAccessKey := authz.Credentials()
		userName := acct.UserNameSnapshot()
		cred := upstream.SignCredential{
			AccessKeyID:     accessKeyID,
			SecretAccessKey: secretAccessKey,
			SecurityToken:   token,
		}
		chatOpts := upstream.ChatOptions{
			ReasoningEffort: req.ReasoningEffort,
			MaxTokens:       req.MaxTokens,
			Temperature:     req.Temperature,
			TopP:            req.TopP,
			Tools:           tools,
			ToolChoice:      nativeToolChoice(req.ToolChoice),
		}
		// 上游并发会话/TPM 排队是瞬时的。对齐 CodeArts Agent IDE
		// 参考实现：默认每 10s 重试同一账号，最多 180 次（30min）。
		// 等待期间释放并发锁，让排队的请求也能尝试（避免死锁式串行等待）。
		var rc io.ReadCloser
		var serr error
		authRetried := false
		queueRotated := false
		// 限时福利路由按「本次实际使用的账号」判定：账号池里套餐可能不同。
		callAcct = acct.Name
		benefit := upstream.IsBenefitModel(acct.UID, model)
		noteTraffic(acct.UID) // 有真实流量：本轮探测整体避让
		for retry := 0; retry < h.cfg.QueueMaxAttempts; retry++ {
			rc, serr = acct.Client.ChatStreamWithOptions(r.Context(), chatID, msgs, "", cred, userName, model, chatOpts, benefit)
			if serr == nil {
				break
			}
			if isClientDisconnect(r.Context(), serr) {
				break
			}
			var ae *upstream.ApiError
			if errors.As(serr, &ae) && (ae.Status == 401 || ae.Code == 401) && !authRetried && authz.Refresh() != "" {
				if rerr := h.cfg.Pool.RefreshTokenContext(r.Context(), acct.Name); rerr == nil {
					if curAuth := acct.AuthSnapshot(); curAuth != nil {
						token, accessKeyID, secretAccessKey = curAuth.Credentials()
					}
					cred = upstream.SignCredential{
						AccessKeyID:     accessKeyID,
						SecretAccessKey: secretAccessKey,
						SecurityToken:   token,
					}
					authRetried = true
					log.Printf("upstream 401 account=%s: token refreshed, retrying request once", acct.Name)
					continue
				} else {
					log.Printf("upstream 401 account=%s: refresh before retry failed: %v", acct.Name, rerr)
				}
			}
			if errors.As(serr, &ae) && isQueueLimitError(ae) {
				// 上游该账号排队已满（TPM/并发会话）：池里还有未试过、有模型资格、健康且本地
				// 并发槽位空闲的账号就立刻换号；换不了才回到同账号等待重试。
				// 换号仍受 MaxRotate 总次数约束，避免最后一轮预占的槽位无人消费。
				if i+1 < h.cfg.MaxRotate {
					if alt := h.cfg.Pool.AcquireAlternateLock(tried, func(a *pool.Account) bool {
						return h.accountCanServeModel(a, model)
					}); alt != nil {
						log.Printf("upstream queue limit account=%s, rotating to account=%s", acct.Name, alt.Name)
						tried[alt.Name] = true
						releaseSlot()   // 旧槽位只在这里释放一次
						stickyAcct = "" // 真正换号后才放弃显式会话亲和
						pending = alt
						queueRotated = true
						break
					}
				}
				log.Printf("upstream queue limit retry=%d/%d account=%s, waiting %s", retry+1, h.cfg.QueueMaxAttempts, acct.Name, h.cfg.QueueRetryDelay)
				// 没有立刻可用的换号目标：释放锁让其他请求有机会，等待后重新获取。
				releaseSlot()
				timer := time.NewTimer(h.cfg.QueueRetryDelay)
				select {
				case <-timer.C:
				case <-r.Context().Done():
					timer.Stop()
					callErr = "client disconnected"
					writeOpenAIError(w, http.StatusServiceUnavailable, "client_cancelled", "client disconnected")
					return
				}
				if !h.cfg.Pool.AcquireLockWaitCtx(r.Context(), acct.Name, 30*time.Second) {
					if r.Context().Err() != nil {
						callErr = "client disconnected"
						writeOpenAIError(w, http.StatusServiceUnavailable, "client_cancelled", "client disconnected")
						return
					}
					lastErr = errors.New("concurrent limit: could not reacquire lock after wait")
					break
				}
				slotHeld = true
				continue
			}
			break // 非并发错误，跳出重试
		}
		if queueRotated {
			// 排队已满导致的换号：不要冷却账号，直接换下一个。
			lastErr = serr
			continue
		}
		var comp *upstream.RawCompletion
		readCompletion := serr == nil && !req.Stream
		if readCompletion {
			comp, serr = upstream.AggregateRaw(rc)
			rc.Close()
		}
		if serr != nil {
			if isClientDisconnect(r.Context(), serr) {
				releaseSlot()
				callErr = "client disconnected"
				writeOpenAIError(w, http.StatusServiceUnavailable, "client_cancelled", "client disconnected")
				return
			}
			// 显式 WAF 拦截是本次请求的终点：上游已经明确拒绝，换账号只会再被
			// 拦一次，因此直接返回上游失败，不轮转、不处罚账号或模型。
			if isExplicitWAFBlockError(serr) {
				releaseSlot()
				log.Printf("upstream WAF block account=%s: %s", acct.Name, truncateMsg(serr.Error(), 160))
				writeUpstreamFailure(w, serr)
				return
			}
			modelDenied := upstreamUnavailableReason(serr) == modelAccessDeniedReason
			if modelDenied {
				markUnusable(acct.UID, model, modelAccessDeniedReason)
			}
			releaseSlot() // 释放槽位再换号
			if upstream.IsRequestParamError(serr) {
				// Client request-param problem: rotating accounts yields the same 400,
				// and cooling accounts takes down the whole pool for minutes.
				writeOpenAIError(w, http.StatusBadRequest, "invalid_request",
					"upstream rejected request params: "+truncateMsg(serr.Error(), 200))
				return
			}
			if modelDenied {
				modelAccessErr = serr
				stickyAcct = ""
				continue
			}
			lastErr = serr
			if readCompletion {
				// 非流式先把 SSE 聚合完；正文之后才出现的平台级错误走
				// UpstreamError，同样不能用普通 5xx 的账号冷却。
				if isGatewayTransientError(serr) {
					logGatewayTransient(acct.Name, serr)
					stickyAcct = ""
					continue
				}
				if h.handleUpstreamError(acct, model, serr) {
					writeOpenAIError(w, http.StatusNotFound, "model_not_available",
						"model "+model+" is not available: "+truncateMsg(serr.Error(), 200))
					return
				}
				stickyAcct = ""
				continue
			}
			if h.handleUpstreamError(acct, model, serr) {
				// 模型级错误：换账号也是同样结果，直接给客户端明确答复。
				writeOpenAIError(w, http.StatusNotFound, "model_not_available",
					"model "+model+" is not available: "+truncateMsg(serr.Error(), 200))
				return
			}
			stickyAcct = ""
			continue
		}
		noteTraffic(acct.UID)

		w.Header().Set("X-Codearts-Chat-Id", chatID)

		storeChat := func() {
			// 仅缓存显式会话，便于同 conversation_id 续聊；不把一次性测连写进账号默认会话。
			if !explicitChat {
				return
			}
			h.convMu.Lock()
			h.noteConversationLocked(acct.Name, req.ConversationID, chatID)
			h.scheduleConvSaveLocked()
			h.convMu.Unlock()
		}
		if req.Stream {
			var usage func(*upstream.RawCompletion) map[string]any
			if req.IncludeUsage {
				usage = func(comp *upstream.RawCompletion) map[string]any { return usageEstimate(msgs, comp) }
			}
			tw.EnableStreamTTFT()
			werr := upstream.StreamCaptureWithUsage(w, rc, model, func(comp *upstream.RawCompletion) {
				if comp != nil {
					tw.MarkFirstAt(comp.FirstTokenAt)
				}
				// 服务端统计只接受上游真实 usage；客户端估算只用于响应 compatibility。
				if comp.Usage != nil {
					callUsage = comp.Usage
				}
				storeChat()
				// 流式传输中定期保活
				h.cfg.Pool.PingKeepalive(acct.Name)
			}, usage)
			rc.Close()
			if werr != nil {
				log.Printf("chat stream account=%s error: %v", acct.Name, werr)
				switch {
				case isClientDisconnect(r.Context(), werr):
					callErr = "client disconnected"
				case isExplicitWAFBlockError(werr):
					// 流已开始，状态码无法再改；把上游失败留在流内，且不处罚账号。
					callErr = streamFailureMessage
					log.Printf("upstream WAF block account=%s after stream start: %s", acct.Name, truncateMsg(werr.Error(), 160))
				case isGatewayTransientError(werr):
					// APIG/WAF 平台抖动与账号无关，换账号也是同样结果。
					callErr = streamFailureMessage
					logGatewayTransient(acct.Name, werr)
				case upstreamUnavailableReason(werr) == modelAccessDeniedReason:
					callErr = streamFailureMessage
					markUnusable(acct.UID, model, modelAccessDeniedReason)
				case !upstream.IsRequestParamError(werr):
					callErr = streamFailureMessage
					h.cfg.Pool.NoteError(acct.Name, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
				default:
					callErr = streamFailureMessage
				}
			} else {
				callOK = true
				markUsable(acct.UID, model)
				h.cfg.Pool.NoteSuccess(acct.Name)
			}
			releaseSlot()
			return
		}

		tw.MarkFirstAt(comp.FirstTokenAt)
		markUsable(acct.UID, model)
		releaseSlot()

		content, finish := comp.Content, comp.Finish
		calls := fromUpstreamToolCalls(comp.ToolCalls)
		// 原生 tool_calls 是 GLM-5.2 的主路径。仅保留文本协议解析作为
		// 旧模型/异常输出的兼容兜底，并同时检查 reasoning_content，
		// 避免模型把工具 JSON 放到思考通道时错误以 stop 结束。
		if toolsOn && len(calls) == 0 {
			if c, cleanContent, found := toolResponse(comp.Content + "\n" + comp.Reasoning); found {
				calls = c
				assignCallIDs(calls)
				content = cleanContent
				finish = "tool_calls"
			}
		}
		if len(calls) > 0 {
			finish = "tool_calls"
		}
		storeChat()
		h.cfg.Pool.NoteSuccess(acct.Name)

		if comp.Usage != nil {
			callUsage = comp.Usage
		}
		callOK = true
		writeJSON(w, http.StatusOK, buildCompletion(model, comp.Reasoning, content, calls, finish, chatID, usageEstimate(msgs, comp)))
		return
	}
	if lastErr == nil && modelAccessErr != nil {
		writeOpenAIError(w, http.StatusNotFound, "model_not_available",
			"model "+model+" is not available: "+truncateMsg(modelAccessErr.Error(), 200))
		return
	}
	msg := "all accounts unavailable (disabled/cooldown)"
	if lastErr != nil {
		msg += ": " + lastErr.Error()
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account", msg)
}

// buildUpstreamMessages 把 OpenAI 消息原生映射为 CodeArts V2 chat-completions。
// Chat-Id/Session-Id 只做亲和与缓存；多轮语义仍由完整 messages 承载。
func buildUpstreamMessages(req *chatRequest, toolsOn bool) []upstream.ChatMessage {
	_ = toolsOn // 保留参数以稳定内部调用面；工具 schema 由 ChatOptions 原生传递。
	keepCalls, keepResults := pairedToolMessages(req.Messages)
	out := make([]upstream.ChatMessage, 0, len(req.Messages))
	for i, m := range req.Messages {
		switch m.Role {
		case "system", "developer":
			out = append(out, upstream.ChatMessage{Role: "system", Content: m.Text})
		case "user":
			if len(m.ContentParts) > 0 {
				parts := make([]map[string]any, 0, len(m.ContentParts))
				for _, p := range m.ContentParts {
					switch p.Type {
					case "image_url":
						parts = append(parts, map[string]any{
							"type":      "image_url",
							"image_url": map[string]any{"url": p.ImageURL},
						})
					default:
						parts = append(parts, map[string]any{
							"type": "text",
							"text": p.Text,
						})
					}
				}
				out = append(out, upstream.ChatMessage{Role: "user", Content: parts})
			} else {
				out = append(out, upstream.ChatMessage{Role: "user", Content: m.Text})
			}
		case "assistant":
			reasoning := m.ReasoningContent
			wire := upstream.ChatMessage{Role: "assistant", Content: m.Text, ReasoningContent: &reasoning}
			if keepCalls[i] {
				for _, c := range m.ToolCalls {
					wire.ToolCalls = append(wire.ToolCalls, upstream.ChatToolCall{
						ID: c.ID, Type: "function",
						Function: upstream.ChatToolFunction{Name: c.Name, Arguments: c.Arguments},
					})
				}
				if m.Text == "" {
					wire.Content = nil
				}
			}
			out = append(out, wire)
		case "tool":
			if keepResults[i] {
				content := m.Text
				if content == "" {
					content = "(no output)"
				}
				out = append(out, upstream.ChatMessage{
					Role: "tool", Content: content, ToolCallID: m.ToolCallID, Name: m.Name,
				})
			}
		}
	}
	return out
}

// pairedToolMessages 只保留完整成对的 assistant.tool_calls + tool results。
// CodeArts 会对孤儿或部分成对的工具历史返回 400，并使后续每轮持续失败。
func pairedToolMessages(messages []openAIMessage) (map[int]bool, map[int]bool) {
	resultIndex := make(map[string]int)
	for i, m := range messages {
		if m.Role == "tool" && m.ToolCallID != "" {
			resultIndex[m.ToolCallID] = i
		}
	}
	keepCalls := make(map[int]bool)
	keepResults := make(map[int]bool)
	for i, m := range messages {
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		complete := true
		for _, c := range m.ToolCalls {
			if c.ID == "" {
				complete = false
				break
			}
			if _, ok := resultIndex[c.ID]; !ok {
				complete = false
				break
			}
		}
		if !complete {
			continue
		}
		keepCalls[i] = true
		for _, c := range m.ToolCalls {
			keepResults[resultIndex[c.ID]] = true
		}
	}
	return keepCalls, keepResults
}

// nativeTools validates function definitions and preserves a named choice by
// exposing only that function to the upstream, whose tool_choice accepts strings.
func nativeTools(tools []map[string]any, choice toolChoiceOpenAI) ([]map[string]any, error) {
	for i, tool := range tools {
		if tool["type"] != "function" {
			return nil, fmt.Errorf("tools[%d].type must be function", i)
		}
		fn, ok := tool["function"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("tools[%d].function must be an object", i)
		}
		name, _ := fn["name"].(string)
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("tools[%d].function.name must be a non-empty string", i)
		}
	}
	if choice.Mode != "function" {
		return tools, nil
	}
	var selected map[string]any
	for _, tool := range tools {
		fn, ok := tool["function"].(map[string]any)
		if !ok || fn["name"] != choice.Function {
			continue
		}
		if selected != nil {
			return nil, fmt.Errorf("tool_choice function %q is defined more than once", choice.Function)
		}
		selected = tool
	}
	if selected == nil {
		return nil, fmt.Errorf("tool_choice function %q is not defined in tools", choice.Function)
	}
	return []map[string]any{selected}, nil
}

func nativeToolChoice(choice toolChoiceOpenAI) any {
	switch choice.Mode {
	case "none", "required":
		return choice.Mode
	case "function":
		// CodeArts InferHub only accepts string-form tool_choice; the object form
		// is rejected with InferHub.001001005.400 param invalid (measured 2026-10-06).
		// nativeTools limits the tools to the named function, so "required"
		// preserves the client's forced-function constraint.
		return "required"
	default:
		return "auto"
	}
}

func fromUpstreamToolCalls(calls []upstream.ChatToolCall) []openAIToolCall {
	out := make([]openAIToolCall, 0, len(calls))
	for _, c := range calls {
		out = append(out, openAIToolCall{ID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments})
	}
	assignCallIDs(out)
	return out
}

func usageEstimate(msgs []upstream.ChatMessage, comp *upstream.RawCompletion) map[string]any {
	if comp.Usage != nil {
		return comp.Usage
	}
	var pt int
	for _, m := range msgs {
		switch content := m.Content.(type) {
		case string:
			pt += len([]rune(content))/4 + 1
		default:
			raw, _ := json.Marshal(content)
			pt += len([]rune(string(raw)))/4 + 1
		}
	}
	ct := (len([]rune(comp.Content))+len([]rune(comp.Reasoning)))/4 + 1
	return map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct}
}

// buildCompletion 组装非流式响应。
func buildCompletion(model, reasoning, content string, calls []openAIToolCall, finish, chatID string, usage map[string]any) map[string]any {
	message := map[string]any{"role": "assistant"}
	if len(calls) > 0 {
		message["tool_calls"] = toOpenAIToolCalls(calls)
		if content == "" {
			message["content"] = nil
		} else {
			message["content"] = content
		}
	} else {
		message["content"] = content
	}
	if reasoning != "" {
		message["reasoning_content"] = reasoning
	}
	resp := map[string]any{
		"id":      fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano()),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
		"chat_id": chatID,
	}
	if usage != nil {
		resp["usage"] = usage
	}
	return resp
}

// handleUpstreamError 记录错误并决定是否处罚账号。
// 返回 true 表示这是「模型对这个账号不可用」的模型级错误：调用方应立即结束
// 轮转并向客户端返回明确错误（换账号也是同样的结果）。
func (h *Handler) handleUpstreamError(acct *pool.Account, model string, err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if upstream.IsRequestParamError(err) {
		return false
	}
	// 平台级错误可能以 HTTP 错误（ApiError）或 SSE 内嵌错误（UpstreamError）
	// 两种载体出现；必须在任何账号/模型处罚之前用 typed error 统一识别。
	if isGatewayTransientError(err) {
		logGatewayTransient(acct.Name, err)
		return false
	}
	var ae *upstream.ApiError
	if !errors.As(err, &ae) {
		var ue *upstream.UpstreamError
		if errors.As(err, &ue) {
			ae = ue.APIError()
		}
	}
	if ae != nil {
		// 「模型对这个账号不可用」是账号能力问题，不是账号故障，必须在状态码分支
		// **之前**判断：not registered / benefit not found 会被嵌入错误包装成
		// 5xx，落到下面的 `ae.Status >= 500` 就把健康账号冷却 10 分钟。
		if reason := upstreamUnavailableReason(err); reason != "" {
			markUnusable(acct.UID, model, reason)
			log.Printf("model unusable account=%s model=%s: %s", acct.Name, model, reason)
			return true
		}
		switch {
		case ae.Status == 401 || ae.Code == 401:
			h.cfg.Pool.Disable(acct.Name, "401 "+ae.Message)
		case ae.Status == 429:
			h.cfg.Pool.Cooldown(acct.Name, pool.CoolSoft, h.cfg.SoftCooldown, ae.Error())
		case ae.Status == 400 && isConcurrentLimitError(ae.Message):
			// 并发会话上限（TM.00001041）是瞬时错误：上游会话槽位会被其他请求释放，
			// 不冷却账号——池的并发锁已防止过载，冷却反而误伤后续请求。
			log.Printf("upstream concurrent limit (transient) account=%s msg=%s", acct.Name, truncateMsg(ae.Message, 80))
		case ae.Status >= 500:
			h.cfg.Pool.Cooldown(acct.Name, pool.CoolErr, h.cfg.ErrCooldown, ae.Error())
		default:
			h.cfg.Pool.NoteError(acct.Name, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
		}
		return false
	}
	h.cfg.Pool.NoteError(acct.Name, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
	return false
}

func isClientDisconnect(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	return errors.Is(err, context.Canceled)
}

// isConcurrentLimitError 判断是否为上游并发会话上限错误（瞬时、可重试）。
func isConcurrentLimitError(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "tm.00001041") || strings.Contains(low, "并发会话")
}

func isQueueLimitError(err *upstream.ApiError) bool {
	if err == nil {
		return false
	}
	if err.Status == http.StatusTooManyRequests {
		return true
	}
	low := strings.ToLower(err.Message)
	return (err.Status == http.StatusBadRequest && isConcurrentLimitError(low)) ||
		strings.Contains(low, "inferhub.modelarts.81111.429") ||
		strings.Contains(low, "tpm limit")
}

// upstreamErrorText 提取 typed 上游错误的可判定文本。
// 只认 ApiError / UpstreamError，避免把任意网络错误文本误判为平台级响应。
func upstreamErrorText(err error) (string, bool) {
	var apiErr *upstream.ApiError
	if errors.As(err, &apiErr) {
		return apiErr.Message, true
	}
	var streamErr *upstream.UpstreamError
	if errors.As(err, &streamErr) {
		return strings.TrimSpace(streamErr.Code + " " + streamErr.Msg), true
	}
	return "", false
}

// isExplicitWAFBlockMessage 只匹配线上实测到的 CloudWAF 风控页签名：
// InferHub.MaaS.003002002.502 且正文带 CloudWAF 或「访问被拦截」。
func isExplicitWAFBlockMessage(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "inferhub.maas.003002002.502") &&
		(strings.Contains(low, "cloudwaf") || strings.Contains(msg, "访问被拦截"))
}

// isAuthAPIError 识别 typed ApiError 的 401。
// 401 是账号级 auth 结论，必须优先于任何平台文本分类，仍走原有 Disable 分支。
func isAuthAPIError(err error) bool {
	var apiErr *upstream.ApiError
	return errors.As(err, &apiErr) && (apiErr.Status == 401 || apiErr.Code == 401)
}

// isExplicitWAFBlockError 识别 typed 上游错误里的显式 WAF 拦截。
func isExplicitWAFBlockError(err error) bool {
	if isAuthAPIError(err) {
		return false
	}
	msg, ok := upstreamErrorText(err)
	return ok && isExplicitWAFBlockMessage(msg)
}

// isGatewayTransientError 识别 typed 上游错误里的平台级抖动。
func isGatewayTransientError(err error) bool {
	if isAuthAPIError(err) {
		return false
	}
	msg, ok := upstreamErrorText(err)
	return ok && isGatewayTransientMessage(msg)
}

func logGatewayTransient(account string, err error) {
	msg, _ := upstreamErrorText(err)
	log.Printf("upstream gateway transient account=%s msg=%s", account, truncateMsg(msg, 160))
}

// isGatewayTransientMessage 识别华为平台侧的「与账号无关」抖动。
// 这类 5xx 与账号状态无关：换账号重试拿到的是一模一样的错误，因此既不能冷却
// 账号，也不能把模型标记为对该账号不可用（那会让模型被下架整整 30 分钟）。
//
// 目前覆盖两类（都是实测踩过的）：
//   - APIG 网关「接口不存在/未发布」：InferHub.APIG.0101.404
//   - 华为云 WAF 风控页：InferHub.MaaS.003002002.502 + CloudWAF HTML
//     （「访问被拦截！」，2026-12-01 01:19 / 01:38 两波把整池账号各冷却 10 分钟）
//
// 注意：WAF 虽然同属平台抖动，但它是本次请求的终点（见 isExplicitWAFBlockError），
// 调用方必须先判 WAF 再走普通轮转。
func isGatewayTransientMessage(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "inferhub.apig.0101.404") ||
		strings.Contains(low, "the api does not exist or has not been published") ||
		isExplicitWAFBlockMessage(msg)
}

func truncateMsg(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": "api_error", "code": code},
	})
}

// writeUpstreamFailure 直接把上游失败返回给客户端。
// 显式 WAF 拦截使用该路径：不轮转账号，状态码沿用 ApiError（SSE 内嵌错误默认 502）。
func writeUpstreamFailure(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	var ae *upstream.ApiError
	if errors.As(err, &ae) && ae.Status >= 400 && ae.Status <= 599 {
		status = ae.Status
	}
	writeOpenAIError(w, status, "upstream_error", truncateMsg(err.Error(), 300))
}

func randHex(n int) string {
	b := make([]byte, (n+1)/2)
	if _, err := crand.Read(b); err != nil {
		seed := fmt.Sprintf("%x", time.Now().UnixNano())
		for len(seed) < n {
			seed += seed
		}
		return seed[:n]
	}
	return hex.EncodeToString(b)[:n]
}

func validChatID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

const (
	convStickyTTL  = 24 * time.Hour
	convMaxEntries = 2000
)

type convDiskState struct {
	Chats   map[string]string    `json:"chats"`
	Conv    map[string]string    `json:"conv_acct,omitempty"`
	Updated map[string]time.Time `json:"updated,omitempty"`
}

func (h *Handler) noteConversationLocked(acctName, convID, chatID string) {
	h.chats[acctName] = chatID
	if convID == "" {
		return
	}
	now := time.Now()
	h.convAcct[convID] = acctName
	h.convUpdated[convID] = now

	for k, ts := range h.convUpdated {
		if now.Sub(ts) > convStickyTTL {
			delete(h.convUpdated, k)
			delete(h.convAcct, k)
		}
	}
	if len(h.convAcct) > convMaxEntries {
		type kv struct {
			k  string
			ts time.Time
		}
		list := make([]kv, 0, len(h.convAcct))
		for k := range h.convAcct {
			list = append(list, kv{k: k, ts: h.convUpdated[k]})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ts.Before(list[j].ts) })
		drop := len(list) - convMaxEntries
		for i := 0; i < drop; i++ {
			delete(h.convAcct, list[i].k)
			delete(h.convUpdated, list[i].k)
		}
	}
}

func (h *Handler) scheduleConvSaveLocked() {
	if h.cfg.ConvStateFile == "" {
		return
	}
	h.convDirty = true
	if h.convTimer != nil {
		return
	}
	h.convTimer = time.AfterFunc(2*time.Second, func() {
		h.FlushConversationState()
	})
}

func (h *Handler) loadChats() {
	if h.cfg.ConvStateFile == "" {
		return
	}
	raw, err := os.ReadFile(h.cfg.ConvStateFile)
	if err != nil {
		return
	}
	h.convMu.Lock()
	defer h.convMu.Unlock()
	var structured convDiskState
	if json.Unmarshal(raw, &structured) == nil && structured.Chats != nil {
		h.chats = structured.Chats
		now := time.Now()
		for k, v := range structured.Conv {
			ts := structured.Updated[k]
			if ts.IsZero() {
				ts = now
			}
			if now.Sub(ts) <= convStickyTTL {
				h.convAcct[k] = v
				h.convUpdated[k] = ts
			}
		}
		return
	}
	var legacy map[string]string
	if json.Unmarshal(raw, &legacy) == nil && legacy != nil {
		h.chats = legacy
	}
}

func (h *Handler) saveChats() {
	if h.cfg.ConvStateFile == "" {
		return
	}
	h.convMu.Lock()
	h.scheduleConvSaveLocked()
	h.convMu.Unlock()
}

// FlushConversationState 同步将已变更的会话亲和状态原子写入磁盘。
func (h *Handler) FlushConversationState() {
	if h.cfg.ConvStateFile == "" {
		return
	}
	h.convMu.Lock()
	if h.convTimer != nil {
		h.convTimer.Stop()
		h.convTimer = nil
	}
	if !h.convDirty {
		h.convMu.Unlock()
		return
	}
	snap := convDiskState{
		Chats:   make(map[string]string, len(h.chats)),
		Conv:    make(map[string]string, len(h.convAcct)),
		Updated: make(map[string]time.Time, len(h.convUpdated)),
	}
	for k, v := range h.chats {
		snap.Chats[k] = v
	}
	for k, v := range h.convAcct {
		snap.Conv[k] = v
	}
	for k, v := range h.convUpdated {
		snap.Updated[k] = v
	}
	h.convDirty = false
	h.convMu.Unlock()

	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return
	}
	h.convSaveMu.Lock()
	defer h.convSaveMu.Unlock()
	if dir := filepath.Dir(h.cfg.ConvStateFile); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o700)
	}
	if err := os.WriteFile(h.cfg.ConvStateFile+".tmp", raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(h.cfg.ConvStateFile+".tmp", h.cfg.ConvStateFile)
}
