package agent

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/liut/morign/pkg/services/llm"
)

// ---------------------------------------------------------------------------
// 降级编排用的 mock
// ---------------------------------------------------------------------------

// scriptedMock 按脚本依次返回结果：每次调用消耗一项。
// 脚本项先产出事件、再产出错误（若有），因此可以模拟「产出半截后失败」。
type scriptedMock struct {
	steps [][]*llm.Event
	errs  []error
	idx   int
	// histories 记录每次调用时收到的历史，供断言重放内容。
	histories [][]llm.Message
}

func (m *scriptedMock) next(messages []llm.Message) iter.Seq2[*llm.Event, error] {
	m.histories = append(m.histories, messages)
	i := m.idx
	m.idx++
	// 脚本用尽后重复最后一项：便于表达「一直失败」。
	if i >= len(m.steps) {
		i = len(m.steps) - 1
	}
	var err error
	if i < len(m.errs) {
		err = m.errs[i]
	}
	events := m.steps[i]
	return func(yield func(*llm.Event, error) bool) {
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
		if err != nil {
			yield(nil, err)
		}
	}
}

func (m *scriptedMock) Chat(ctx context.Context, messages []llm.Message, tools []llm.ToolDefinition) (*llm.ChatResult, error) {
	var content string
	var toolCalls []llm.ToolCall
	for ev, e := range m.next(messages) {
		if e != nil {
			return nil, e
		}
		content += ev.Delta
		if ev.Done {
			toolCalls = ev.ToolCalls
		}
	}
	return &llm.ChatResult{Content: content, ToolCalls: toolCalls}, nil
}

func (m *scriptedMock) StreamChat(ctx context.Context, messages []llm.Message, tools []llm.ToolDefinition) iter.Seq2[*llm.Event, error] {
	return m.next(messages)
}

func (m *scriptedMock) Generate(ctx context.Context, prompt string) (string, *llm.Usage, error) {
	return "", nil, errors.New("generate not implemented")
}

func (m *scriptedMock) Embedding(ctx context.Context, texts []string) ([]float64, error) {
	return nil, errors.New("embedding not implemented")
}

// upstreamErr 造一个带归一化类别的上游错误。
func upstreamErr(status int, category llm.ErrorCategory) error {
	return &llm.UpstreamError{
		Provider:   "openai",
		StatusCode: status,
		Category:   category,
	}
}

// chainFor 造一条候选链：候选 0 为主模型，其余为备用。
func chainFor(clients ...llm.Client) *ModelChain {
	cands := make([]ChainCandidate, len(clients))
	for i, c := range clients {
		cands[i] = ChainCandidate{
			Client:   c,
			Model:    fmt.Sprintf("m%d", i),
			Provider: "openai",
		}
	}
	params := ChainParams{
		MaxRetries:    2,
		BackoffBase:   time.Millisecond,
		BackoffFactor: 2,
		BackoffMax:    5 * time.Millisecond,
		Cooldown:      60 * time.Second,
		QuotaCooldown: 600 * time.Second,
		ChainCooldown: 5 * time.Second,
	}
	return NewModelChain(cands, params)
}

// notices 收集事件流里的通知。
func notices(events []*llm.Event) []*llm.ModelNotice {
	var out []*llm.ModelNotice
	for _, ev := range events {
		if ev.Notice != nil {
			out = append(out, ev.Notice)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 测试
// ---------------------------------------------------------------------------

func TestAgentLoopChain_SwitchOnQuota(t *testing.T) {
	// 402 立即切换到第一备用候选，不重试。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{}},
		errs:  []error{upstreamErr(402, llm.CategoryQuotaExhausted)},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("备用答案"), doneEv(nil)}},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback),
		ToolExec: NewToolExecutor(testRegistry()),
		MaxLoop:  5,
	})

	events, err := collectEvents(loop.Run(context.Background(), nil, nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ns := notices(events)
	if len(ns) != 1 {
		t.Fatalf("expected 1 notice, got %d: %+v", len(ns), ns)
	}
	if ns[0].Kind != llm.NoticeKindSwitched {
		t.Errorf("Kind = %q, want %q", ns[0].Kind, llm.NoticeKindSwitched)
	}
	if ns[0].ToModel != "m1" {
		t.Errorf("ToModel = %q, want m1", ns[0].ToModel)
	}
	if ns[0].Reason != string(llm.CategoryQuotaExhausted) {
		t.Errorf("Reason = %q, want %q", ns[0].Reason, llm.CategoryQuotaExhausted)
	}
	// 主模型只被调用一次（402 不重试）。
	if len(primary.histories) != 1 {
		t.Errorf("primary calls = %d, want 1", len(primary.histories))
	}
	if len(fallback.histories) != 1 {
		t.Errorf("fallback calls = %d, want 1", len(fallback.histories))
	}
}

func TestAgentLoopChain_NoticeBeforeFallbackOutput(t *testing.T) {
	// 降级通知在备用候选的任何产出之前发出（R19）。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{}},
		errs:  []error{upstreamErr(402, llm.CategoryQuotaExhausted)},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("备用"), doneEv(nil)}},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback),
		ToolExec: NewToolExecutor(testRegistry()),
	})

	events, err := collectEvents(loop.Run(context.Background(), nil, nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	noticeIdx, deltaIdx := -1, -1
	for i, ev := range events {
		if ev.Notice != nil && noticeIdx < 0 {
			noticeIdx = i
		}
		if ev.Delta != "" && deltaIdx < 0 {
			deltaIdx = i
		}
	}
	if noticeIdx < 0 {
		t.Fatal("no notice event")
	}
	if deltaIdx < 0 {
		t.Fatal("no delta event")
	}
	if noticeIdx > deltaIdx {
		t.Errorf("notice must come before fallback output: notice=%d delta=%d", noticeIdx, deltaIdx)
	}
}

func TestAgentLoopChain_RetriesBeforeSwitch(t *testing.T) {
	// 503 先退避重试同一候选，重试耗尽才换候选。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{}, {}, {}},
		errs: []error{
			upstreamErr(503, llm.CategoryOverloaded),
			upstreamErr(503, llm.CategoryOverloaded),
			upstreamErr(503, llm.CategoryOverloaded),
		},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("备用"), doneEv(nil)}},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback),
		ToolExec: NewToolExecutor(testRegistry()),
	})

	events, err := collectEvents(loop.Run(context.Background(), nil, nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(primary.histories) != 3 {
		t.Errorf("primary calls = %d, want 3 (1 initial + 2 retries)", len(primary.histories))
	}
	ns := notices(events)
	if len(ns) != 1 || ns[0].Kind != llm.NoticeKindSwitched {
		t.Errorf("expected 1 switch notice, got %+v", ns)
	}
}

func TestAgentLoopChain_ProducedContentNoRetry(t *testing.T) {
	// C1：已产出内容后失败不重试同一候选，直接换候选。
	// 用 503 测这条——若用 429 断言会恒真。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("半截"), doneEv(nil)}},
		errs:  []error{upstreamErr(503, llm.CategoryOverloaded)},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("完整"), doneEv(nil)}},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback),
		ToolExec: NewToolExecutor(testRegistry()),
	})

	events, err := collectEvents(loop.Run(context.Background(), nil, nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(primary.histories) != 1 {
		t.Errorf("primary calls = %d, want 1 (produced content must not retry)", len(primary.histories))
	}
	ns := notices(events)
	if len(ns) != 1 || ns[0].Kind != llm.NoticeKindSwitched {
		t.Fatalf("expected 1 switch notice, got %+v", ns)
	}
	if ns[0].PartialDelta != "半截" {
		t.Errorf("PartialDelta = %q, want 半截", ns[0].PartialDelta)
	}
}

func TestAgentLoopChain_CanceledNoFallback(t *testing.T) {
	// 客户端取消不重试也不降级。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{}},
		errs:  []error{upstreamErr(0, llm.CategoryCanceled)},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("备用"), doneEv(nil)}},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback),
		ToolExec: NewToolExecutor(testRegistry()),
	})

	events, err := collectEvents(loop.Run(context.Background(), nil, nil))
	if err == nil {
		t.Fatal("expected error")
	}
	if len(fallback.histories) != 0 {
		t.Errorf("fallback must not be called on cancel, got %d calls", len(fallback.histories))
	}
	if ns := notices(events); len(ns) != 1 || ns[0].Kind != llm.NoticeKindFailed {
		t.Errorf("expected 1 failed notice, got %+v", ns)
	}
}

func TestAgentLoopChain_NoChainKeepsLegacyBehavior(t *testing.T) {
	// 持有者为 nil 时行为与改造前一致：不重试、不切换、不产通知。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{}},
		errs:  []error{upstreamErr(503, llm.CategoryOverloaded)},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		LLM:      primary,
		ToolExec: NewToolExecutor(testRegistry()),
	})

	events, err := collectEvents(loop.Run(context.Background(), nil, nil))
	if err == nil {
		t.Fatal("expected error")
	}
	if len(primary.histories) != 1 {
		t.Errorf("primary calls = %d, want 1 (no retry without chain)", len(primary.histories))
	}
	if ns := notices(events); len(ns) != 0 {
		t.Errorf("expected no notices without chain, got %+v", ns)
	}
}

func TestAgentLoopChain_ChainExhaustedFails(t *testing.T) {
	// 候选链耗尽：请求以失败结束。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{}},
		errs:  []error{upstreamErr(503, llm.CategoryOverloaded)},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{}},
		errs:  []error{upstreamErr(503, llm.CategoryOverloaded)},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback),
		ToolExec: NewToolExecutor(testRegistry()),
	})

	events, err := collectEvents(loop.Run(context.Background(), nil, nil))
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, llm.ErrChainExhausted) && len(fallback.histories) == 0 {
		t.Errorf("expected chain exhaustion, got %v", err)
	}
	ns := notices(events)
	if len(ns) == 0 || ns[len(ns)-1].Kind != llm.NoticeKindFailed {
		t.Errorf("expected a failed notice, got %+v", ns)
	}
}

func TestAgentLoopChain_ServedByFallbackNotice(t *testing.T) {
	// 冷却窗口内由备用候选服务的请求也要产出一次降级通知。
	primary := &scriptedMock{steps: [][]*llm.Event{{}}}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("备用"), doneEv(nil)}},
	}
	chain := chainFor(primary, fallback)

	// 前一个请求已让主模型进入冷却。
	res := chain.Acquire()
	chain.ReportFailure(0, FailureInput{
		Category: llm.CategoryServerError,
		Epoch:    res.Epoch,
		Attempts: 3,
	})

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chain,
		ToolExec: NewToolExecutor(testRegistry()),
	})

	events, err := collectEvents(loop.Run(context.Background(), nil, nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ns := notices(events)
	if len(ns) != 1 || ns[0].Kind != llm.NoticeKindServedByFallback {
		t.Errorf("expected served_by_fallback notice, got %+v", ns)
	}
	if len(primary.histories) != 0 {
		t.Errorf("primary must not be called during cooldown, got %d calls", len(primary.histories))
	}
}

func TestAgentLoopChain_HistoryReplayedToFallback(t *testing.T) {
	// 降级后备用候选收到完整的历史，包括工具调用与工具结果（AE3）。
	reg := testRegistry()
	reg.RegisterInvoker("weather", func(ctx context.Context, params map[string]any) (map[string]any, error) {
		return echoResult("sunny"), nil
	})

	primary := &scriptedMock{
		steps: [][]*llm.Event{{}},
		errs:  []error{upstreamErr(402, llm.CategoryQuotaExhausted)},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{doneEv([]llm.ToolCall{tc("call-1", "weather", map[string]any{"city": "Beijing"})})}},
	}

	// 三段脚本分给三个候选：主模型失败、备用产出工具调用、再下一轮出答案。
	// 由于降级发生在同一请求内，备用候选在下一轮继续被使用。
	fallback2 := &scriptedMock{
		steps: [][]*llm.Event{
			{doneEv([]llm.ToolCall{tc("call-1", "weather", map[string]any{"city": "Beijing"})})},
			{deltaEv("done"), doneEv(nil)},
		},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback2),
		ToolExec: NewToolExecutor(reg),
		MaxLoop:  5,
	})
	_ = fallback

	_, err := collectEvents(loop.Run(context.Background(), []llm.Message{{Role: llm.RoleUser, Content: "hi"}}, nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fallback2.histories) < 2 {
		t.Fatalf("fallback calls = %d, want >= 2", len(fallback2.histories))
	}
	// 降级后后续工具轮不回退主模型。
	if len(primary.histories) != 1 {
		t.Errorf("primary calls = %d, want 1 (no fallback to primary after downgrade)", len(primary.histories))
	}
	// 第二轮的历史里应含上一轮的工具调用与工具结果。
	last := fallback2.histories[len(fallback2.histories)-1]
	var sawToolCall, sawToolResult bool
	for _, m := range last {
		if m.Role == llm.RoleAssistant && len(m.ToolCalls) > 0 {
			sawToolCall = true
		}
		if m.Role == llm.RoleTool {
			sawToolResult = true
		}
	}
	if !sawToolCall || !sawToolResult {
		t.Errorf("fallback history missing tool call/result: call=%v result=%v", sawToolCall, sawToolResult)
	}
}

func TestAgentLoopChain_NonStreamingSwitch(t *testing.T) {
	// 非流式路径同样降级，通知走回调。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{}},
		errs:  []error{upstreamErr(402, llm.CategoryQuotaExhausted)},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("备用答案")}},
	}

	var got []*llm.ModelNotice
	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback),
		ToolExec: NewToolExecutor(testRegistry()),
		OnNotice: func(ctx context.Context, notice *llm.ModelNotice) {
			got = append(got, notice)
		},
	})

	answer, err := loop.RunNonStreaming(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if answer != "备用答案" {
		t.Errorf("answer = %q, want 备用答案", answer)
	}
	if len(got) != 1 || got[0].Kind != llm.NoticeKindSwitched {
		t.Errorf("expected 1 switch notice, got %+v", got)
	}
}

func TestAgentLoopChain_NonStreamingCursorStaysOnFallback(t *testing.T) {
	// 非流式路径的候选同样是请求级：降级后后续工具轮不再回到主模型。
	reg := testRegistry()
	reg.RegisterInvoker("weather", func(ctx context.Context, params map[string]any) (map[string]any, error) {
		return echoResult("sunny"), nil
	})

	primary := &scriptedMock{
		steps: [][]*llm.Event{{}},
		errs:  []error{upstreamErr(402, llm.CategoryQuotaExhausted)},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{
			{doneEv([]llm.ToolCall{tc("call-1", "weather", map[string]any{"city": "Beijing"})})},
			{deltaEv("done")},
		},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback),
		ToolExec: NewToolExecutor(reg),
		MaxLoop:  5,
	})

	answer, err := loop.RunNonStreaming(context.Background(), []llm.Message{{Role: llm.RoleUser, Content: "hi"}}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if answer != "done" {
		t.Errorf("answer = %q, want done", answer)
	}
	if len(primary.histories) != 1 {
		t.Errorf("primary calls = %d, want 1 (no fallback to primary after downgrade)", len(primary.histories))
	}
	if len(fallback.histories) < 2 {
		t.Errorf("fallback calls = %d, want >= 2", len(fallback.histories))
	}
}

func TestAgentLoopChain_CrossDialectThinkingCleaned(t *testing.T) {
	// 跨方言切换清洗历史里的 thinking：OpenAI 兼容端不识别 reasoning_content。
	chain := chainFor(&scriptedMock{}, &scriptedMock{})
	chain.candidates[0].Provider = "anthropic"
	chain.candidates[1].Provider = "openai"

	messages := []llm.Message{
		{Role: llm.RoleUser, Content: "hi"},
		{Role: llm.RoleAssistant, Thinking: "推理内容"},
		{Role: llm.RoleTool, Content: "result"},
	}
	cleaned := cleanThinkingForDialect(messages, "openai")

	if cleaned[1].Thinking != "" {
		t.Errorf("thinking = %q, want empty after dialect clean", cleaned[1].Thinking)
	}
	if cleaned[2].Content != "result" {
		t.Errorf("tool result must survive, got %q", cleaned[2].Content)
	}
	// 原消息不被改写。
	if messages[1].Thinking == "" {
		t.Error("original messages must not be mutated")
	}
}

func TestAgentLoopChain_RateLimitedSwitchesImmediately(t *testing.T) {
	// AE2/C2：429 不参与重试，已产出内容也好，立即换下一候选。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("半截")}},
		errs:  []error{upstreamErr(429, llm.CategoryRateLimited)},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("备用"), doneEv(nil)}},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback),
		ToolExec: NewToolExecutor(testRegistry()),
	})

	events, err := collectEvents(loop.Run(context.Background(), nil, nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(primary.histories) != 1 {
		t.Errorf("primary calls = %d, want 1 (429 must not retry)", len(primary.histories))
	}
	ns := notices(events)
	if len(ns) != 1 || ns[0].Kind != llm.NoticeKindSwitched {
		t.Fatalf("expected 1 switch notice, got %+v", ns)
	}
	if ns[0].Reason != string(llm.CategoryRateLimited) {
		t.Errorf("reason = %q, want rate_limited", ns[0].Reason)
	}
}

func TestAgentLoopChain_InvalidRequestRetriesThenSwitches(t *testing.T) {
	// AE8：400 类（请求自身的问题）重试至上限后才换候选。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{}, {}, {}},
		errs: []error{
			upstreamErr(400, llm.CategoryInvalidRequest),
			upstreamErr(400, llm.CategoryInvalidRequest),
			upstreamErr(400, llm.CategoryInvalidRequest),
		},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("备用"), doneEv(nil)}},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback),
		ToolExec: NewToolExecutor(testRegistry()),
	})

	events, err := collectEvents(loop.Run(context.Background(), nil, nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(primary.histories) != 3 {
		t.Errorf("primary calls = %d, want 3 (1 initial + 2 retries)", len(primary.histories))
	}
	ns := notices(events)
	if len(ns) != 1 || ns[0].Kind != llm.NoticeKindSwitched {
		t.Fatalf("expected 1 switch notice, got %+v", ns)
	}
	if ns[0].Reason != string(llm.CategoryInvalidRequest) {
		t.Errorf("reason = %q, want invalid_request", ns[0].Reason)
	}
}

func TestAgentLoopChain_RetryCountResetsAfterSwitch(t *testing.T) {
	// AE10/R11：切换后新候选的重试计数从零开始——备用候选被独立重试满
	// 1 次初始 + 2 次重试后才判失败。若计数沿用，备用只会被调 1 次。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{}, {}, {}},
		errs: []error{
			upstreamErr(401, llm.CategoryAuthFailed),
			upstreamErr(401, llm.CategoryAuthFailed),
			upstreamErr(401, llm.CategoryAuthFailed),
		},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{}, {}, {}},
		errs: []error{
			upstreamErr(401, llm.CategoryAuthFailed),
			upstreamErr(401, llm.CategoryAuthFailed),
			upstreamErr(401, llm.CategoryAuthFailed),
		},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback),
		ToolExec: NewToolExecutor(testRegistry()),
	})

	_, err := collectEvents(loop.Run(context.Background(), nil, nil))
	if err == nil {
		t.Fatal("expected error after chain exhausted")
	}
	if len(primary.histories) != 3 {
		t.Errorf("primary calls = %d, want 3", len(primary.histories))
	}
	if len(fallback.histories) != 3 {
		t.Errorf("fallback calls = %d, want 3 (retry count must reset after switch)", len(fallback.histories))
	}
}

func TestAgentLoopChain_CooldownExpiryRestoresPrimary(t *testing.T) {
	// AE4/R13：冷却到期后的下一个请求先试主模型；主模型成功 → 恢复通知。
	primary := &scriptedMock{
		steps: [][]*llm.Event{
			{},
			{deltaEv("主模型答案"), doneEv(nil)},
		},
		errs: []error{upstreamErr(402, llm.CategoryQuotaExhausted)},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("备用答案"), doneEv(nil)}},
	}

	chain := chainFor(primary, fallback)

	// 第一个请求：主模型 402 → 切换备用，进入额度长冷却。
	loop1 := NewAgentLoop(AgentLoopConfig{Chain: chain, ToolExec: NewToolExecutor(testRegistry())})
	events1, err := collectEvents(loop1.Run(context.Background(), nil, nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ns := notices(events1); len(ns) != 1 || ns[0].Kind != llm.NoticeKindSwitched {
		t.Fatalf("request 1: expected 1 switch notice, got %+v", ns)
	}

	// 推进时钟越过额度长冷却窗口（默认 600s）。
	chain.SetClock(func() time.Time { return time.Now().Add(601 * time.Second) })

	// 第二个请求：冷却已过期，先试主模型；成功 → 恢复通知。
	loop2 := NewAgentLoop(AgentLoopConfig{Chain: chain, ToolExec: NewToolExecutor(testRegistry())})
	events2, err := collectEvents(loop2.Run(context.Background(), nil, nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(primary.histories) != 2 {
		t.Errorf("primary calls = %d, want 2 (must retry primary after cooldown expiry)", len(primary.histories))
	}
	ns := notices(events2)
	if len(ns) != 1 || ns[0].Kind != llm.NoticeKindRestored {
		t.Errorf("request 2: expected 1 restored notice, got %+v", ns)
	}
}

func TestAgentLoopChain_CooldownExpiryReentersFallback(t *testing.T) {
	// AE4/R13：冷却到期后主模型再失败 → 重新降级并延长冷却。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{}},
		errs:  []error{upstreamErr(402, llm.CategoryQuotaExhausted)},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("备用"), doneEv(nil)}},
	}

	chain := chainFor(primary, fallback)

	loop1 := NewAgentLoop(AgentLoopConfig{Chain: chain, ToolExec: NewToolExecutor(testRegistry())})
	if _, err := collectEvents(loop1.Run(context.Background(), nil, nil)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	chain.SetClock(func() time.Time { return time.Now().Add(601 * time.Second) })

	loop2 := NewAgentLoop(AgentLoopConfig{Chain: chain, ToolExec: NewToolExecutor(testRegistry())})
	events2, err := collectEvents(loop2.Run(context.Background(), nil, nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(primary.histories) != 2 {
		t.Errorf("primary calls = %d, want 2", len(primary.histories))
	}
	ns := notices(events2)
	if len(ns) != 1 || ns[0].Kind != llm.NoticeKindSwitched {
		t.Errorf("request 2: expected re-enter fallback (1 switch notice), got %+v", ns)
	}
}

func TestAgentLoopChain_PartialCoversOnlyCurrentAttempt(t *testing.T) {
	// 降级事件携带的半截文本只含本次尝试的产出：第 1 轮已成功的文本
	// 不进 PartialDelta，消费方按其长度做尾部截断才不会误删前文。
	reg := testRegistry()
	reg.RegisterInvoker("weather", func(ctx context.Context, params map[string]any) (map[string]any, error) {
		return echoResult("sunny"), nil
	})

	primary := &scriptedMock{
		steps: [][]*llm.Event{
			{deltaEv("第一轮答案"), doneEv([]llm.ToolCall{tc("call-1", "weather", map[string]any{"city": "Beijing"})})},
			{deltaEv("第二轮半截")},
		},
		errs: []error{nil, upstreamErr(503, llm.CategoryOverloaded)},
	}
	fallback := &scriptedMock{
		steps: [][]*llm.Event{{deltaEv("备用答案"), doneEv(nil)}},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary, fallback),
		ToolExec: NewToolExecutor(reg),
		MaxLoop:  5,
	})

	events, err := collectEvents(loop.Run(context.Background(), []llm.Message{{Role: llm.RoleUser, Content: "hi"}}, nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ns := notices(events)
	if len(ns) != 1 || ns[0].Kind != llm.NoticeKindSwitched {
		t.Fatalf("expected 1 switch notice, got %+v", ns)
	}
	if ns[0].PartialDelta != "第二轮半截" {
		t.Errorf("PartialDelta = %q, want only the current attempt output", ns[0].PartialDelta)
	}
}

func TestAgentLoopChain_MultiToolRoundsNotBudgetCapped(t *testing.T) {
	// C10：调用预算按单次模型调用计数，不跨工具轮累计——链长为 1 时
	// 每轮预算 3 次，4 轮工具调用的正常对话不受影响。
	reg := testRegistry()
	reg.RegisterInvoker("weather", func(ctx context.Context, params map[string]any) (map[string]any, error) {
		return echoResult("sunny"), nil
	})

	toolRound := func() []*llm.Event {
		return []*llm.Event{doneEv([]llm.ToolCall{tc("call-1", "weather", map[string]any{"city": "Beijing"})})}
	}
	primary := &scriptedMock{
		steps: [][]*llm.Event{
			toolRound(),
			toolRound(),
			toolRound(),
			{deltaEv("最终答案"), doneEv(nil)},
		},
	}

	loop := NewAgentLoop(AgentLoopConfig{
		Chain:    chainFor(primary),
		ToolExec: NewToolExecutor(reg),
		MaxLoop:  5,
	})

	_, err := collectEvents(loop.Run(context.Background(), nil, nil))
	if err != nil {
		t.Fatalf("multi-round tool call must not be budget capped: %v", err)
	}
	if len(primary.histories) != 4 {
		t.Errorf("primary calls = %d, want 4", len(primary.histories))
	}
}

func TestAgentLoopChain_SingleCandidateRetriesThenFails(t *testing.T) {
	// AE7：无备用候选（链长 1）时退避重试最多 2 次后上报失败，
	// 不切换、不发降级类通知；C11：不置任何冷却——下一个请求仍先试主模型。
	primary := &scriptedMock{
		steps: [][]*llm.Event{{}},
		errs:  []error{upstreamErr(503, llm.CategoryOverloaded)},
	}

	chain := chainFor(primary)
	loop1 := NewAgentLoop(AgentLoopConfig{Chain: chain, ToolExec: NewToolExecutor(testRegistry())})
	events1, err := collectEvents(loop1.Run(context.Background(), nil, nil))
	if err == nil {
		t.Fatal("expected error after retries exhausted")
	}
	if len(primary.histories) != 3 {
		t.Errorf("primary calls = %d, want 3 (1 initial + 2 retries)", len(primary.histories))
	}
	for _, n := range notices(events1) {
		switch n.Kind {
		case llm.NoticeKindSwitched, llm.NoticeKindServedByFallback, llm.NoticeKindRestored:
			t.Errorf("unexpected fallback notice %q without backup candidates", n.Kind)
		}
	}

	// C11：无短冷却，第二个请求仍正常调用主模型，而不是快速失败。
	loop2 := NewAgentLoop(AgentLoopConfig{Chain: chain, ToolExec: NewToolExecutor(testRegistry())})
	if _, err := collectEvents(loop2.Run(context.Background(), nil, nil)); err == nil {
		t.Fatal("expected error again")
	}
	if len(primary.histories) != 6 {
		t.Errorf("primary calls = %d, want 6 (no chain cooldown on single-candidate chain)", len(primary.histories))
	}
}
