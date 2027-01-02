package api

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/liut/morign/pkg/models/aigc"
	"github.com/liut/morign/pkg/models/channel"
	"github.com/liut/morign/pkg/models/convo"
	"github.com/liut/morign/pkg/models/mcps"
	"github.com/liut/morign/pkg/services/agent"
	"github.com/liut/morign/pkg/services/channels"
	"github.com/liut/morign/pkg/services/channels/feishu"
	"github.com/liut/morign/pkg/services/channels/wecom"
	"github.com/liut/morign/pkg/services/llm"
	"github.com/liut/morign/pkg/services/stores"
	"github.com/liut/morign/pkg/services/tools"
	"github.com/liut/morign/pkg/settings"
)

// channelHandler holds dependencies for handling channel messages.
type channelHandler struct {
	sto      stores.Storage
	llm      llm.Client
	toolreg  *tools.Registry
	toolExec *agent.ToolExecutor
	rnr      *Runner
	// chain 候选链状态持有者，与 Web 侧共享同一个实例：
	// 冷却窗口与不可用标记在进程内必须一致。
	chain *agent.ModelChain
}

// InitChannels initializes channel adapters from preset configuration.
func InitChannels(r chi.Router, preset *aigc.Preset, sto stores.Storage, llmClient llm.Client, toolreg *tools.Registry, chain *agent.ModelChain) error {

	// init Channels
	channels.RegisterChannel("feishu", feishu.New)
	channels.RegisterChannel("wecom", wecom.New)

	if preset == nil || len(preset.Channels) == 0 {
		slog.Info("channel: no platforms configured")
		return nil
	}

	chandler := &channelHandler{
		sto:      sto,
		llm:      llmClient,
		toolreg:  toolreg,
		toolExec: newToolExecutor(toolreg, sto.Convo()),
		rnr:      newRunner(stores.NewSessionStore(sto), stores.NewHistoryStore(sto)),
		chain:    chain,
	}

	for name, cfg := range preset.Channels {
		if !cfg.Enable {
			slog.Debug("channel: skipping disabled channel", "name", name)
			continue
		}

		// Inject mode into config for channel factory
		channelConfig := cfg.Config
		if channelConfig == nil {
			channelConfig = make(map[string]any)
		}
		channelConfig["mode"] = cfg.Mode

		p, err := channels.NewChannel(name, channelConfig)
		if err != nil {
			slog.Warn("channel: create failed", "name", name, "error", err)
			continue
		}

		if err := p.Start(chandler.MessageHandler); err != nil {
			slog.Warn("channel: start failed", "name", name, "error", err)
			continue
		}

		// Register HTTP routes if channel supports webhook callback
		if httpRouter, ok := p.(channels.HTTPRouter); ok {
			callbackPath, _ := channelConfig["callback_path"].(string)
			if callbackPath == "" {
				callbackPath = "/" + name + "/callback"
			}
			httpRouter.RegisterHTTPRoutes(r, callbackPath, chandler.MessageHandler)
			slog.Info("channel: HTTP routes registered", "name", name, "path", callbackPath)
		}

		// 注册频道专属 MCP Server
		for _, mcpCfg := range cfg.MCPServers {
			sb := mcps.ServerBasic{
				Name:       mcpCfg.Name,
				URL:        os.ExpandEnv(mcpCfg.URL),
				TransType:  mcpCfg.TransType,
				HeaderCate: mcpCfg.HeaderCate,
				Channel:    p.Name(),
			}
			if err := chandler.toolreg.AddServer(context.Background(), &sb); err != nil {
				slog.Warn("channel: MCP server init failed", "channel", p.Name(), "server", mcpCfg.Name, "err", err)
			}
		}

		// Use name + mode as unique key to support multiple instances of same channel type
		key := name
		if cfg.Mode != "" {
			key = name + "-" + cfg.Mode
		}
		channels.TrackChannel(key, p, func() {
			chandler.toolreg.RemoveChannelTools(p.Name())
		})
		slog.Info("channel: started", "name", name, "mode", cfg.Mode, "key", key)
	}

	slog.Info("channel: manager initialized")
	return nil
}

// StopChannels stops all channel adapters.
func StopChannels() {
	channels.StopAll()
}

// MessageHandler processes incoming messages from channel adapters.
func (chh *channelHandler) MessageHandler(p channel.Channel, msg *channel.Message) {
	if chh == nil {
		slog.Error("channel: handler not initialized")
		return
	}

	ctx := context.Background()
	user, err := chh.sto.Convo().GetUserWith(ctx, msg.UserID)
	if err == nil {
		logger().Debug("found user", "id", user.ID, "userID", msg.UserID)
		ctx = ContextWithUser(ctx, user)
		if token, err := stores.LoadTokenWithUser(ctx, user.StringID()); err == nil {
			ctx = stores.OAuthContextWithToken(ctx, token)
		} else if tok, exp, ferr := IssueToken(ctx, user.StringID()); ferr == nil {
			// Fallback: 从 aurora 获取 token 并缓存
			ttl := time.Duration(exp) * time.Second
			if ttl <= 0 {
				logger().Warn("token fallback: invalid expiresIn, using default", "userID", user.StringID(), "expiresIn", exp)
				ttl = stores.TokenExpire
			}
			_ = stores.SaveTokenWithExpiry(ctx, user.StringID(), tok, ttl)
			ctx = stores.OAuthContextWithToken(ctx, tok)
			logger().Info("token fallback from aurora", "userID", user.StringID())
		} else {
			logger().Warn("token fallback failed", "userID", user.StringID(), "err", ferr)
		}
	} else {
		logger().Info("not found user", "userID", msg.UserID, "err", err)
	}

	ctx = mcps.ContextWithChannel(ctx, p.Name())

	// Check for commands at the beginning of content
	if cmd := DetectCommand(msg.Content); cmd.Name != "" {
		handled, err := cmd.Action(ctx, msg)
		if handled {
			replyMsg := "会话已重置，开始新对话"
			if err != nil {
				replyMsg = "指令执行失败，请重试"
			}
			if err := p.Reply(ctx, msg.ReplyCtx, replyMsg); err != nil {
				logger().Warn("reply after command failed", "err", err)
			}
			return
		}
		if err != nil {
			logger().Warn("command execution failed", "cmd", cmd.Name, "err", err)
		}
	}

	// Build the chat request
	cs := stores.GetOrCreateConversationBySessionKey(ctx, msg.SessionKey)

	slog.Info("channel: message received",
		"channel", p.Name(),
		"session", msg.SessionKey,
		"conversation", cs.GetID(),
		"user", msg.UserID,
		"content_len", len(msg.Content),
	)

	// 幂等：同一平台消息只执行一次。企微 HTTP 回调也汇合到这里，
	// 平台重投（企微最多重试三次、飞书按分钟级重投）不再重复调用模型与副作用工具。
	turnID, ok := chh.acquireChannelTurn(ctx, p, msg, cs)
	if !ok {
		return
	}
	ctx = stores.ContextWithTurnID(ctx, turnID)
	// 原始记录需要会话锚点：工具结果、消息都按它归属。
	ctx = stores.ContextWithConvoID(ctx, cs.GetID())

	// Detect streaming support
	if sr, ok := p.(channel.StreamReplier); ok {
		chh.handleStreamingReply(ctx, p, msg, sr, cs, turnID)
	} else {
		chh.handleRegularReply(ctx, p, msg, cs, turnID)
	}
}

// handleStreamingReply handles reply with streaming support (e.g., WeCom WebSocket).
// It delegates the agent loop to AgentLoop and manages the stream lifecycle on the handler side.
func (chh *channelHandler) handleStreamingReply(ctx context.Context, p channel.Channel, msg *channel.Message, sr channel.StreamReplier, cs stores.Conversation, turnID string) {
	// Build messages and get tools
	messages, tools := chh.buildChatMessagesAndTools(ctx, msg, cs)

	// Create AgentLoop to drive LLM calls + tool execution
	loop := agent.NewAgentLoop(agent.AgentLoopConfig{
		LLM:      chh.llm,
		ToolExec: chh.toolExec,
		MaxLoop:  settings.Current.MaxLoopIterations,
		Chain:    chh.chain,
	})

	var contentBuilder strings.Builder
	var streamID string
	tracker := newTurnToolTracker()
	ctx = contextWithTurnTracker(ctx, tracker)
	var runErr error
	// failCode 失败反馈的类别码，由终止通知带出。
	var failCode string

	for event, err := range loop.Run(ctx, messages, tools) {
		if err != nil {
			slog.Error("channel: agent loop error", "err", err)
			runErr = err
			errStr := channelErrorText(failCode, err, langFrom(ctx))
			if streamID != "" {
				if finishErr := sr.FinishStream(ctx, msg.ReplyCtx, streamID, errStr); finishErr != nil {
					slog.Warn("channel: finish stream after error failed, falling back to Reply", "err", finishErr)
					channelReplyError(p, msg, errStr)
				}
			} else {
				channelReplyError(p, msg, errStr)
			}
			finishTurn(ctx, chh.sto.Convo(), turnID, "", tracker.called.Load(), runErr)
			return
		}

		// 通知事件：降级或恢复。走独立消息通道提示，不新开流、不打断进行中的回复。
		if event.Notice != nil {
			if event.Notice.Kind == llm.NoticeKindFailed {
				failCode = event.Notice.Code
			}
			if text := channelNoticeText(event.Notice); text != "" {
				if sendErr := p.Send(ctx, msg.ReplyCtx, text); sendErr != nil {
					slog.Warn("channel: send notice failed", "err", sendErr)
				}
			}
			continue
		}

		// Skip tool result events — they are internal to the agent loop
		if event.ToolResult != nil {
			tracker.called.Store(true)
			// 工具轨迹落原始记录。
			if err := chh.rnr.Persist(ctx, cs.GetID(), event); err != nil {
				slog.Warn("channel: persist tool record failed", "err", err)
			}
			continue
		}

		// Start stream on first non-empty delta
		if streamID == "" {
			if event.Delta == "" {
				continue
			}
			var startErr error
			streamID, startErr = sr.StartStream(ctx, msg.ReplyCtx, event.Delta)
			if startErr != nil {
				slog.Error("channel: start stream failed", "err", startErr)
				channelReplyError(p, msg, "AI processing failed")
				return
			}
			contentBuilder.WriteString(event.Delta)
			slog.Info("channel: stream started", "streamID", streamID)
			continue
		}

		// Subsequent deltas: accumulate and send full content (WeCom overwrite semantics)
		if event.Delta != "" {
			contentBuilder.WriteString(event.Delta)
			content := contentBuilder.String()
			if err := sr.AppendStream(ctx, msg.ReplyCtx, streamID, content); err != nil {
				slog.Warn("channel: append stream failed", "err", err)
			}
		}
	}

	fullAnswer := contentBuilder.String()

	finishTurn(ctx, chh.sto.Convo(), turnID, fullAnswer, tracker.called.Load(), runErr)

	slog.Info("channel: streaming reply finishing",
		"streamID", streamID,
		"fullAnswer_len", len(fullAnswer))

	// Finish the stream
	if streamID != "" {
		if err := sr.FinishStream(ctx, msg.ReplyCtx, streamID, fullAnswer); err != nil {
			slog.Warn("channel: finish stream failed", "err", err)
		}
	}

	// Save to history
	if fullAnswer != "" {
		if err := chh.rnr.Persist(ctx, cs.GetID(), &llm.Event{
			Author:     "assistant",
			Delta:      fullAnswer,
			UserID:     msg.UserID,
			UserPrompt: msg.Content,
		}); err != nil {
			slog.Warn("channel: persist history failed", "err", err)
		}
	}
}

// handleRegularReply handles reply without streaming (non-WebSocket channels).
func (chh *channelHandler) handleRegularReply(ctx context.Context, p channel.Channel, msg *channel.Message, cs stores.Conversation, turnID string) {
	messages, tools := chh.buildChatMessagesAndTools(ctx, msg, cs)

	// Non-streaming: use AgentLoop.RunNonStreaming
	loop := agent.NewAgentLoop(agent.AgentLoopConfig{
		LLM:      chh.llm,
		ToolExec: chh.toolExec,
		MaxLoop:  settings.Current.MaxLoopIterations,
		Chain:    chh.chain,
		// 非流式没有事件流：工具调用轨迹靠回调送进持久化路径。
		OnToolResult: func(ctx context.Context, ev *llm.Event) {
			if err := chh.rnr.Persist(ctx, cs.GetID(), ev); err != nil {
				slog.Warn("channel: persist tool record failed", "err", err)
			}
		},
		// 非流式没有事件流：降级与恢复通知靠回调发出。
		OnNotice: func(ctx context.Context, notice *llm.ModelNotice) {
			text := channelNoticeText(notice)
			if text == "" {
				return
			}
			if err := p.Send(ctx, msg.ReplyCtx, text); err != nil {
				slog.Warn("channel: send notice failed", "err", err)
			}
		},
	})
	tracker := newTurnToolTracker()
	ctx = contextWithTurnTracker(ctx, tracker)
	answer, err := loop.RunNonStreaming(ctx, messages, tools)
	finishTurn(ctx, chh.sto.Convo(), turnID, answer, tracker.called.Load(), err)
	if err != nil {
		slog.Error("channel: chat execution failed",
			"channel", p.Name(), "error", err)
		channelReplyError(p, msg, translateLLMErrorToUser(err, langFrom(ctx)))
		return
	}

	// Save to history (only final answer, not tool call content)
	if len(answer) > 0 {
		if err := chh.rnr.Persist(ctx, cs.GetID(), &llm.Event{
			Author:     "assistant",
			Delta:      answer,
			UserID:     msg.UserID,
			UserPrompt: msg.Content,
		}); err != nil {
			slog.Warn("channel: persist history failed", "err", err)
		}
	}

	// Send reply to channel
	if err := p.Reply(ctx, msg.ReplyCtx, answer); err != nil {
		slog.Error("channel: reply failed",
			"channel", p.Name(), "error", err)
	}
}

// channelReplyError sends an error message back to the channel.
func channelReplyError(p channel.Channel, msg *channel.Message, errorText string) {
	ctx := context.Background()
	if err := p.Reply(ctx, msg.ReplyCtx, errorText); err != nil {
		slog.Error("channel: send error reply failed",
			"channel", p.Name(), "error", err)
	}
}

// translateLLMErrorToUser 把模型调用错误转成用户可读文案。
//
// 按归一化类别码查表，不做字符串匹配：上游错误文案随供应商与版本变化，
// 字符串匹配正是本特性要根除的判定方式。频道无浏览器语言上下文，
// lang 来自 langFrom(ctx)，无值时落服务端默认。
func translateLLMErrorToUser(err error, lang string) string {
	if err == nil {
		return ""
	}
	return llmErrorTextOf(err, lang)
}

// channelErrorText 取失败文案。终止通知带出的类别码优先：它区分了
// 「所有候选都没成」与「不知道哪错了」。
func channelErrorText(code string, err error, lang string) string {
	if code != "" {
		return llmErrorText(code, lang)
	}
	return translateLLMErrorToUser(err, lang)
}

// channelNoticeText 频道侧的通知文案：一句简短提示。
//
// 频道拿不到降级的完整事实，独立消息的位置也由平台决定，因此只提示事实，
// 不展开细节。
func channelNoticeText(notice *llm.ModelNotice) string {
	if notice == nil {
		return ""
	}
	switch notice.Kind {
	case llm.NoticeKindSwitched:
		return "主模型暂不可用，已切换至备用模型"
	case llm.NoticeKindServedByFallback:
		return "主模型暂不可用，正在由备用模型提供服务"
	case llm.NoticeKindRestored:
		return "已恢复到主模型"
	default:
		return ""
	}
}

// buildChatMessagesAndTools builds the message list and returns tools for the chat.
func (chh *channelHandler) buildChatMessagesAndTools(ctx context.Context, msg *channel.Message, cs stores.Conversation) ([]llm.Message, []llm.ToolDefinition) {
	// /skill <name> is an explicit activation: the skill's full text travels as
	// a user message for this turn only, never as standing context.
	activation := activatedSkill(ctx, chh.sto.Skill(), msg.SkillName)
	sysMsg, tools := prepareSystemMessage(ctx, storagePromptStore{chh.sto}, chh.toolreg, nil, cs)

	content := msg.Content
	if len(msg.Images) > 0 {
		content += "\n[User sent an image]"
	}
	if msg.Audio != nil {
		content += "\n[User sent a voice message]"
	}

	history, _ := cs.ListHistory(ctx)
	return chatMessages(sysMsg, activation, history, content, false), tools
}

// acquireChannelTurn 为频道消息申请轮次执行权。
// 返回轮次编号与是否应当继续执行：命中已完成轮次时直接回复既有答案；
// 命中执行中或已中断的轮次时不执行也不回复；轮次写入失败时不进入模型与副作用工具。
func (chh *channelHandler) acquireChannelTurn(ctx context.Context, p channel.Channel, msg *channel.Message, cs stores.Conversation) (string, bool) {
	if msg.MessageID == "" {
		// 平台没有给出消息编号，构造不出幂等键：不参与幂等判定。
		logger().Warn("channel: message without id, skip idempotency", "channel", p.Name())
		return "", true
	}

	owner := turnOwner(ctx)
	in := convo.ChatTurnBasic{
		SessionID:      cs.GetOID(),
		IdempotencyKey: turnKeyForChannel(p.Name(), msg.MessageID),
		Source:         "channel",
		Status:         convo.TurnStatusQueued,
		RequestDigest:  turnDigest(msg.Content),
		OwnerID:        owner,
	}
	gate, err := acquireTurn(ctx, chh.sto.Convo(), in, owner, false)
	if err != nil {
		logger().Warn("channel: acquire turn failed", "channel", p.Name(), "msg_id", msg.MessageID, "err", err)
		channelReplyError(p, msg, "服务暂时不可用，请稍后重试")
		return "", false
	}
	if gate.Replay {
		if err := p.Reply(ctx, msg.ReplyCtx, gate.Cached); err != nil {
			logger().Warn("channel: reply cached answer failed", "err", err)
		}
		return "", false
	}
	if !gate.Proceed {
		logger().Info("channel: turn already handled", "channel", p.Name(), "msg_id", msg.MessageID, "turn", gate.ID)
		return "", false
	}
	return gate.ID, true
}
