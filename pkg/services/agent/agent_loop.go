package agent

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"time"

	"github.com/liut/morign/pkg/services/llm"
)

// ErrMaxIterations agent 循环达到最大迭代次数仍未拿到终答。
// 已知结局而非未知故障：单独归码，让用户拿到可行动的文案而不是兜底句。
var ErrMaxIterations = errors.New("max loop iterations exceeded")

// MaxIterationsCode 循环耗尽的失败码，与上游错误类别码并列。
const MaxIterationsCode = "loop_exhausted"

// maxIterationsErr 带上实际阈值。
func maxIterationsErr(n int) error {
	return fmt.Errorf("%w (%d)", ErrMaxIterations, n)
}

// AgentLoopOption is a functional option for AgentLoopConfig.
type AgentLoopOption func(*AgentLoopConfig)

// WithMaxLoop sets the maximum number of loop iterations before safety-net termination.
func WithMaxLoop(n int) AgentLoopOption {
	return func(c *AgentLoopConfig) {
		c.MaxLoop = n
	}
}

// AgentLoopConfig holds configuration for AgentLoop.
type AgentLoopConfig struct {
	LLM      llm.Client    // LLM client for Chat and StreamChat
	ToolExec *ToolExecutor // tool executor (same package)
	MaxLoop  int           // safety net: max loop iterations, default 5

	// OnToolResult 在非流式执行工具后回调，产出工具结果事件。
	// 非流式链路没有事件流，持久化路径靠它拿到工具调用轨迹。可选，nil 时丢弃。
	OnToolResult func(ctx context.Context, event *llm.Event)

	// Chain 候选链状态持有者。为 nil 时行为与改造前完全一致：单模型、不重试。
	// 非 nil 时以持有者的候选 0 为准，本字段的 LLM 被忽略。
	Chain *ModelChain

	// OnNotice 非流式链路的降级/恢复/失败通知回调。
	// 非流式链路没有事件流，通知只能走回调。可选，nil 时丢弃。
	OnNotice func(ctx context.Context, notice *llm.ModelNotice)
}

// AgentLoop encapsulates the full agent loop: LLM call + tool execution + iteration.
type AgentLoop struct {
	cfg AgentLoopConfig
}

// NewAgentLoop creates a new AgentLoop with the given config and options.
// Defaults MaxLoop to 5 when unset or <= 0.
func NewAgentLoop(cfg AgentLoopConfig, opts ...AgentLoopOption) *AgentLoop {
	if cfg.MaxLoop <= 0 {
		cfg.MaxLoop = 5
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	return &AgentLoop{cfg: cfg}
}

// client 返回本次调用该用的 client。
//
// 持有者非 nil 时以持有者的候选为准：候选 0 是主模型，其余为备用候选。
func (al *AgentLoop) client(idx int) llm.Client {
	if al.cfg.Chain == nil {
		return al.cfg.LLM
	}
	cand := al.cfg.Chain.CandidateAt(idx)
	if cand == nil || cand.Client == nil {
		return al.cfg.LLM
	}
	return cand.Client
}

// Run executes the streaming agent loop, returning an iter.Seq2 that yields
// events from StreamChat and tool execution. The caller consumes events via
// `for event, err := range loop.Run(ctx, messages, tools)`.
//
// The iterator runs synchronously within the caller's goroutine. It stops when:
//   - LLM returns no tool calls (final answer)
//   - all executed tools signal terminate=true
//   - maxLoop iterations are exceeded (yields error event)
//   - StreamChat returns an error (yields error event)
//   - the caller breaks out of the range loop
func (al *AgentLoop) Run(ctx context.Context, messages []llm.Message, tools []llm.ToolDefinition) iter.Seq2[*llm.Event, error] {
	return func(yield func(*llm.Event, error) bool) {
		// 候选序号是请求级状态：降级一旦发生，本请求后续的工具轮继续用当前候选，
		// 不回退到主模型。
		var cur candidateCursor

		for iter := 0; iter < al.cfg.MaxLoop; iter++ {
			// 工具执行期间调用方取消后不再发起 LLM 请求，整轮随 ctx 错误收束。
			if err := ctx.Err(); err != nil {
				yield(nil, fmt.Errorf("agent loop: %w", err))
				return
			}

			var roundThink strings.Builder
			var toolCalls []llm.ToolCall

			var ok bool
			messages, cur, ok = al.runModelCall(ctx, messages, tools, &cur, &roundThink, &toolCalls, yield)
			if !ok {
				return
			}

			// No tool calls → final answer delivered, we're done
			if len(toolCalls) == 0 {
				return
			}

			// Execute tool calls and yield tool result events
			events, updatedMsgs, allTerminate := al.cfg.ToolExec.ExecuteToolCalls(
				ctx, messages, toolCalls, roundThink.String(),
			)
			messages = updatedMsgs
			for _, ev := range events {
				if !yield(ev, nil) {
					return // caller stopped consuming
				}
			}

			// All tools requested termination → no more LLM calls needed
			if allTerminate {
				return
			}
		}

		// Safety net: max loop iterations exceeded
		yield(nil, maxIterationsErr(al.cfg.MaxLoop))
	}
}

// candidateCursor 请求级的候选推进状态：当前候选序号与状态代次。
type candidateCursor struct {
	// idx 当前候选在链上的序号。
	idx int
	// epoch 状态代次，上报失败时带回。
	epoch uint64
	// acquired 是否已从持有者取过候选。未取过时由 runModelCall 首次 Acquire。
	acquired bool
}

// runModelCall 执行一次模型调用，内部完成候选选择、重试与切换。
//
// 返回更新后的历史（跨方言切换时清洗过 thinking）、本次使用的候选序号，
// 以及 ok=false 表示调用方已停止消费或本次调用已终止。
func (al *AgentLoop) runModelCall(
	ctx context.Context,
	messages []llm.Message,
	tools []llm.ToolDefinition,
	cur *candidateCursor,
	roundThink *strings.Builder,
	toolCalls *[]llm.ToolCall,
	yield func(*llm.Event, error) bool,
) ([]llm.Message, candidateCursor, bool) {
	// 无持有者时是改造前的行为：单模型调用，失败即失败，不重试不切换。
	if al.cfg.Chain == nil {
		for event, err := range al.client(0).StreamChat(ctx, messages, tools) {
			if err != nil {
				yield(nil, fmt.Errorf("stream chat: %w", err))
				return messages, *cur, false
			}
			roundThink.WriteString(event.Think)
			if !yield(event, nil) {
				return messages, *cur, false
			}
			if event.Done {
				*toolCalls = event.ToolCalls
			}
		}
		return messages, *cur, true
	}

	chain := al.cfg.Chain
	idx := cur.idx
	epoch := cur.epoch

	// 候选只在请求开始时取一次：降级一旦发生，后续工具轮继续用当前候选。
	if !cur.acquired {
		acq := chain.Acquire()
		if acq.FastFail {
			// 链耗尽短冷却生效：直接快速失败。
			yield(nil, fmt.Errorf("agent loop: %w", llm.ErrChainExhausted))
			return messages, *cur, false
		}
		idx = acq.Index
		epoch = acq.Epoch
		cur.acquired = true
		// 冷却窗口内由备用候选服务的请求也要产出一次降级通知。
		if acq.ServedByFallback {
			notice := al.buildNotice(llm.NoticeKindServedByFallback, idx, chain.CandidateAt(0), "")
			notice.ToModel = chain.CandidateAt(idx).Model
			notice.ToProvider = chain.CandidateAt(idx).Provider
			if !yield(al.noticeEvent(notice), nil) {
				return messages, *cur, false
			}
		}
	}
	cur.idx = idx
	cur.epoch = epoch

	// 本次模型调用内的上游调用预算：每候选尝试预算 × 链长。
	budget := chain.Budget()
	// 本候选已尝试的次数（含本次）。
	attempts := 0

	for {
		if budget <= 0 {
			// 跨链累计调用触顶：不再尝试下一级候选。
			yield(nil, fmt.Errorf("agent loop: %w", llm.ErrChainExhausted))
			return messages, *cur, false
		}
		budget--
		attempts++

		var produced bool
		var partial strings.Builder
		var partialThink strings.Builder
		var streamErr error
		for event, err := range al.client(idx).StreamChat(ctx, messages, tools) {
			if err != nil {
				streamErr = err
				break
			}
			if event.Delta != "" || event.Think != "" {
				produced = true
			}
			partial.WriteString(event.Delta)
			partialThink.WriteString(event.Think)
			if !yield(event, nil) {
				return messages, *cur, false
			}
			if event.Done {
				*toolCalls = event.ToolCalls
			}
		}

		if streamErr == nil {
			// 本轮工具调用消息里的 thinking 只取成功那次尝试的产出：
			// 失败尝试的半截 thinking 不进模型重放上下文。
			roundThink.Reset()
			roundThink.WriteString(partialThink.String())
			// 成功：主模型成功时结算降级状态，可能产出恢复通知。
			if restore := chain.ReportSuccess(idx); restore.Restored {
				notice := al.buildNotice(llm.NoticeKindRestored, idx, restore.From, "")
				notice.ToModel = chain.CandidateAt(0).Model
				notice.ToProvider = chain.CandidateAt(0).Provider
				if !yield(al.noticeEvent(notice), nil) {
					return messages, *cur, false
				}
			}
			return messages, *cur, true
		}

		category, retryAfter := llm.Classify(streamErr)
		res := chain.ReportFailure(idx, FailureInput{
			Category:   category,
			RetryAfter: retryAfter,
			Epoch:      epoch,
			Attempts:   attempts,
			Produced:   produced,
		})
		epoch = res.Epoch
		cur.idx = idx
		cur.epoch = epoch

		switch res.Action {
		case ActionRetry:
			if !al.waitBackoff(ctx, res.Backoff) {
				yield(nil, fmt.Errorf("agent loop: %w", ctx.Err()))
				return messages, *cur, false
			}
			continue
		case ActionSwitch:
			// 降级通知在切换瞬间发出，早于备用候选的任何产出（R19）。
			notice := al.buildNotice(llm.NoticeKindSwitched, idx, chain.CandidateAt(idx), string(category))
			notice.ToModel = res.Candidate.Model
			notice.ToProvider = res.Candidate.Provider
			notice.PartialDelta = partial.String()
			notice.PartialThink = partialThink.String()
			if !yield(al.noticeEvent(notice), nil) {
				return messages, *cur, false
			}
			idx = res.NextIndex
			cur.idx = idx
			attempts = 0
			// 换候选后重放同一份历史：thinking 需按目标方言清洗。
			messages = cleanThinkingForDialect(messages, al.dialectOf(idx))
			continue
		default:
			// 终止：链路耗尽或不可降级。
			notice := al.buildNotice(llm.NoticeKindFailed, idx, nil, string(category))
			notice.Code = al.terminateCode(category)
			notice.PartialDelta = partial.String()
			notice.PartialThink = partialThink.String()
			if !yield(al.noticeEvent(notice), nil) {
				return messages, *cur, false
			}
			chain.ReportChainExhausted(category)
			yield(nil, fmt.Errorf("stream chat: %w", streamErr))
			return messages, *cur, false
		}
	}
}

// RunNonStreaming executes the non-streaming agent loop, returning the final
// answer string. It calls Chat, collects tool calls, executes tools, and loops
// until no tool calls remain or all tools signal terminate.
func (al *AgentLoop) RunNonStreaming(ctx context.Context, messages []llm.Message, tools []llm.ToolDefinition) (string, error) {
	// 候选序号是请求级状态：降级一旦发生，后续工具轮继续用当前候选。
	var cur candidateCursor

	for iter := 0; iter < al.cfg.MaxLoop; iter++ {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("agent loop: %w", err)
		}

		result, msgs, nextCur, err := al.chatModelCall(ctx, messages, tools, &cur)
		if err != nil {
			return "", err
		}
		messages, cur = msgs, nextCur

		// No tool calls → return the content as final answer
		if len(result.ToolCalls) == 0 {
			return result.Content, nil
		}

		// Execute tool calls
		events, updatedMsgs, allTerminate := al.cfg.ToolExec.ExecuteToolCalls(
			ctx, messages, result.ToolCalls, result.Thinking,
		)
		messages = updatedMsgs
		if al.cfg.OnToolResult != nil {
			for _, ev := range events {
				al.cfg.OnToolResult(ctx, ev)
			}
		}

		if allTerminate {
			return result.Content, nil
		}
	}

	return "", maxIterationsErr(al.cfg.MaxLoop)
}

// chatModelCall 执行一次非流式模型调用，内部完成候选选择、重试与切换。
//
// 与流式路径一致，候选只在请求开始时取一次：降级一旦发生，本请求后续的工具轮
// 继续用当前候选，不回退到主模型。
func (al *AgentLoop) chatModelCall(
	ctx context.Context,
	messages []llm.Message,
	tools []llm.ToolDefinition,
	cur *candidateCursor,
) (*llm.ChatResult, []llm.Message, candidateCursor, error) {
	// 无持有者时是改造前的行为：单模型调用，失败即失败，不重试不切换。
	if al.cfg.Chain == nil {
		result, err := al.client(0).Chat(ctx, messages, tools)
		if err != nil {
			return nil, messages, *cur, fmt.Errorf("chat: %w", err)
		}
		return result, messages, *cur, nil
	}

	chain := al.cfg.Chain
	idx := cur.idx
	epoch := cur.epoch

	if !cur.acquired {
		acq := chain.Acquire()
		if acq.FastFail {
			return nil, messages, *cur, fmt.Errorf("agent loop: %w", llm.ErrChainExhausted)
		}
		idx = acq.Index
		epoch = acq.Epoch
		cur.acquired = true
		if acq.ServedByFallback {
			notice := al.buildNotice(llm.NoticeKindServedByFallback, idx, chain.CandidateAt(0), "")
			notice.ToModel = chain.CandidateAt(idx).Model
			notice.ToProvider = chain.CandidateAt(idx).Provider
			al.emitNotice(ctx, notice)
		}
	}
	cur.idx = idx
	cur.epoch = epoch

	budget := chain.Budget()
	attempts := 0

	for {
		if budget <= 0 {
			return nil, messages, *cur, fmt.Errorf("agent loop: %w", llm.ErrChainExhausted)
		}
		budget--
		attempts++

		result, err := al.client(idx).Chat(ctx, messages, tools)
		if err == nil {
			if restore := chain.ReportSuccess(idx); restore.Restored {
				notice := al.buildNotice(llm.NoticeKindRestored, idx, restore.From, "")
				notice.ToModel = chain.CandidateAt(0).Model
				notice.ToProvider = chain.CandidateAt(0).Provider
				al.emitNotice(ctx, notice)
			}
			return result, messages, *cur, nil
		}

		category, retryAfter := llm.Classify(err)
		res := chain.ReportFailure(idx, FailureInput{
			Category:   category,
			RetryAfter: retryAfter,
			Epoch:      epoch,
			Attempts:   attempts,
		})
		epoch = res.Epoch
		cur.idx = idx
		cur.epoch = epoch

		switch res.Action {
		case ActionRetry:
			if !al.waitBackoff(ctx, res.Backoff) {
				return nil, messages, *cur, fmt.Errorf("agent loop: %w", ctx.Err())
			}
			continue
		case ActionSwitch:
			notice := al.buildNotice(llm.NoticeKindSwitched, idx, chain.CandidateAt(idx), string(category))
			notice.ToModel = res.Candidate.Model
			notice.ToProvider = res.Candidate.Provider
			al.emitNotice(ctx, notice)
			idx = res.NextIndex
			cur.idx = idx
			attempts = 0
			// 换候选后重放同一份历史：thinking 需按目标方言清洗。
			messages = cleanThinkingForDialect(messages, al.dialectOf(idx))
			continue
		default:
			notice := al.buildNotice(llm.NoticeKindFailed, idx, nil, string(category))
			notice.Code = al.terminateCode(category)
			al.emitNotice(ctx, notice)
			chain.ReportChainExhausted(category)
			return nil, messages, *cur, fmt.Errorf("chat: %w", err)
		}
	}
}

// waitBackoff 退避等待。用 timer 而非 sleep，便于 ctx 取消时立即返回。
func (al *AgentLoop) waitBackoff(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// emitNotice 走回调下发通知（非流式链路）。
func (al *AgentLoop) emitNotice(ctx context.Context, notice *llm.ModelNotice) {
	if al.cfg.OnNotice != nil {
		al.cfg.OnNotice(ctx, notice)
	}
}

// noticeEvent 把通知包成事件。通知事件的 Author 不是 assistant，
// 持久化适配层据此不把它写进配对历史。
func (al *AgentLoop) noticeEvent(notice *llm.ModelNotice) *llm.Event {
	return &llm.Event{
		Author: llm.AuthorNotice,
		Notice: notice,
	}
}

// buildNotice 构造通知载荷。from 为切换前的候选，nil 时取当前候选。
func (al *AgentLoop) buildNotice(kind string, idx int, from *ChainCandidate, reason string) *llm.ModelNotice {
	notice := &llm.ModelNotice{
		Kind:   kind,
		Reason: reason,
	}
	if al.cfg.Chain == nil {
		return notice
	}
	if from != nil {
		notice.FromModel = from.Model
		notice.FromProvider = from.Provider
	} else if cur := al.cfg.Chain.CandidateAt(idx); cur != nil {
		notice.FromModel = cur.Model
		notice.FromProvider = cur.Provider
	}
	if kind == llm.NoticeKindFailed {
		notice.Code = reason
	}
	notice.CooldownSeconds = int(al.cfg.Chain.CooldownRemaining().Seconds())
	return notice
}

// terminateCode 终止原因码。
//
// 取消是用户主动行为，不是模型故障；候选链跑完说明「所有候选都没成」，
// 与「不知道哪错了」对用户是两回事，因此单列一个链路级码。
func (al *AgentLoop) terminateCode(category llm.ErrorCategory) string {
	if category == llm.CategoryCanceled {
		return string(llm.CategoryCanceled)
	}
	if al.cfg.Chain != nil && al.cfg.Chain.Len() > 1 {
		return llm.ChainExhaustedCode
	}
	return string(category)
}

// dialectOf 返回候选的协议方言。
func (al *AgentLoop) dialectOf(idx int) string {
	if al.cfg.Chain == nil {
		return ""
	}
	cand := al.cfg.Chain.CandidateAt(idx)
	if cand == nil {
		return ""
	}
	return llm.DialectOf(cand.Provider)
}
