package agent

import (
	"testing"
	"time"

	"github.com/liut/morign/pkg/services/llm"
)

// testParams 退避与冷却参数取小值，让测试不真的等待。
func testParams() ChainParams {
	return ChainParams{
		MaxRetries:    2,
		BackoffBase:   time.Millisecond,
		BackoffFactor: 2,
		BackoffMax:    10 * time.Millisecond,
		Cooldown:      60 * time.Second,
		QuotaCooldown: 600 * time.Second,
		ChainCooldown: 5 * time.Second,
	}
}

func testChain(n int) *ModelChain {
	cands := make([]ChainCandidate, n)
	for i := range cands {
		cands[i] = ChainCandidate{Model: "m" + string(rune('0'+i)), Provider: "p"}
	}
	return NewModelChain(cands, testParams())
}

// isUnavailable 读候选的不可用标记。
func (c *ModelChain) isUnavailable(idx int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.unavailable[idx]
}

// report 是 ReportFailure 的测试封装。
func (c *ModelChain) report(idx int, category llm.ErrorCategory, epoch uint64, attempts int) FailureResult {
	return c.ReportFailure(idx, FailureInput{
		Category: category,
		Epoch:    epoch,
		Attempts: attempts,
	})
}

func TestModelChainInitialState(t *testing.T) {
	c := testChain(3)

	res := c.Acquire()
	if res.FastFail {
		t.Fatal("new chain should not fast fail")
	}
	if res.Index != 0 {
		t.Errorf("Index = %d, want 0", res.Index)
	}
	if res.ServedByFallback {
		t.Error("ServedByFallback should be false for primary")
	}
	if res.Epoch != 0 {
		t.Errorf("Epoch = %d, want 0", res.Epoch)
	}
	if c.CooldownRemaining() != 0 {
		t.Errorf("CooldownRemaining = %v, want 0", c.CooldownRemaining())
	}
}

func TestModelChainDecisionTable(t *testing.T) {
	tests := []struct {
		name     string
		category llm.ErrorCategory
		attempts int
		want     Action
	}{
		{name: "额度耗尽立即换候选", category: llm.CategoryQuotaExhausted, attempts: 1, want: ActionSwitch},
		{name: "限流立即换候选", category: llm.CategoryRateLimited, attempts: 1, want: ActionSwitch},
		{name: "凭据无效先重试", category: llm.CategoryAuthFailed, attempts: 1, want: ActionRetry},
		{name: "服务端错误先重试", category: llm.CategoryServerError, attempts: 1, want: ActionRetry},
		{name: "重试耗尽后换候选", category: llm.CategoryServerError, attempts: 3, want: ActionSwitch},
		{name: "请求取消直接终止", category: llm.CategoryCanceled, attempts: 1, want: ActionTerminate},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testChain(3)
			res := c.Acquire()

			got := c.report(res.Index, tt.category, res.Epoch, tt.attempts)
			if got.Action != tt.want {
				t.Errorf("Action = %v, want %v", got.Action, tt.want)
			}
		})
	}
}

func TestModelChainCanceledIsNotFailure(t *testing.T) {
	// 取消是 R6 的唯一例外：不重试、不降级、不打标。
	c := testChain(3)
	res := c.Acquire()

	got := c.report(res.Index, llm.CategoryCanceled, res.Epoch, 1)
	if got.Action != ActionTerminate {
		t.Errorf("Action = %v, want %v", got.Action, ActionTerminate)
	}
	if c.CooldownRemaining() != 0 {
		t.Error("cancel must not set cooldown")
	}
	after := c.Acquire()
	if after.ServedByFallback {
		t.Error("cancel must not degrade")
	}
}

func TestModelChainUnavailableMarking(t *testing.T) {
	// 凭据无效与模型不存在在放弃该候选时打标；
	// 限流、额度耗尽、服务端错误、上下文超限不打标。
	marked := []llm.ErrorCategory{
		llm.CategoryAuthFailed,
		llm.CategoryModelNotFound,
	}
	unmarked := []llm.ErrorCategory{
		llm.CategoryRateLimited,
		llm.CategoryQuotaExhausted,
		llm.CategoryServerError,
		llm.CategoryContextLengthExceeded,
	}

	for _, cat := range marked {
		c := testChain(3)
		res := c.Acquire()
		// 重试耗尽才切换，打标发生在切换时。
		c.report(1, cat, res.Epoch, 3)
		if !c.isUnavailable(1) {
			t.Errorf("category %q should mark candidate unavailable", cat)
		}
	}
	for _, cat := range unmarked {
		c := testChain(3)
		res := c.Acquire()
		c.report(1, cat, res.Epoch, 3)
		if c.isUnavailable(1) {
			t.Errorf("category %q should not mark candidate unavailable", cat)
		}
	}
}

func TestModelChainNotMarkedBeforeRetriesExhausted(t *testing.T) {
	// 首次检测即打标会把「重试后成功」的候选误标为永久不可用。
	c := testChain(3)
	res := c.Acquire()
	c.report(1, llm.CategoryAuthFailed, res.Epoch, 1)
	if c.isUnavailable(1) {
		t.Error("candidate must not be marked before retries are exhausted")
	}
}

func TestModelChainPrimaryNotMarkedUnavailable(t *testing.T) {
	// 主模型失败走冷却窗口，不进不可用集合：否则进程存活期内永久不可用，
	// 与「冷却到期后自动回切」冲突。
	c := testChain(3)
	res := c.Acquire()
	c.report(0, llm.CategoryAuthFailed, res.Epoch, 3)

	if c.isUnavailable(0) {
		t.Error("primary must not be marked unavailable")
	}
	if c.CooldownRemaining() == 0 {
		t.Error("primary failure should set cooldown")
	}

	// 冷却到期后下一个请求仍会再试主模型。
	c.SetClock(func() time.Time { return time.Now().Add(2 * time.Minute) })
	after := c.Acquire()
	if after.Index != 0 {
		t.Errorf("Index = %d, want 0 (primary retried after cooldown)", after.Index)
	}
}

func TestModelChainCooldownWindow(t *testing.T) {
	c := testChain(3)
	res := c.Acquire()
	c.report(0, llm.CategoryServerError, res.Epoch, 3)

	within := c.Acquire()
	if within.Index != 1 {
		t.Errorf("Index = %d, want 1 (fallback during cooldown)", within.Index)
	}
	if !within.ServedByFallback {
		t.Error("ServedByFallback should be true during cooldown")
	}

	// 冷却到期后回到主模型。
	c.SetClock(func() time.Time { return time.Now().Add(61 * time.Second) })
	after := c.Acquire()
	if after.Index != 0 {
		t.Errorf("Index = %d, want 0 (primary after cooldown)", after.Index)
	}
}

func TestModelChainCooldownDurations(t *testing.T) {
	// 额度耗尽触发长冷却，普通失败触发短冷却。
	c := testChain(3)
	res := c.Acquire()
	c.report(0, llm.CategoryQuotaExhausted, res.Epoch, 3)

	rem := c.CooldownRemaining()
	if rem < 590*time.Second || rem > 600*time.Second {
		t.Errorf("quota cooldown remaining = %v, want ~600s", rem)
	}
}

func TestModelChainInvalidRequestDoesNotSetCooldown(t *testing.T) {
	// 400 类是请求自身的问题，不代表主模型不可用，不设冷却。
	c := testChain(3)
	res := c.Acquire()
	c.report(0, llm.CategoryContextLengthExceeded, res.Epoch, 3)

	if c.CooldownRemaining() != 0 {
		t.Error("400-class failure must not set primary cooldown")
	}
	next := c.Acquire()
	if next.Index != 0 {
		t.Errorf("Index = %d, want 0 (primary still tried)", next.Index)
	}
}

func TestModelChainSkipsUnavailableCandidate(t *testing.T) {
	// 运行时被标记不可用的候选被跳过。
	c := testChain(3)
	res := c.Acquire()
	got := c.report(1, llm.CategoryAuthFailed, res.Epoch, 3)
	if got.Action != ActionSwitch || got.NextIndex != 2 {
		t.Errorf("got %+v, want switch to index 2", got)
	}
}

func TestModelChainChainExhausted(t *testing.T) {
	// 全部候选失败 → 终止并置短冷却；短冷却期内新请求直接快速失败。
	c := testChain(2)
	res := c.Acquire()

	got := c.report(0, llm.CategoryServerError, res.Epoch, 3)
	if got.Action != ActionSwitch {
		t.Fatalf("Action = %v, want switch", got.Action)
	}
	got = c.report(1, llm.CategoryServerError, got.Epoch, 3)
	if got.Action != ActionTerminate {
		t.Fatalf("Action = %v, want terminate", got.Action)
	}

	c.ReportChainExhausted(llm.CategoryServerError)

	fast := c.Acquire()
	if !fast.FastFail {
		t.Error("new request during chain cooldown should fast fail")
	}
	if fast.Candidate != nil {
		t.Error("fast fail must not carry a candidate")
	}

	// 短冷却到期后恢复。
	c.SetClock(func() time.Time { return time.Now().Add(6 * time.Second) })
	after := c.Acquire()
	if after.FastFail {
		t.Error("chain cooldown expired, should not fast fail")
	}
}

func TestModelChainChainLengthOneSetsNoCooldown(t *testing.T) {
	// 链长为 1（未配备用）时不置任何冷却：冷却没有承接方。
	c := testChain(1)
	res := c.Acquire()
	got := c.report(0, llm.CategoryServerError, res.Epoch, 3)

	if got.Action != ActionTerminate {
		t.Errorf("Action = %v, want terminate", got.Action)
	}
	if c.CooldownRemaining() != 0 {
		t.Error("chain length 1 must not set primary cooldown")
	}
	c.ReportChainExhausted(llm.CategoryServerError)
	if c.Acquire().FastFail {
		t.Error("chain length 1 must not set chain exhaustion cooldown")
	}
}

func TestModelChainCooldownStartsAtFallbackPointer(t *testing.T) {
	// 冷却期内的候选起点是降级指针，不是链首：
	// 持续 5xx 的第一备用不该被每个新请求都重试满 3 次。
	c := testChain(3)
	res := c.Acquire()
	first := c.report(0, llm.CategoryServerError, res.Epoch, 3)
	second := c.report(first.NextIndex, llm.CategoryServerError, first.Epoch, 3)
	if second.NextIndex != 2 {
		t.Fatalf("NextIndex = %d, want 2", second.NextIndex)
	}

	within := c.Acquire()
	if within.Index != 2 {
		t.Errorf("Index = %d, want 2 (fallback pointer, not chain head)", within.Index)
	}
}

func TestModelChainEpochOnlyMovesOnCooldown(t *testing.T) {
	// epoch 只在主模型冷却置位时递增：打标、指针前移与恢复都不动它。
	c := testChain(3)
	res := c.Acquire()
	if res.Epoch != 0 {
		t.Fatalf("Epoch = %d, want 0", res.Epoch)
	}

	c.report(1, llm.CategoryAuthFailed, res.Epoch, 3) // 打标
	if c.Acquire().Epoch != 0 {
		t.Error("marking unavailable must not increment epoch")
	}

	c.report(0, llm.CategoryServerError, res.Epoch, 3) // 置冷却
	if c.Acquire().Epoch != 1 {
		t.Errorf("Epoch = %d, want 1 after cooldown set", c.Acquire().Epoch)
	}

	c.ReportSuccess(0) // 恢复
	if c.Acquire().Epoch != 1 {
		t.Errorf("Epoch = %d, want 1 after restore", c.Acquire().Epoch)
	}
}

func TestModelChainStaleSuccessStillRestores(t *testing.T) {
	// 滞后的成功上报仍然生效：主模型成功是单调改善信号。
	c := testChain(3)
	res := c.Acquire()
	c.report(0, llm.CategoryServerError, res.Epoch, 3) // 置冷却

	// 另一个更早在途的请求持有旧 epoch，主模型成功。
	restore := c.ReportSuccess(0)
	if !restore.Restored {
		t.Error("stale success should still clear cooldown")
	}
	if c.CooldownRemaining() != 0 {
		t.Error("stale success should clear cooldown")
	}
}

func TestModelChainStaleFailureDoesNotOverrideRestore(t *testing.T) {
	// 请求 A 持有旧 epoch 并在备用候选上失败；请求 B 已让主模型恢复。
	// A 的迟到失败上报不得把状态推回降级。
	c := testChain(3)
	resA := c.Acquire() // epoch 0
	c.report(0, llm.CategoryServerError, resA.Epoch, 3)

	c.Acquire()       // 冷却期内取到备用候选
	c.ReportSuccess(0) // 主模型恢复，清冷却并推进代次

	// A 的迟到失败上报带着旧 epoch。
	c.report(1, llm.CategoryServerError, resA.Epoch, 3)

	if c.CooldownRemaining() != 0 {
		t.Error("stale failure must not re-set cooldown")
	}
	if c.Acquire().ServedByFallback {
		t.Error("stale failure must not push state back to degraded")
	}
}

func TestModelChainRestoreNotificationIdempotent(t *testing.T) {
	// 恢复通知的幂等由「是否仍处于降级状态」保证：已恢复则不再发第二条。
	c := testChain(3)
	res := c.Acquire()
	c.report(0, llm.CategoryServerError, res.Epoch, 3)

	if r := c.ReportSuccess(0); !r.Restored {
		t.Fatal("first success should report restore")
	}
	if r := c.ReportSuccess(0); r.Restored {
		t.Error("second success should not report restore again")
	}
}

func TestModelChainNoFallbackNoRestore(t *testing.T) {
	// 未曾降级时主模型成功不产生恢复通知。
	c := testChain(3)
	if r := c.ReportSuccess(0); r.Restored {
		t.Error("no restore expected when never degraded")
	}
}

func TestModelChainUnavailableNeverExpires(t *testing.T) {
	// 不可用标记无过期：候选被标记后即使推进过冷却窗口仍被跳过。
	c := testChain(3)
	res := c.Acquire()
	c.report(1, llm.CategoryModelNotFound, res.Epoch, 3)

	c.SetClock(func() time.Time { return time.Now().Add(time.Hour) })
	if !c.isUnavailable(1) {
		t.Error("unavailable mark should persist")
	}
}

func TestModelChainConcurrentAccess(t *testing.T) {
	c := testChain(4)
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func(i int) {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 200; j++ {
				res := c.Acquire()
				if res.FastFail {
					continue
				}
				got := c.report(res.Index, llm.CategoryServerError, res.Epoch, 1)
				c.ReportSuccess(res.Index)
				c.CooldownRemaining()
				_ = got
			}
		}(i)
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}
