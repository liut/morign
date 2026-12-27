package agent

import (
	"log/slog"
	"math"
	"math/rand"
	"sync"
	"time"

	"github.com/liut/morign/pkg/services/llm"
)

// ChainCandidate 候选链上的一级：可用的 client 及其标识。
// 候选 0 恒为主模型。
type ChainCandidate struct {
	Client   llm.Client
	Model    string
	Provider string
}

// ChainParams 候选链的重试、退避与冷却参数。
type ChainParams struct {
	MaxRetries    int           // 每候选的重试次数
	BackoffBase   time.Duration // 退避基数
	BackoffFactor float64       // 退避倍数
	BackoffMax    time.Duration // 单次退避上限

	Cooldown      time.Duration // 主模型短冷却
	QuotaCooldown time.Duration // 额度耗尽长冷却
	ChainCooldown time.Duration // 候选链耗尽短冷却
}

// Action 一次失败上报后的下一步动作。
type Action int

const (
	// ActionRetry 重试同一候选。
	ActionRetry Action = iota
	// ActionSwitch 换到下一级候选。
	ActionSwitch
	// ActionTerminate 终止本次请求。
	ActionTerminate
)

// AcquireResult 一次候选获取的结果。
type AcquireResult struct {
	// Candidate 本次该用的候选，FastFail 时为 nil。
	Candidate *ChainCandidate
	// Index 候选在链上的序号。
	Index int
	// Epoch 状态代次，上报失败时带回。
	Epoch uint64
	// ServedByFallback 本次是否由非主候选服务。
	ServedByFallback bool
	// FastFail 链耗尽短冷却生效，本次请求直接快速失败。
	FastFail bool
}

// FailureInput 一次失败上报的输入。
type FailureInput struct {
	// Category 归一化失败类别。
	Category llm.ErrorCategory
	// RetryAfter 上游建议的重试间隔，0 表示未给出。
	RetryAfter time.Duration
	// Epoch 上报方持有的状态代次。落后于当前值的上报只更新不可用标记。
	Epoch uint64
	// Attempts 本候选已尝试的次数（含本次失败）。
	Attempts int
	// Produced 本次尝试是否已产出可见增量。已产出内容的失败不重试同一候选：
	// 重试会把同一条回答的前缀再次推给用户。
	Produced bool
}

// FailureResult 一次失败上报的结果。
type FailureResult struct {
	// Action 下一步动作。
	Action Action
	// NextIndex 下一级候选的序号，Action 为 ActionSwitch 时有效。
	NextIndex int
	// Candidate 下一级候选，Action 为 ActionSwitch 时有效。
	Candidate *ChainCandidate
	// Epoch 当前的代次，调用方在下一次上报时带回。
	Epoch uint64
	// Backoff 退避等待时长，Action 为 ActionRetry 时有效。
	Backoff time.Duration
}

// RestoreResult 主模型恢复的结果。
type RestoreResult struct {
	// Restored 本次是否发生恢复（此前处于降级状态且主模型成功）。
	Restored bool
	// From 恢复前服务的候选。
	From *ChainCandidate
}

// ModelChain 进程级的候选链状态持有者。
//
// 状态分两层：进程级共享（持锁）只有主模型冷却截止时间、当前降级候选指针、
// 是否处于降级状态、已标记不可用的候选集合、链耗尽短冷却截止时间与 epoch；
// 请求级局部状态（当前候选序号、本候选重试次数、本次模型调用内的上游调用数）
// 由调用方持有，放在 AgentLoop 每次 Run 的局部作用域里。
type ModelChain struct {
	mu         sync.Mutex
	candidates []ChainCandidate
	params     ChainParams
	now        func() time.Time

	cooldownUntil time.Time    // 主模型冷却截止时间
	fallbackIdx   int          // 当前降级候选指针，-1 表示未停在备用候选上
	unavailable   map[int]bool // 已标记不可用的候选（仅备用候选）
	chainCooldown time.Time    // 链耗尽短冷却截止时间
	epoch         uint64       // 状态代次，仅在主模型冷却置位时递增
}

// degraded 当前是否处于降级状态：链路已停在某个备用候选上。
//
// 与冷却窗口解耦：400 类失败也会切到备用候选（该请求用备用服务），但主模型
// 本身没有不可用，冷却窗口不置位——下一次请求照常先试主模型。
func (c *ModelChain) degraded() bool {
	return c.fallbackIdx >= 1
}

// NewModelChain 构造候选链状态持有者。candidates[0] 恒为主模型，
// 其余为按优先级排列的备用候选；链长为 1 表示没有备用候选。
func NewModelChain(candidates []ChainCandidate, params ChainParams) *ModelChain {
	if len(candidates) == 0 {
		// 链长为 0 的状态不存在：候选 0 永远是主模型。
		candidates = []ChainCandidate{{}}
	}
	return &ModelChain{
		candidates: candidates,
		params:     params,
		now:        time.Now,
		fallbackIdx: -1,
		unavailable: make(map[int]bool),
	}
}

// SetClock 注入时间源，供测试推进冷却窗口。
func (c *ModelChain) SetClock(now func() time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

// Len 返回链长（含主模型）。链长为 1 表示没有备用候选。
func (c *ModelChain) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.candidates)
}

// HasFallback 是否有备用候选。
func (c *ModelChain) HasFallback() bool {
	return c.Len() > 1
}

// Budget 返回一次模型调用内的上游调用预算：每候选尝试预算 × 链长。
//
// 预算按单次模型调用计数，不跨 agent 轮次累计：一个带多轮工具调用的正常对话
// 不该被降级放大判成预算耗尽。
func (c *ModelChain) Budget() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return (c.params.MaxRetries + 1) * len(c.candidates)
}

// CandidateAt 返回指定序号的候选。
func (c *ModelChain) CandidateAt(idx int) *ChainCandidate {
	c.mu.Lock()
	defer c.mu.Unlock()
	if idx < 0 || idx >= len(c.candidates) {
		return nil
	}
	cand := c.candidates[idx]
	return &cand
}

// Acquire 决定本次请求该用哪个候选。
//
// 冷却窗口生效时用当前降级候选指针（跳过其中已标记不可用的候选；指针为空时
// 取候选列表里第一个未被标记不可用的非主候选）；否则用主模型。
// 链耗尽短冷却生效时直接返回快速失败。
func (c *ModelChain) Acquire() AcquireResult {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()

	if now.Before(c.chainCooldown) {
		return AcquireResult{Index: -1, Epoch: c.epoch, FastFail: true}
	}

	// 没有备用候选时恒用主模型：冷却窗口没有承接方。
	if len(c.candidates) == 1 {
		return AcquireResult{Candidate: &c.candidates[0], Index: 0, Epoch: c.epoch}
	}

	if now.Before(c.cooldownUntil) {
		if idx := c.pickFallbackLocked(); idx >= 0 {
			return AcquireResult{
				Candidate:        &c.candidates[idx],
				Index:            idx,
				Epoch:            c.epoch,
				ServedByFallback: true,
			}
		}
		// 所有备用候选都已被标记不可用，主模型又在冷却中：无路可走。
		return AcquireResult{Index: -1, Epoch: c.epoch, FastFail: true}
	}

	return AcquireResult{Candidate: &c.candidates[0], Index: 0, Epoch: c.epoch}
}

// pickFallbackLocked 取当前该用的备用候选：优先用降级指针，指针为空或已被
// 标记不可用时取第一个未被标记不可用的非主候选。调用方须持锁。
func (c *ModelChain) pickFallbackLocked() int {
	if c.fallbackIdx >= 0 && c.fallbackIdx < len(c.candidates) && !c.unavailable[c.fallbackIdx] {
		return c.fallbackIdx
	}
	for i := 1; i < len(c.candidates); i++ {
		if !c.unavailable[i] {
			return i
		}
	}
	return -1
}

// ReportFailure 上报一次失败，返回下一步动作。
//
// 状态更新与决策在同一临界区内完成，避免并发请求观察到半更新的状态。
func (c *ModelChain) ReportFailure(idx int, in FailureInput) FailureResult {
	c.mu.Lock()
	defer c.mu.Unlock()

	stale := in.Epoch < c.epoch
	next := func(r FailureResult) FailureResult {
		if stale {
			// 过期的上报继续携带旧代次：它对共享状态的视图已过时。
			r.Epoch = in.Epoch
		} else {
			r.Epoch = c.epoch
		}
		return r
	}

	// 只有主模型自身的失败才设置主模型冷却，且仅限模型侧不可用的失败类别。
	if idx == 0 && len(c.candidates) > 1 && setsCooldown(in.Category) && !stale {
		c.setCooldownLocked(c.now(), in.Category)
	}

	// 取消是 R6 的唯一例外：不重试也不降级。
	if in.Category == llm.CategoryCanceled {
		return next(FailureResult{Action: ActionTerminate})
	}

	// 额度耗尽与限流立即换候选，不参与重试：重试不会让额度回来。
	if !retriable(in.Category) {
		return next(c.giveUpLocked(idx, in.Category, stale))
	}

	// 上游要求的等待超过单次退避上限时不等了，直接换候选：
	// 等一个超出容忍度的间隔再重试，多半还是同样的失败。
	if in.RetryAfter > c.params.BackoffMax && in.RetryAfter > 0 {
		return next(c.giveUpLocked(idx, in.Category, stale))
	}

	// 已产出内容的尝试不重试同一候选。
	if in.Produced {
		return next(c.giveUpLocked(idx, in.Category, stale))
	}

	// 重试耗尽后才换候选。
	if in.Attempts <= c.params.MaxRetries {
		return next(FailureResult{
			Action:  ActionRetry,
			Backoff: c.backoffLocked(in.Attempts, in.RetryAfter),
		})
	}

	return next(c.giveUpLocked(idx, in.Category, stale))
}

// giveUpLocked 放弃当前候选：打标并换到下一级；链上没有下一级时终止。
func (c *ModelChain) giveUpLocked(idx int, category llm.ErrorCategory, stale bool) FailureResult {
	// 打标发生在放弃该候选时：首次检测即打标会把「重试后成功」的候选
	// 误标为永久不可用。打标只适用于备用候选——主模型一旦被打标就在进程
	// 存活期内永久不可用，与「冷却到期后自动回切」直接冲突。
	if idx > 0 && marksUnavailable(category) {
		c.markUnavailableLocked(idx, category)
	}

	next := c.nextCandidateLocked(idx)
	if next < 0 {
		return FailureResult{Action: ActionTerminate}
	}
	// 落后的失败上报不推进降级指针：更新的状态已经决定了当前服务方。
	if !stale {
		c.fallbackIdx = next
	}
	slog.Info("model fallback switched",
		"from_index", idx,
		"from_model", c.candidates[idx].Model,
		"from_provider", c.candidates[idx].Provider,
		"to_index", next,
		"to_model", c.candidates[next].Model,
		"to_provider", c.candidates[next].Provider,
		"reason", string(category))
	return FailureResult{
		Action:    ActionSwitch,
		NextIndex: next,
		Candidate: &c.candidates[next],
	}
}

// markUnavailableLocked 把候选标记为不可用，在进程存活期内不自动恢复。调用方须持锁。
func (c *ModelChain) markUnavailableLocked(idx int, category llm.ErrorCategory) {
	if c.unavailable[idx] {
		return
	}
	c.unavailable[idx] = true
	slog.Warn("fallback candidate marked unavailable",
		"index", idx,
		"model", c.candidates[idx].Model,
		"provider", c.candidates[idx].Provider,
		"category", string(category))
}

// nextCandidateLocked 取下一个可用的备用候选。调用方须持锁。
func (c *ModelChain) nextCandidateLocked(idx int) int {
	for i := idx + 1; i < len(c.candidates); i++ {
		if !c.unavailable[i] {
			return i
		}
	}
	return -1
}

// ReportSuccess 上报一次成功。
//
// 主模型的成功上报不受 epoch 保护：它是单调改善信号，滞后的成功也允许清冷却，
// 否则主模型明明已经恢复却要再等一个冷却窗口。
//
// 恢复的判定依据是「当前是否处于降级状态」而不是「冷却是否仍在窗口内」：
// 冷却窗口到期后主模型被重试并成功时，冷却早已不在窗口内，但用户仍需要看到
// 一条恢复通知。
func (c *ModelChain) ReportSuccess(idx int) RestoreResult {
	c.mu.Lock()
	defer c.mu.Unlock()

	if idx != 0 {
		return RestoreResult{}
	}

	var from *ChainCandidate
	if c.fallbackIdx >= 0 && c.fallbackIdx < len(c.candidates) {
		cand := c.candidates[c.fallbackIdx]
		from = &cand
	}
	restored := c.degraded()
	c.cooldownUntil = time.Time{}
	c.fallbackIdx = -1
	if restored {
		slog.Info("model fallback restored",
			"model", c.candidates[0].Model,
			"provider", c.candidates[0].Provider)
	}
	return RestoreResult{Restored: restored, From: from}
}

// ReportChainExhausted 上报候选链耗尽，置进程级短冷却。
//
// 链长为 1 时不置：没有备用候选时，链耗尽短冷却会让一个请求的失败变成全体
// 用户的快速失败。请求自身的错误（400 类）与取消同样不置。
func (c *ModelChain) ReportChainExhausted(category llm.ErrorCategory) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.candidates) == 1 || !setsCooldown(category) {
		return
	}
	c.chainCooldown = c.now().Add(c.params.ChainCooldown)
	slog.Warn("model fallback chain exhausted",
		"reason", string(category),
		"chain_cooldown", c.params.ChainCooldown)
}

// CooldownRemaining 返回主模型冷却的剩余时长，不在冷却中时返回 0。
func (c *ModelChain) CooldownRemaining() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if !now.Before(c.cooldownUntil) {
		return 0
	}
	return c.cooldownUntil.Sub(now)
}

// setCooldownLocked 置主模型冷却窗口并递增 epoch。调用方须持锁。
//
// 冷却窗口置位即进入降级状态：此后由备用候选服务，直到主模型成功恢复。
func (c *ModelChain) setCooldownLocked(now time.Time, category llm.ErrorCategory) {
	d := c.params.Cooldown
	if category == llm.CategoryQuotaExhausted {
		d = c.params.QuotaCooldown
	}
	if d <= 0 {
		return
	}
	c.cooldownUntil = now.Add(d)
	c.epoch++
	slog.Info("primary model cooling down",
		"model", c.candidates[0].Model,
		"provider", c.candidates[0].Provider,
		"reason", string(category),
		"cooldown", d)
}

// backoffLocked 计算退避时长：指数退避 + ±25% 抖动，受单次上限约束。
// 上游给出 Retry-After 时取两者的较大值。调用方须持锁。
func (c *ModelChain) backoffLocked(attempt int, retryAfter time.Duration) time.Duration {
	base := c.params.BackoffBase
	if base <= 0 {
		return 0
	}
	factor := c.params.BackoffFactor
	if factor <= 0 {
		factor = 2
	}
	d := float64(base) * math.Pow(factor, float64(attempt-1))
	if c.params.BackoffMax > 0 && d > float64(c.params.BackoffMax) {
		d = float64(c.params.BackoffMax)
	}
	// ±25% 抖动，避免并发请求的退避落在同一时刻。
	jitter := 1 + (rand.Float64()-0.5)/2
	d *= jitter
	if retryAfter > time.Duration(d) {
		d = float64(retryAfter)
	}
	return time.Duration(d)
}

// retriable 该失败类别是否参与退避重试。
func retriable(category llm.ErrorCategory) bool {
	switch category {
	case llm.CategoryQuotaExhausted, llm.CategoryRateLimited, llm.CategoryCanceled:
		return false
	}
	return true
}

// marksUnavailable 该失败类别是否把候选标记为不可用。
func marksUnavailable(category llm.ErrorCategory) bool {
	switch category {
	case llm.CategoryAuthFailed, llm.CategoryModelNotFound:
		return true
	}
	return false
}

// setsCooldown 该失败类别是否代表模型侧不可用（从而触发主模型冷却）。
// 请求自身的错误（400 类）不触发冷却：主模型本身是好的，只是这个请求它处理不了。
func setsCooldown(category llm.ErrorCategory) bool {
	switch category {
	case llm.CategoryQuotaExhausted, llm.CategoryRateLimited,
		llm.CategoryAuthFailed, llm.CategoryModelNotFound,
		llm.CategoryServerError, llm.CategoryOverloaded,
		llm.CategoryNetworkError, llm.CategoryUnknown:
		return true
	}
	return false
}
