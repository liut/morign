package llm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// ErrorCategory 归一化失败类别，与失败性质决策表的类别码一一对应。
type ErrorCategory string

const (
	CategoryQuotaExhausted        ErrorCategory = "quota_exhausted"
	CategoryRateLimited           ErrorCategory = "rate_limited"
	CategoryAuthFailed            ErrorCategory = "auth_failed"
	CategoryModelNotFound         ErrorCategory = "model_not_found"
	CategoryInvalidRequest        ErrorCategory = "invalid_request"
	CategoryContextLengthExceeded ErrorCategory = "context_length_exceeded"
	CategoryServerError           ErrorCategory = "server_error"
	CategoryOverloaded            ErrorCategory = "overloaded"
	CategoryNetworkError          ErrorCategory = "network_error"
	CategoryCanceled              ErrorCategory = "canceled"
	CategoryUnknown               ErrorCategory = "unknown"
)

// errBodyLimit 错误响应体的读取上限。错误码字段必须落在该窗口内，
// 否则分类只能退到状态码兜底。
const errBodyLimit = 64 << 10

// UpstreamError 上游失败的结构化错误。不携带响应体原文，避免账号与密钥片段
// 经错误文本外泄到 HTTP 响应体与轮次记录。
type UpstreamError struct {
	Provider   string        // 供应商名，取配置里的 Type（用户视角）
	StatusCode int           // HTTP 错误状态码；传输层失败与「上游以 2xx 返回错误载荷」时为 0
	Code       string        // provider 原始错误码 error.code
	Type       string        // provider 原始错误类型 error.type
	Category   ErrorCategory // 归一化失败类别
	RetryAfter time.Duration // 上游建议的重试间隔，0 表示未给出
	Err        error         // 底层错误，供 Unwrap
}

// Error 只输出结构化字段，不含响应体原文与端点地址。
func (e *UpstreamError) Error() string {
	var sb strings.Builder
	sb.WriteString("upstream error: provider=")
	sb.WriteString(e.Provider)
	fmt.Fprintf(&sb, " status=%d code=%q type=%q category=%s", e.StatusCode, e.Code, e.Type, e.Category)
	if e.RetryAfter > 0 {
		fmt.Fprintf(&sb, " retry_after=%s", e.RetryAfter)
	}
	return sb.String()
}

// Unwrap 暴露底层错误，调用方可用 errors.Is / errors.As 判定取消等语义。
func (e *UpstreamError) Unwrap() error { return e.Err }

// errorCodeTables provider 方言的错误码表。各 provider 各自填表，判定顺序
// 为额度 → 限流 → 上下文超限 → 过载。
type errorCodeTables struct {
	quota    map[string]bool
	rate     map[string]bool
	context  map[string]bool
	overload map[string]bool
}

// match 按表优先级匹配候选错误码，额度类优先于限流类。
func (t errorCodeTables) match(candidates []string) (ErrorCategory, bool) {
	if t.matchQuota(candidates) {
		return CategoryQuotaExhausted, true
	}
	tables := []struct {
		set map[string]bool
		cat ErrorCategory
	}{
		{t.rate, CategoryRateLimited},
		{t.context, CategoryContextLengthExceeded},
		{t.overload, CategoryOverloaded},
	}
	for _, tb := range tables {
		for _, c := range candidates {
			if tb.set[c] {
				return tb.cat, true
			}
		}
	}
	return "", false
}

// matchQuota 判断候选错误码是否命中额度类码表。
func (t errorCodeTables) matchQuota(candidates []string) bool {
	for _, c := range candidates {
		if t.quota[c] {
			return true
		}
	}
	return false
}

// categoryFromStatus 通用状态码兜底。裸 429 与裸 402 也在此归位。
func categoryFromStatus(status int) ErrorCategory {
	switch status {
	case http.StatusPaymentRequired:
		return CategoryQuotaExhausted
	case http.StatusTooManyRequests:
		return CategoryRateLimited
	case http.StatusUnauthorized, http.StatusForbidden:
		return CategoryAuthFailed
	case http.StatusNotFound:
		return CategoryModelNotFound
	case http.StatusBadRequest:
		return CategoryInvalidRequest
	case http.StatusServiceUnavailable, 529: // 529 是上游过载的约定状态码
		return CategoryOverloaded
	}
	if status >= 500 {
		return CategoryServerError
	}
	return CategoryUnknown
}

// parseRetryAfter 解析 Retry-After 头，支持秒数与 HTTP-date 两种形态，解析不出留空。
func parseRetryAfter(header http.Header, now time.Time) time.Duration {
	if header == nil {
		return 0
	}
	v := strings.TrimSpace(header.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return 0
		}
		return d
	}
	return 0
}

// newTransportError 构造传输层错误：客户端取消单独归类，其余归连接错误。
// 底层错误只保留原因，不保留端点地址。
func newTransportError(provider string, err error) *UpstreamError {
	if errors.Is(err, context.Canceled) {
		return &UpstreamError{
			Provider: provider,
			Category: CategoryCanceled,
			Err:      context.Canceled,
		}
	}
	return &UpstreamError{
		Provider: provider,
		Category: CategoryNetworkError,
		Err:      transportCause(err),
	}
}

// transportCause 剥掉传输层错误里的端点地址，只保留错误原因。
// http.Client.Do 返回的 *url.Error 含完整 URL，其内的 *net.OpError 含目标地址，
// *net.DNSError 含主机名——三者都可能把内网拓扑带进对外报文。
func transportCause(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.Err != "" {
			return errors.New(dnsErr.Err)
		}
		return errors.New("dns lookup failed")
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return opErr.Err
	}
	var sysErr *os.SyscallError
	if errors.As(err, &sysErr) && sysErr.Err != nil {
		return sysErr.Err
	}
	return err
}

// providerName 用户视角的供应商名，取配置里的 Type。
func providerName(cfg *config, fallback string) string {
	if cfg != nil {
		if p := strings.TrimSpace(cfg.provider); p != "" {
			return p
		}
	}
	return fallback
}

// Classify 判定错误的失败性质与上游建议的重试间隔。
//
// 优先取结构化上游错误携带的类别；客户端取消单独归类（取消是用户主动行为，
// 不是模型故障）；传输层超时归连接错误；其余归未识别。
func Classify(err error) (ErrorCategory, time.Duration) {
	var ue *UpstreamError
	if errors.As(err, &ue) {
		return ue.Category, ue.RetryAfter
	}
	if errors.Is(err, context.Canceled) {
		return CategoryCanceled, 0
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return CategoryNetworkError, 0
	}
	return CategoryUnknown, 0
}

// ErrChainExhausted 候选链耗尽。它不是上游错误的性质，因此不进归一化类别枚举。
var ErrChainExhausted = errors.New("model candidate chain exhausted")

// ChainExhaustedCode 链路级失败码，区别于上游错误的类别码：
// 「所有候选都没成」与「不知道哪错了」对用户是两回事。
const ChainExhaustedCode = "chain_exhausted"

// DialectOf 返回供应商对应的协议方言。
//
// 方言是内部概念：openai / openrouter / ollama 共用 openai 方言，
// anthropic 自成一派。跨方言重放历史时 thinking 块的形态不兼容。
func DialectOf(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "openai", "openrouter", "ollama":
		return "openai"
	case "anthropic":
		return "anthropic"
	}
	return strings.ToLower(strings.TrimSpace(provider))
}
