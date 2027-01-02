package api

import (
	"github.com/liut/morign/pkg/models/convo"
	"github.com/liut/morign/pkg/services/i18n"
	"github.com/liut/morign/pkg/services/llm"
)

const (
	historyLimitToken = 50 * 1024
	esDone            = "[DONE]"
	welcomeText  = "Hello, I am your virtual assistant. How can I help you?"
)

type ChatRequest struct {
	Prompt          string `json:"prompt"`
	ConversationID  string `json:"csid"`
	ParentMessageID string `json:"pmid"` // TODO: rename to PreviousMessageID
	Regenerate      bool   `json:"regen"`
	Stream          bool   `json:"stream"`

	MCPs []string `json:"mcps,omitempty"`
	// 技能清单范围：仅圈定注入 system prompt 的技能元数据
	Skills []string `json:"skills,omitempty"`

	// deprecated: for github.com/Chanzhaoyu/chatgpt-web only
	Options struct {
		ConversationId string `json:"conversationId,omitempty"`
	} `json:"options,omitempty"`
}

func (z *ChatRequest) GetConversionID() string {
	if z.ConversationID != "" {
		return z.ConversationID
	}
	if z.Options.ConversationId != "" {
		return z.Options.ConversationId
	}
	return ""
}

// for response to client
// 协议类型已下沉 models/convo（jsonb 直接映射，存储/回放/下发共用一份）；此处保留别名。
type (
	ChatMessage       = convo.ChatMessage
	ChatModelFallback = convo.ChatModelFallback
	ChatError         = convo.ChatError
	ChatToolResult    = convo.ChatToolResult
)

// toolResultForJSON 把内部工具结果映射成对外协议：只搬运元信息，不下发正文。
func toolResultForJSON(tr *llm.ToolResult) *ChatToolResult {
	if tr == nil {
		return nil
	}
	return &ChatToolResult{
		CallID: tr.CallID,
		Name:   tr.Name,
		Seq:    tr.Seq,
		Status: tr.Status,
		Err:    tr.ErrorCode,
		Dur:    tr.DurationMS,
		CLen:   tr.RuneCount,
	}
}

// modelFallbackForJSON 把降级通知映射成对外协议。
//
// reason 是类别码，message 是同一张文案表渲染出的可读说明：两者并存，
// 前端不必自己维护一份措辞映射。
func modelFallbackForJSON(n *llm.ModelNotice, lang string) *ChatModelFallback {
	if n == nil {
		return nil
	}
	mf := &ChatModelFallback{
		Kind:            n.Kind,
		FromModel:       n.FromModel,
		FromProvider:    n.FromProvider,
		ToModel:         n.ToModel,
		ToProvider:      n.ToProvider,
		Reason:          n.Reason,
		CooldownSeconds: n.CooldownSeconds,
	}
	switch {
	case n.Reason != "":
		mf.Message = llmErrorText(n.Reason, lang)
	case n.Kind == llm.NoticeKindRestored:
		mf.Message = i18n.TextWith(lang, noticeKeyRestored)
	case n.Kind == llm.NoticeKindServedByFallback:
		mf.Message = i18n.TextWith(lang, noticeKeyServedByFallback)
	default:
		mf.Message = llmErrorText(string(llm.CategoryUnknown), lang)
	}
	return mf
}

// chatErrorForJSON 把失败码映射成对外协议。
func chatErrorForJSON(code string, lang string) *ChatError {
	if code == "" {
		return nil
	}
	return &ChatError{Code: code, Message: llmErrorText(code, lang)}
}
