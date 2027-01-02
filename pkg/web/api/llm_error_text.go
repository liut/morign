package api

import (
	"context"
	"errors"

	"github.com/liut/morign/pkg/services/agent"
	"github.com/liut/morign/pkg/services/i18n"
	"github.com/liut/morign/pkg/services/llm"
)

// llmErrorTexts 归一化类别码到用户可读文案的映射。
//
// Web 流式的失败反馈、Web 非流式的失败响应、频道的失败文案与降级通知的说明
// 都查这一张表：同一类失败对用户说同一句话。表以类别码为键，前端据此分流；
// 链路级失败码 chain_exhausted 也有一行——「所有候选都没成」与「不知道哪错了」
// 对用户是两回事。
//
// 值是三语列（en/chs/cht，列序与 i18n 的 supported 对齐）。init 把整表登记进
// i18n 字典，类别码即字典 key；取串一律 i18n.TextWith(lang, code)。
var llmErrorTexts = map[string][3]string{
	string(llm.CategoryQuotaExhausted):        {"AI service quota exhausted, please retry later", "AI 服务额度已用尽，请稍后重试", "AI 服務額度已用盡，請稍後重試"},
	string(llm.CategoryRateLimited):           {"Too many requests, please retry later", "请求过于频繁，请稍后重试", "請求過於頻繁，請稍後重試"},
	string(llm.CategoryAuthFailed):            {"AI service is misconfigured, please retry later", "AI 服务配置异常，请稍后重试", "AI 服務配置異常，請稍後重試"},
	string(llm.CategoryModelNotFound):         {"AI service is temporarily unavailable, please retry later", "AI 服务暂不可用，请稍后重试", "AI 服務暫不可用，請稍後重試"},
	string(llm.CategoryInvalidRequest):        {"The request content could not be processed, please adjust and retry", "请求内容无法处理，请调整后重试", "請求內容無法處理，請調整後重試"},
	string(llm.CategoryContextLengthExceeded): {"The conversation is too long, please shorten and retry", "对话内容过长，请精简后重试", "對話內容過長，請精簡後重試"},
	string(llm.CategoryServerError):           {"AI service is temporarily unavailable, please retry later", "AI 服务暂不可用，请稍后重试", "AI 服務暫不可用，請稍後重試"},
	string(llm.CategoryOverloaded):            {"Service is under heavy load, please retry later", "当前负载较高，请稍后重试", "目前負載較高，請稍後重試"},
	string(llm.CategoryNetworkError):          {"Network connection error or timeout, please retry", "网络连接异常或请求超时，请稍后重试", "網路連線異常或請求逾時，請稍後重試"},
	string(llm.CategoryCanceled):              {"Request canceled", "请求已取消", "請求已取消"},
	string(llm.CategoryUnknown):               {"Sorry, something went wrong. Please retry later", "抱歉，发生了错误，请稍后重试", "抱歉，發生了錯誤，請稍後重試"},
	llm.ChainExhaustedCode:                    {"AI service is temporarily unavailable, please retry later", "AI 服务暂不可用，请稍后重试", "AI 服務暫不可用，請稍後重試"},
	agent.MaxIterationsCode:                   {"The task was too complex and did not complete after many iterations and was stopped; please simplify the question or split it into smaller steps", "任务过于复杂，来回多轮仍未完成，已停止；请简化问题或拆成小步重试", "任務過於複雜，來回多輪仍未完成，已停止；請簡化問題或拆成小步重試"},
}

// 降级/恢复通知文案。不是失败码，与失败文案共用一张字典与同一套登记，
// 保证「Web 说同一句话」的范围覆盖通知行。
const (
	noticeKeyRestored         = "notice.restored"
	noticeKeyServedByFallback = "notice.served_by_fallback"
)

var noticeTexts = map[string][3]string{
	noticeKeyRestored: {
		"Recovered to the primary model",
		"已恢复到主模型",
		"已恢復到主模型",
	},
	noticeKeyServedByFallback: {
		"AI service is unavailable; a backup model is serving this request",
		"AI 服务暂不可用，正在由备用模型提供服务",
		"AI 服務暫不可用，正在由備用模型提供服務",
	},
}

func init() {
	for key, texts := range llmErrorTexts {
		i18n.Register(key, texts)
	}
	for key, texts := range noticeTexts {
		i18n.Register(key, texts)
	}
}

// langFrom 取 ctx 中归一语言码；无值（worker、频道、后台路径）返回空串，
// TextWith 落到服务端默认语言。
func langFrom(ctx context.Context) string {
	if code, ok := i18n.CodeFromContext(ctx); ok {
		return code
	}
	return ""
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

// llmErrorText 按类别码取文案。未登记的码回落到兜底文案，不把机器串透给用户
// ——catalog 对未登记 key 的原生行为是回显 key 本身，这一层拦截不可省。
func llmErrorText(code, lang string) string {
	if _, ok := llmErrorTexts[code]; !ok {
		code = string(llm.CategoryUnknown)
	}
	return i18n.TextWith(lang, code)
}

// llmErrorTextOf 取错误对应的用户可读文案。
func llmErrorTextOf(err error, lang string) string {
	return llmErrorText(llmErrorCode(err), lang)
}
