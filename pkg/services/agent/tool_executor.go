package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/liut/morign/pkg/models/convo"
	"github.com/liut/morign/pkg/models/mcps"
	"github.com/liut/morign/pkg/services/llm"
	"github.com/liut/morign/pkg/services/tools"
	"github.com/liut/morign/pkg/settings"
	"github.com/liut/morign/pkg/utils/words"
)

// ToolResultSpiller 把工具结果全文写入原始记录，返回可回读的 handle。
// 由存储层实现：轮次、会话与归属一律由服务端从上下文推导。
type ToolResultSpiller interface {
	SpillToolResult(ctx context.Context, in convo.ToolRecordSpill) (string, error)
}

// ToolExecutor 封装工具调用循环逻辑
type ToolExecutor struct {
	toolreg *tools.Registry

	// Spiller 把超限的工具结果全文写入原始记录，返回可回读的 handle。
	// handle 随预览一并给模型，模型可用 tool_result_read 分页回读全文。
	// 可选，nil 时不外溢。
	Spiller ToolResultSpiller

	// BeforeToolCall 在每个工具调用前执行。返回 block=true 时阻止工具执行，
	// reason 作为 error 内容写入 ToolResult。可选，nil 时跳过。
	// 同一批次的工具并发执行，钩子会被并发调用。
	BeforeToolCall func(ctx context.Context, name string, params map[string]any) (block bool, reason string)

	// AfterToolCall 在每个工具成功执行后调用，可修改 result。
	// 返回的 map 会替代原 result 用于后续格式化。可选，nil 时跳过。
	// 同一批次的工具并发执行，钩子会被并发调用。
	AfterToolCall func(ctx context.Context, name string, result map[string]any) map[string]any
}

// NewToolExecutor 创建 ToolExecutor
func NewToolExecutor(toolreg *tools.Registry) *ToolExecutor {
	return &ToolExecutor{toolreg: toolreg}
}

// ExecuteToolCalls 执行单轮工具调用（并发），返回事件列表、更新后的消息和 allTerminate。
// allTerminate 在本次所有 tool 都标记 terminate 时为 true。
// 每个 tool call 恰好产出一个结果，失败的调用也产出结构化错误结果，保证
// assistant 消息里的 tool_calls 与后续 tool message 一一配对。
func (e *ToolExecutor) ExecuteToolCalls(ctx context.Context, messages []llm.Message, toolCalls []llm.ToolCall, think string) ([]*llm.Event, []llm.Message, bool) {
	if len(toolCalls) == 0 {
		return nil, messages, false
	}

	origLen := len(messages)

	messages = append(messages, llm.Message{
		Role:      llm.RoleAssistant,
		Thinking:  think,
		ToolCalls: toolCalls,
	})

	n := len(toolCalls)
	results := make([]*llm.Event, n)
	var wg sync.WaitGroup
	wg.Add(n)

	// 同一批次的调用按给定顺序编号：并发执行打乱了完成顺序，序号负责还原配对关系。
	seqBase := 0
	if c, ok := ctx.Value(toolSeqKey{}).(*ToolSeqCounter); ok {
		seqBase = c.Next(n)
	}

	for i, tc := range toolCalls {
		go func(idx int, tc llm.ToolCall) {
			defer wg.Done()
			results[idx] = e.callTool(ctx, tc, seqBase+idx)
		}(i, tc)
	}

	wg.Wait()

	// 客户端取消是请求终止而非工具故障：整批丢弃，不产出任何模型可见的工具结果，
	// 消息保持传入原样；agent loop 下一轮 LLM 调用随 ctx 错误收束，轮次走 interrupted。
	if err := ctx.Err(); err != nil {
		slog.Info("tool calls canceled by caller", "err", err, "calls", n)
		return nil, messages[:origLen], false
	}

	// Collect results in call order, build messages
	events := make([]*llm.Event, 0, n)
	allTerminate := true
	for i, ev := range results {
		if ev == nil {
			// 工具 goroutine 未落结果（如 runtime.Goexit），补一个错误结果维持与 tool_calls 的配对。
			ev = toolErrorResult(toolCalls[i].ID, toolCalls[i].Function.Name,
				llm.ToolErrorExecutionFailed, "tool call did not complete",
				string(toolCalls[i].Function.Arguments), seqBase+i, 0)
		}
		if !ev.ToolResult.Terminate {
			allTerminate = false
		}
		events = append(events, ev)
		messages = append(messages, llm.Message{
			Role:       llm.RoleTool,
			Content:    ev.ToolResult.Content,
			ToolCallID: toolCalls[i].ID,
		})
	}

	return events, messages, allTerminate
}

// spillToolResult 在结果超限时把全文写入原始记录，并把 handle 追加到预览尾部。
// 落库失败时降级为纯截断文本：外溢是增强，不该让工具调用失败。
// 回读工具自身的结果不再外溢，否则读—截断—再读会成环。
func (e *ToolExecutor) spillToolResult(ctx context.Context, tc llm.ToolCall, seq int, args, full, status, code string, durationMS int) string {
	preview := truncateToolResult(full)
	if e.Spiller == nil || preview == full || tc.Function.Name == tools.ToolNameToolResultRead {
		return preview
	}
	handle, err := e.Spiller.SpillToolResult(ctx, convo.ToolRecordSpill{
		Seq:        seq,
		CallID:     tc.ID,
		ToolName:   tc.Function.Name,
		Arguments:  args,
		Status:     status,
		Content:    full,
		Preview:    preview,
		Spilled:    true,
		ErrorCode:  code,
		DurationMS: durationMS,
	})
	if err != nil {
		slog.Warn("spill tool result fail", "tool", tc.Function.Name, "err", err)
		return preview
	}
	return preview + spillNotice(handle)
}

// spillNotice 是随预览给模型的回读提示。
func spillNotice(handle string) string {
	return fmt.Sprintf("\n[result truncated: call %s with handle=%q to read the rest]",
		tools.ToolNameToolResultRead, handle)
}

// toolResultText 优先提取 content 数组中的 text，否则使用 structuredContent，最后序列化为 JSON
func toolResultText(result map[string]any) string {
	if result == nil {
		return ""
	}
	// 优先提取 content 数组中的 text
	if text := contentText(result["content"]); text != "" {
		return text
	}
	// 备选：使用 structuredContent
	if sc, ok := result["structuredContent"].(string); ok {
		return sc
	}
	if sc, ok := result["structuredContent"].(map[string]any); ok {
		if s, ok := sc["text"].(string); ok {
			return s
		}
		if b, err := json.Marshal(sc); err == nil {
			return string(b)
		}
	}
	// 最后：序列化为 JSON
	if b, err := json.Marshal(result); err == nil {
		return string(b)
	}
	return ""
}

// truncateToolResult 按 rune 截断超长结果，保留头部 3/4 与尾部 1/4 并附截断说明；
// 上限为 0 或未超限时原样返回。省略说明计入上限，总长度不超过上限。
func truncateToolResult(text string) string {
	limit := settings.Current.ToolResultMaxChars
	if limit <= 0 {
		return text
	}
	size := utf8.RuneCountInString(text)
	if size <= limit {
		return text
	}
	headLen, tailLen, notice := truncSplit(limit, size)
	if notice == "" {
		// 上限容不下任何省略说明，只保留头部
		return words.TakeHead(text, limit)
	}
	return words.TakeHead(text, headLen) + notice + words.TakeTail(text, tailLen)
}

// callTool 执行单次工具调用。失败转成结构化错误结果，保证每个 tool call 恰好一个结果；
// 调用方 ctx 取消时返回 nil（无结果），由 ExecuteToolCalls 整批丢弃。
// 计时从入口起算：类型校验、参数解析、前置钩子、执行与后置钩子都计入耗时，
// 被拒、参数非法与 panic 这三条前置失败路径同样带真实耗时。
func (e *ToolExecutor) callTool(ctx context.Context, tc llm.ToolCall, seq int) (ev *llm.Event) {
	start := time.Now()
	args := string(tc.Function.Arguments)
	defer func() {
		if r := recover(); r != nil {
			slog.Error("tool call panic recovered", "tool", tc.Function.Name, "panic", r)
			ev = toolErrorResult(tc.ID, tc.Function.Name, llm.ToolErrorPanic, fmt.Sprintf("%v", r), args, seq, elapsedMS(start))
		}
	}()

	slog.Info("chat", "toolCallID", tc.ID, "toolCallType", tc.Type, "toolCallName", tc.Function.Name)

	if tc.Type != "function" {
		return toolErrorResult(tc.ID, tc.Function.Name, llm.ToolErrorUnsupportedType, tc.Type, args, seq, elapsedMS(start))
	}

	var parameters map[string]any
	if args != "" && args != "{}" {
		if err := json.Unmarshal(tc.Function.Arguments, &parameters); err != nil {
			slog.Info("chat", "toolCallID", tc.ID, "args", args, "err", err)
			return toolErrorResult(tc.ID, tc.Function.Name, llm.ToolErrorInvalidArguments, err.Error(), args, seq, elapsedMS(start))
		}
	}
	if parameters == nil {
		parameters = make(map[string]any)
	}

	// Before hook
	if e.BeforeToolCall != nil {
		block, reason := e.BeforeToolCall(ctx, tc.Function.Name, parameters)
		if block {
			return toolErrorResult(tc.ID, tc.Function.Name, llm.ToolErrorRejected, reason, args, seq, elapsedMS(start))
		}
	}

	content, err := e.toolreg.Invoke(ctx, tc.Function.Name, parameters)
	if err != nil {
		if ctx.Err() != nil {
			slog.Info("tool call canceled by caller", "toolCallName", tc.Function.Name, "err", ctx.Err())
			return nil
		}
		slog.Info("invokeTool fail", "toolCallName", tc.Function.Name, "err", err)
		return toolErrorResult(tc.ID, tc.Function.Name, llm.ToolErrorExecutionFailed, err.Error(), args, seq, elapsedMS(start))
	}

	// After hook
	if e.AfterToolCall != nil {
		content = e.AfterToolCall(ctx, tc.Function.Name, content)
	}

	// Extract terminate from result
	terminate := false
	if t, ok := content["terminate"]; ok {
		if tb, ok := t.(bool); ok {
			terminate = tb
		}
	}

	status, code := llm.ToolStatusOK, ""
	if mcps.IsToolError(content) {
		status, code = llm.ToolStatusError, llm.ToolErrorToolError
	}
	full := toolResultText(content)
	durationMS := elapsedMS(start)

	// 业务错误随调用成功返回、只入库不经过任何日志路径：在分类点打 Warn，
	// detail 是模型将看到的同款文本，callID 可与前端错误帧对上。
	if status == llm.ToolStatusOK {
		slog.Info("invokeTool ok", "toolCallName", tc.Function.Name,
			"content", tools.ResultLogs(content))
	} else {
		slog.Warn("invokeTool business error", "toolCallName", tc.Function.Name,
			"callID", tc.ID, "detail", words.TakeHead(full, 300, ".."))
	}

	return toolResultEvent(tc.ID, tc.Function.Name,
		e.spillToolResult(ctx, tc, seq, args, full, status, code, durationMS),
		terminate, status, code, args, seq, durationMS, utf8.RuneCountInString(full))
}

// elapsedMS 返回自 start 起的耗时毫秒。
func elapsedMS(start time.Time) int {
	return int(time.Since(start).Milliseconds())
}

// toolResultEvent 构造一个工具结果事件。
// runeCount 是结果内容的原始字符数，与可能已截断的 content 分开统计。
func toolResultEvent(callID, name, content string, terminate bool, status, code, args string, seq, durationMS, runeCount int) *llm.Event {
	return &llm.Event{
		ID:        llm.NewEventID(),
		Timestamp: time.Now(),
		Author:    name,
		ToolResult: &llm.ToolResult{
			CallID:     callID,
			Name:       name,
			Content:    content,
			Terminate:  terminate,
			Status:     status,
			ErrorCode:  code,
			Arguments:  args,
			Seq:        seq,
			DurationMS: durationMS,
			RuneCount:  runeCount,
		},
	}
}

// toolErrorResult 构造一个失败调用的工具结果事件，错误码决定执行状态。
// 错误文本同样受 ToolResultMaxChars 约束，避免超长错误撑爆上下文；
// 字符数按未截断的原文统计。
func toolErrorResult(callID, name, code, detail, args string, seq, durationMS int) *llm.Event {
	status := llm.ToolStatusError
	if code == llm.ToolErrorRejected {
		status = llm.ToolStatusRejected
	}
	full := formatToolError(name, code, detail)
	return toolResultEvent(callID, name, truncateToolResult(full),
		false, status, code, args, seq, durationMS, utf8.RuneCountInString(full))
}

// formatToolError 生成对模型可见的错误文本，给出可行动的信息而非裸错误串。
// rejected 与 permission_denied 保留拒绝理由原文，其余给出带上下文的说明。
func formatToolError(name, code, detail string) string {
	switch code {
	case llm.ToolErrorRejected, llm.ToolErrorPermissionDenied:
		return detail
	case llm.ToolErrorInvalidArguments:
		return fmt.Sprintf("tool %q was called with invalid arguments: %s. Arguments must be a JSON object matching the tool's input schema.", name, detail)
	case llm.ToolErrorUnsupportedType:
		return fmt.Sprintf("tool %q was called with unsupported type %q. Only \"function\" tool calls are executed.", name, detail)
	case llm.ToolErrorPanic:
		return fmt.Sprintf("tool %q panicked during execution: %s. The call did not complete.", name, detail)
	case llm.ToolErrorExecutionFailed:
		return fmt.Sprintf("tool %q failed to execute: %s", name, detail)
	default:
		return fmt.Sprintf("tool %q failed: %s", name, detail)
	}
}

// contentText 提取 content 数组里首个非空 text 字段。
// mcps.BuildTool*Result 构造的 content 是 []map[string]any，JSON 反序列化的结果是 []any。
func contentText(content any) string {
	switch items := content.(type) {
	case []map[string]any:
		for _, item := range items {
			if text, ok := item["text"].(string); ok && text != "" {
				return text
			}
		}
	case []any:
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := m["text"].(string); ok && text != "" {
				return text
			}
		}
	}
	return ""
}

// truncSplit 计算头部与尾部的字符数及省略说明，使三者总长不超过 limit。
// 省略说明的长度随其中数字的位数变化，按上限预留只会偏保守，故不会超限。
// 省略说明过长时逐级降级为更短的说明。
func truncSplit(limit, size int) (headLen, tailLen int, notice string) {
	for _, format := range []truncNoticeFormat{truncNoticeFull, truncNoticeShort, truncNoticeMinimal} {
		payload := limit - utf8.RuneCountInString(format(limit, limit, size))
		if payload <= 0 {
			continue
		}
		headLen = payload * 3 / 4
		tailLen = payload - headLen
		return headLen, tailLen, format(headLen, tailLen, size)
	}
	return 0, 0, ""
}

// truncNoticeFormat 是省略说明的格式，%d 依次为头部字符数、尾部字符数、总字符数。
type truncNoticeFormat func(headLen, tailLen, size int) string

func truncNoticeFull(headLen, tailLen, size int) string {
	return fmt.Sprintf(
		"\n[truncated: showing the first %d and last %d of %d characters; narrow the query or page through the source to get the rest]",
		headLen, tailLen, size)
}

func truncNoticeShort(headLen, tailLen, size int) string {
	return fmt.Sprintf("\n[truncated: first %d + last %d of %d chars]", headLen, tailLen, size)
}

func truncNoticeMinimal(headLen, tailLen, size int) string {
	return "\n[truncated]"
}
