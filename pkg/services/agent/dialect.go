package agent

import (
	"github.com/liut/morign/pkg/services/llm"
)

// cleanThinkingForDialect 清洗历史里的 thinking 块。
//
// thinking 是模型自己的推理，跨方言重放时格式不兼容：Anthropic 方言需要
// signature（本仓的 anthropicContentPart 没有该字段，无签名的 thinking 块会被
// 以 400 拒绝），OpenAI 兼容端不识别 reasoning_content。
//
// 目标方言是 openai 时清空全部 assistant 消息的 thinking：备用模型会自行重新
// 推理，丢掉不影响对话连续性。工具调用与工具结果不受影响。
func cleanThinkingForDialect(messages []llm.Message, dialect string) []llm.Message {
	if dialect != "openai" {
		return messages
	}
	cleaned := make([]llm.Message, len(messages))
	copy(cleaned, messages)
	for i := range cleaned {
		if cleaned[i].Role == llm.RoleAssistant {
			cleaned[i].Thinking = ""
		}
	}
	return cleaned
}
