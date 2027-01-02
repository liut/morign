package api

import (
	"context"
	"time"

	"github.com/liut/morign/pkg/models/corpus"
	"github.com/liut/morign/pkg/services/agent"
	"github.com/liut/morign/pkg/services/llm"
	"github.com/liut/morign/pkg/services/stores"
	"github.com/liut/morign/pkg/settings"
	"github.com/liut/morign/pkg/utils/words"
)

// turnOutcome 是消费一遍 agent loop 的结果，供调用方写终态。
type turnOutcome struct {
	answer   string
	think    string
	usage    *llm.Usage
	finish   llm.FinishReason
	runErr   error
	failCode string // 失败反馈的类别码，由终止通知带出
	toolRan  bool
}

// consumeTurn 是流式轮次的唯一内核：事件 → 对外 ChatMessage 的转换、
// 原始记录/工具记录/usage 的持久化、错误与 done 事件的收口，全部在此。
// 旧 SSE 路径与异步 worker 共用，事件语义只有一份实现。
// write 负责投递（旧路径写 ResponseWriter，worker 写事件日志+hub），
// 内核不感知投递对象的失败——投递方断连由执行上下文取消表达。
func (a *api) consumeTurn(ctx context.Context, loop *agent.AgentLoop, ccr *chatRequest, write func(*ChatMessage)) turnOutcome {
	outcome := turnOutcome{}
	chunkIdx := 0
	lastWriteEmpty := false
	tracker := newTurnToolTracker()
	cctx := contextWithTurnTracker(ctx, tracker)

	for event, err := range loop.Run(cctx, ccr.messages, ccr.tools) {
		if err != nil {
			logger().Info("agent loop error", "err", err)
			outcome.runErr = err
			break
		}

		// 通知事件：降级、恢复或终止。写一条带通知字段的消息，不累加进 answer。
		if event.Notice != nil {
			notice := event.Notice
			if notice.Kind == llm.NoticeKindFailed {
				outcome.failCode = notice.Code
			}
			var partial string
			outcome.answer, outcome.think, partial = applyNotice(outcome.answer, outcome.think, notice)
			// 被截掉的半截文本只进原始记录，不进配对历史：配对历史里只有最终
			// 那次成功产出的完整答案。
			if partial != "" {
				if err := a.rnr.AppendRawMessage(context.WithoutCancel(cctx), ccr.cs.GetID(), "assistant", partial); err != nil {
					logger().Info("persist partial record fail", "err", err)
				}
			}
			chunkIdx++
			var cm ChatMessage
			cm.ModelFallback = modelFallbackForJSON(notice, langFrom(ctx))
			write(&cm)
			continue
		}

		if event.ToolResult != nil {
			tracker.called.Store(true)
			// 工具轨迹落原始记录：客户端断开也不该丢。
			if err := a.rnr.Persist(context.WithoutCancel(cctx), ccr.cs.GetID(), event); err != nil {
				logger().Info("persist tool record fail", "err", err)
			}
			// 工具结果也下发：前端据此把工具卡片从「已发起」更新到终态。
			// 取消路径在执行层整批丢弃，不会走到这里，取消不会被伪装成失败。
			chunkIdx++
			var cm ChatMessage
			applyToolResult(&cm, event)
			write(&cm)
			continue
		}

		var cm ChatMessage
		cmf := &cm
		cmf.Delta = event.Delta
		cmf.Think = event.Think

		outcome.answer += event.Delta
		outcome.think += event.Think

		if event.Usage != nil {
			outcome.usage = event.Usage
		}

		if event.Done {
			outcome.finish = event.StopReason

			if len(event.ToolCalls) > 0 && event.StopReason == llm.FinishReasonToolCalls {
				applyToolCalls(cmf, event, ccr.cs.GetID())
				chunkIdx++
				write(cmf)
			}

			if event.Usage != nil {
				meta := map[string]any{
					"prompt":     ccr.prompt,
					"answerHead": words.TakeHead(outcome.answer, 12, ".."),
					"answerTail": words.TakeTail(outcome.answer, 15, ".."),
				}
				if len(event.ResponseID) > 0 {
					meta["resposeID"] = event.ResponseID
				}
				if err := a.rnr.Persist(context.WithoutCancel(ctx), ccr.cs.GetID(), &llm.Event{
					Author:   "assistant",
					Usage:    event.Usage,
					Model:    event.Model,
					MsgCount: ccr.msgCount,
					Meta:     meta,
				}); err != nil {
					logger().Info("persist usage fail", "err", err)
				}
			}

			lastWriteEmpty = false
			continue
		}

		isEmpty := event.Delta == "" && event.Think == "" && len(cm.ToolCalls) == 0
		if !isEmpty || !lastWriteEmpty {
			chunkIdx++
			write(&cm)
		}
		lastWriteEmpty = isEmpty
	}

	logger().Info("turn consume", "answer_len", len(outcome.answer), "finish", outcome.finish)

	if len(outcome.answer) > 0 {
		// 原始记录与请求解绑：客户端断开也不该丢掉这段对话。
		if err := a.rnr.Persist(context.WithoutCancel(ctx), ccr.cs.GetID(), &llm.Event{
			Author:     "assistant",
			Delta:      outcome.answer,
			Think:      outcome.think,
			UserPrompt: ccr.prompt,
		}); err != nil {
			logger().Info("persist fail", "err", err)
		}
	}

	if settings.Current.QAChatLog && len(outcome.answer) > 0 {
		in := corpus.ChatLogBasic{
			ChatID:   ccr.cs.GetOID(),
			Question: ccr.prompt,
			Answer:   outcome.answer,
		}
		in.MetaAddKVs("ip", ccr.remoteIP)
		if outcome.usage != nil {
			in.MetaAddKVs("usage", outcome.usage)
		}
		if _, err := stores.Sgt().Corpus().CreateChatLog(context.WithoutCancel(ctx), in); err != nil {
			logger().Info("save chat log fail", "err", err)
		}
	}

	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()

	// 失败反馈先于结束消息：前端据此区分失败与正常结束。
	if outcome.runErr != nil {
		if outcome.failCode == "" {
			outcome.failCode = llmErrorCode(outcome.runErr)
		}
		var cm ChatMessage
		cm.Error = chatErrorForJSON(outcome.failCode, langFrom(ctx))
		write(&cm)
	}

	var doneCm ChatMessage
	doneCm.ConversationID = ccr.cs.GetID()
	doneCm.FinishReason = string(outcome.finish)

	history, err := ccr.cs.ListHistory(tctx)
	if err == nil && len(history) > 0 {
		title, err := stores.GetHistorySummary(tctx, history)
		if err == nil {
			doneCm.Title = title
		}
	}
	write(&doneCm)

	outcome.toolRan = tracker.called.Load()
	return outcome
}
