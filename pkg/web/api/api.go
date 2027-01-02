package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/render"
	"github.com/ulule/limiter/v3"
	"github.com/ulule/limiter/v3/drivers/middleware/stdlib"
	limitRedis "github.com/ulule/limiter/v3/drivers/store/redis"

	staffio "github.com/liut/staffio-client"

	"github.com/liut/morign/pkg/models/aigc"
	"github.com/liut/morign/pkg/models/mcps"
	"github.com/liut/morign/pkg/services/agent"
	"github.com/liut/morign/pkg/services/i18n"
	"github.com/liut/morign/pkg/services/llm"
	"github.com/liut/morign/pkg/services/stores"
	"github.com/liut/morign/pkg/services/tools"
	"github.com/liut/morign/pkg/services/turns"
	"github.com/liut/morign/pkg/settings"
	"github.com/liut/morign/pkg/web/resp"
	"github.com/liut/morign/pkg/web/routes"
)

var handles = []handleIn{}

type haFunc func(a *api) http.HandlerFunc

type handleIn struct {
	auth   bool
	method string
	path   string
	rid    string
	hafn   haFunc
}

func regHI(auth bool, method string, path string, rid string, hafn haFunc) {
	handles = append(handles, handleIn{auth, method, path, rid, hafn})
}

// nolint
type api struct {
	sto stores.Storage

	llm      llm.Client
	preset   aigc.Preset
	toolreg  *tools.Registry
	toolExec *agent.ToolExecutor
	rnr      *Runner
	// chain 候选链状态持有者。Web 与所有频道共享同一个实例，
	// 冷却窗口与不可用标记在进程内一致。
	chain *agent.ModelChain

	// turns 异步轮次 worker（提交/消费分离路径）。
	turns *turns.Worker
	// streams 事件流并发上限闸（按用户）。
	streams *streamLimiter
}

// startedAPI 供 main 在路由装配后启动 worker（进程生命周期归 main 的 wctx）。
var startedAPI *api

// StartTurns 启动轮次 worker 与事件日志保留期扫描；需在路由装配后调用。
func StartTurns(ctx context.Context) {
	if startedAPI == nil {
		return
	}
	a := startedAPI
	a.turns = turns.New(convoTurnStore{a.sto.Convo()}, a.sto.Convo(), &turnRunner{a}, turns.Options{
		Timeout:       settings.Current.TurnTimeout,
		MaxConcurrent: settings.Current.TurnConcurrency,
		Logger:        logger(),
	})
	go func() {
		if err := a.turns.Run(ctx); err != nil {
			logger().Error("turns worker exited with error", "err", err)
		}
	}()
	go a.retentionLoop(ctx)
}

// retentionLoop 每小时删除超过保留期的终态轮次事件行。
func (a *api) retentionLoop(ctx context.Context) {
	retention := settings.Current.TurnEventRetention
	if retention <= 0 {
		retention = 7 * 24 * time.Hour
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := a.sto.Convo().DeleteTerminalTurnEventsBefore(ctx, time.Now().Add(-retention))
			if err != nil {
				logger().Warn("turn event retention sweep failed", "err", err)
			} else if n > 0 {
				logger().Info("turn event retention sweep", "deleted", n)
			}
		}
	}
}

func init() {
	routes.Register("api", routes.StrapFunc(strap))
}

func strap(r chi.Router) {
	a := newapi(stores.Sgt())
	startedAPI = a
	a.Strap(r)
}

func newapi(sto stores.Storage) *api {
	preset, _ := stores.LoadPreset()

	if len(settings.Current.BusPrefix) == 0 {
		settings.Current.BusPrefix = staffio.GetPrefix()
	}

	// 初始化 OAuth MCP 配置
	var opts = []tools.RegistryOption{
		tools.WithClientInfo(settings.Current.Name, settings.Version()),
	}

	toolreg := tools.NewRegistry(sto, opts...)
	toolreg.ApplyToolDescriptions(preset.Tools)

	// setup shell sandbox MCP
	if settings.Current.StrataMCPURL != "" {
		sb := mcps.ServerBasic{
			TransType:  mcps.TransTypeStreamable,
			Name:       "strata",
			URL:        settings.Current.StrataMCPURL,
			HeaderCate: mcps.HeaderCateOwnerID + mcps.HeaderCateSessionID,
		}
		sb.HeaderFunc = stores.HeaderFuncFor(sb.HeaderCate)
		if err := toolreg.AddServer(context.Background(), &sb); err != nil {
			logger().Info("add strata mcp server fail", "err", err)
		}
	}

	// 加载已激活的 MCP Servers
	if err := toolreg.LoadServers(context.Background(), sto); err != nil {
		logger().Warn("failed to load MCP servers", "err", err)
	}

	// load LLM Client with interact config
	llmClient, err := stores.NewLLMClient(&settings.Current.Interact)
	if err != nil {
		logger().Error("create llm interact client failed", "err", err)
		os.Exit(1)
	}
	return &api{
		sto:      sto,
		llm:      llmClient,
		preset:   preset,
		toolreg:  toolreg,
		toolExec: newToolExecutor(toolreg, sto.Convo()),
		rnr:      newRunner(stores.NewSessionStore(sto), stores.NewHistoryStore(sto)),
		chain:    buildModelChain(llmClient, settings.Current),
		streams:  newStreamLimiter(),
	}
}

// buildModelChain 构造候选链状态持有者。
//
// 候选 0 是主模型：复用已构造好的 client，不另造一份。备用候选按编号顺序构造，
// 构造失败的槽位跳过而不是让进程退出——一个备用不可用不该拖垮整个服务。
//
// 无论有没有备用候选都构造持有者：持有者非 nil 但链长为 1 时仍有退避重试，
// 这与 CLI 的 nil 路径（不重试）语义不同。
func buildModelChain(primary llm.Client, cfg *settings.Config) *agent.ModelChain {
	candidates := []agent.ChainCandidate{{
		Client:   primary,
		Model:    cfg.Interact.Model,
		Provider: cfg.Interact.Type,
	}}

	// 生效的候选是已配置的前缀：编号从 1 连续，某一级缺失则其后整队失效。
	active := cfg.FallbackCandidates()
	if configured := countConfiguredSlots(cfg.FallbackSlots()); configured > len(active) {
		logger().Warn("fallback chain has gap: later slots ignored",
			"active", len(active), "configured", configured)
	}
	for _, cand := range stores.NewFallbackCandidates(active) {
		candidates = append(candidates, agent.ChainCandidate{
			Client:   cand.Client,
			Model:    cand.Model,
			Provider: cand.Provider,
		})
	}

	params := agent.ChainParams{
		MaxRetries:    cfg.FallbackMaxRetries,
		BackoffBase:   time.Duration(cfg.FallbackBackoffBaseMS) * time.Millisecond,
		BackoffFactor: cfg.FallbackBackoffFactor,
		BackoffMax:    time.Duration(cfg.FallbackBackoffMaxMS) * time.Millisecond,
		Cooldown:      time.Duration(cfg.FallbackCooldownSeconds) * time.Second,
		QuotaCooldown: time.Duration(cfg.FallbackQuotaCooldownSeconds) * time.Second,
		ChainCooldown: time.Duration(cfg.FallbackChainCooldownSeconds) * time.Second,
	}

	// 装配结果说出来：生效的链长与每一级的模型、供应商。
	// 槽位内层键名是 MORIGN_FALLBACK_<N>_APIKEY，与主模型的 API_KEY 拼写不同，
	// 照主模型写法配会得到一条空链而不自知——这条日志是唯一的提示。
	for i, c := range candidates {
		logger().Info("model chain candidate", "index", i, "model", c.Model, "provider", c.Provider)
	}
	logger().Info("model chain ready", "length", len(candidates))

	return agent.NewModelChain(candidates, params)
}

// countConfiguredSlots 统计已配置的槽位数。
func countConfiguredSlots(slots []settings.FallbackSlot) int {
	n := 0
	for _, s := range slots {
		if s.Configured() {
			n++
		}
	}
	return n
}

// Strap 注册路由到 chi.Router
func (a *api) Strap(router chi.Router) {

	// init MCP for OAuth2
	if settings.Current.OAuthPathMCP != "" {
		sb := mcps.ServerBasic{
			TransType:  mcps.TransTypeStreamable,
			Name:       settings.Current.GetOAuthName(),
			URL:        staffio.GetPrefix() + settings.Current.OAuthPathMCP,
			HeaderCate: mcps.HeaderCateAuthorization,
		}
		sb.HeaderFunc = stores.HeaderFuncFor(sb.HeaderCate)
		if err := a.toolreg.AddServer(context.Background(), &sb); err != nil {
			logger().Info("add oauth mcp server fail", "err", err)
		}
	}

	// OAuth2 state store
	staffio.RegisterStateStore(a.sto.State())
	staffio.RegisterVerifierStore(a.sto.Verifier())

	// setup routes

	// staffio 认证路由
	router.Get(authLoginPath, staffio.LoginHandler)
	router.Get(authLogoutPath, handleLogout)
	router.Method(http.MethodGet, authCallbackPath, (&staffio.CodeCallback{
		OnTokenGot: a.handleTokenGot,
	}).Handler())

	// 限流器初始化
	rate, err := limiter.NewRateFromFormatted(settings.Current.AskRateLimit)
	if err != nil {
		logger().Error("settings failed", "err", err)
		os.Exit(1)
	}
	store, err := limitRedis.NewStoreWithOptions(stores.SgtRC(), limiter.StoreOptions{
		Prefix: "chat-lr-",
	})
	if err != nil {
		logger().Error("limiter with redis option failed", "err", err)
		os.Exit(1)
	}
	replLK := strings.NewReplacer("/", "")
	instance := limiter.New(store, rate)
	middleware := stdlib.NewMiddleware(instance,
		stdlib.WithErrorHandler(func(w http.ResponseWriter, r *http.Request, err error) {
			logger().Warn("failed on", "uri", r.RequestURI, "err", err)
		}),
		stdlib.WithKeyGetter(func(r *http.Request) string {
			return fmt.Sprintf("%s:%s",
				limiter.GetIPWithMask(r, limiter.Options{
					TrustForwardHeader: true,
				}).String(),
				replLK.Replace(r.RequestURI))
		}),
	)

	router.Route(settings.Current.APIPrefix, func(r chi.Router) {
		r.Use(i18nMiddleware)            // 请求语言一次解析入 ctx
		r.Use(OAuthTokenMiddleware(nil)) // OAuth token 注入 context

		r.Get("/ping", ping)

		// 遍历 handles 注册路由
		pr := r.With(routes.AuthMw(false))
		for _, hi := range handles {
			if hi.auth {
				if len(hi.rid) > 0 {
					pr.With(a.authPerm(hi.rid)).Method(hi.method, hi.path, hi.hafn(a))
				} else {
					pr.Method(hi.method, hi.path, hi.hafn(a))
				}
			} else {
				r.Method(hi.method, hi.path, hi.hafn(a))
			}
		}
		// 限流
		limited := pr.With(middleware.Handler)
		limited.Post("/chat", a.postChat)
		limited.Post("/chat-{suffix}", a.postChat)
		limited.Post("/turns", a.postTurn)
	})

	// 初始化平台适配器（HTTP webhook 回调等）
	if err := InitChannels(router, &a.preset, a.sto, a.llm, a.toolreg, a.chain); err != nil {
		logger().Warn("init channels failed", "err", err)
	}

}

// i18nMiddleware 把请求归一语言码写入 ctx，供文案取串、prompt 与标题
// 语言指令使用；每请求解析一次，下游不再接触 *http.Request。
func i18nMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := i18n.Lookup(r)
		next.ServeHTTP(w, r.WithContext(i18n.ContextWithCode(r.Context(), code)))
	})
}

func (a *api) authPerm(permID string) func(next http.Handler) http.Handler {
	// TODO:
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !stores.IsKeeper(r.Context()) {
				w.WriteHeader(403)
				logger().Info("no permission", "id", permID,
					"method", r.Method, "uri", r.RequestURI)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// @Summary API health check
// @Description API health check
// @Produce plain
// @Success 200 {string} pong
// @Router /api/m1/ping [get]
func ping(w http.ResponseWriter, r *http.Request) {
	w.Write([]byte("pong")) //nolint
}

// success 成功响应
func success(w http.ResponseWriter, r *http.Request, result any) {
	resp.Ok(w, r, result)
}

// fail 失败响应
func fail(w http.ResponseWriter, r *http.Request, code int, args ...any) {
	resp.Fail(w, r, code, args...)
}

// dtResult 构建分页结果
func dtResult(data any, total int) *resp.ResultData {
	return &resp.ResultData{
		Data:  data,
		Total: total,
	}
}

// apiFail 失败响应
func apiFail(w http.ResponseWriter, r *http.Request, status int, err any) {
	res := render.M{
		"status": status,
		"error":  err,
	}
	switch ret := err.(type) {
	case error:
		res["message"] = ret.Error()
	case fmt.Stringer:
		res["message"] = ret.String()
	case string, *string, []byte:
		res["message"] = ret
	}
	render.JSON(w, r, res)
}

// apiFailLLM 模型调用失败的响应。
//
// 文案查类别码表，不透传上游错误串：上游串里可能带着端点与凭据片段，
// 对用户也没有意义。code 仍是归一化类别码，前端据此分流。
func apiFailLLM(w http.ResponseWriter, r *http.Request, status int, err error) {
	code := llmErrorCode(err)
	render.JSON(w, r, render.M{
		"status":  status,
		"code":    code,
		"message": llmErrorText(code, langFrom(r.Context())),
	})
}

// apiOk 成功响应
func apiOk(w http.ResponseWriter, r *http.Request, args ...any) {
	res := &ResultData{}
	if len(args) > 0 && args[0] != nil {
		res.Data = args[0]
		if len(args) > 1 {
			if c, ok := args[1].(int); ok {
				res.Total = c
			}
		}
	}

	render.JSON(w, r, res)
}

// nolint
func idResult(id any) *resp.ResultID {
	return &resp.ResultID{ID: id}
}

type Done = resp.Done
type Failure = resp.Failure
type ResultData = resp.ResultData
type ResultID = resp.ResultID

type M = render.M
