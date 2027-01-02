package api

import (
	"errors"

	"github.com/liut/morign/pkg/services/agent"
	"github.com/liut/morign/pkg/services/llm"
)

// llmErrorTexts 归一化类别码到用户可读文案的映射。
//
// Web 流式的失败反馈、Web 非流式的失败响应、频道的失败文案与降级通知的说明
// 都查这一张表：同一类失败对用户说同一句话。表以类别码为键，前端据此分流；
// 链路级失败码 chain_exhausted 也有一行——「所有候选都没成」与「不知道哪错了」
// 对用户是两回事。
var llmErrorTexts = map[string]string{
	string(llm.CategoryQuotaExhausted):        "AI 服务额度已用尽，请稍后重试",
	string(llm.CategoryRateLimited):           "请求过于频繁，请稍后重试",
	string(llm.CategoryAuthFailed):            "AI 服务配置异常，请稍后重试",
	string(llm.CategoryModelNotFound):         "AI 服务暂不可用，请稍后重试",
	string(llm.CategoryInvalidRequest):        "请求内容无法处理，请调整后重试",
	string(llm.CategoryContextLengthExceeded): "对话内容过长，请精简后重试",
	string(llm.CategoryServerError):           "AI 服务暂不可用，请稍后重试",
	string(llm.CategoryOverloaded):            "当前负载较高，请稍后重试",
	string(llm.CategoryNetworkError):          "网络连接异常或请求超时，请稍后重试",
	string(llm.CategoryCanceled):              "请求已取消",
	string(llm.CategoryUnknown):               "抱歉，发生了错误，请稍后重试",
	llm.ChainExhaustedCode:                    "AI 服务暂不可用，请稍后重试",
	agent.MaxIterationsCode:                   "任务过于复杂，来回多轮仍未完成，已停止；请简化问题或拆成小步重试",
}

// llmErrorCode 取错误的归一化类别码。链路级失败单列，不混进类别码。
func llmErrorCode(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, llm.ErrChainExhausted) {
		return llm.ChainExhaustedCode
	}
	if errors.Is(err, agent.ErrMaxIterations) {
		return agent.MaxIterationsCode
	}
	category, _ := llm.Classify(err)
	return string(category)
}

// llmErrorText 按类别码取文案。未登记的码回落到兜底文案，不把机器串透给用户。
func llmErrorText(code string) string {
	if text, ok := llmErrorTexts[code]; ok {
		return text
	}
	return llmErrorTexts[string(llm.CategoryUnknown)]
}

// llmErrorTextOf 取错误对应的用户可读文案。
func llmErrorTextOf(err error) string {
	return llmErrorText(llmErrorCode(err))
}
