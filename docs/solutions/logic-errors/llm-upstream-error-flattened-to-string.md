---
title: "上游错误被拍平成字符串，失败性质不可判定"
category: logic-errors
date: 2026-12-13
tags: [llm, error, upstream, fallback, observability]
status: open
related:
  - docs/plans/2026-12-06-002-feat-model-fallback-plan.md
issues:
  - "额度耗尽（402）与限流（429）在系统里长得一样，无法区分该重试还是该换模型"
  - "错误文本里带着上游端点地址与凭据片段，随响应体与数据库行一起流出去"
  - "上游错误文案随供应商与版本变化，按字符串匹配的翻译逻辑随时失效"
---

# 上游错误被拍平成字符串，失败性质不可判定

## Problem

主模型不可用时需要降级到备用模型，但系统无法判断一次失败到底是哪一种：

- 额度耗尽（402）：重试不会让额度回来，应当立刻换候选。
- 限流（429）：同上，且换候选比退避更有效。
- 服务端错误（500/503）：退避重试多半能成，不该急着换。
- 凭据无效（401）：换候选之前先重试无意义，但该候选也不该被永久拉黑。

而上游错误到达调用方时已经被拍平成了一个字符串：`fmt.Errorf("http %d: %s", code, body)`。
判定失败性质只能靠 `strings.Contains(err.Error(), "rate limit")` 这类字符串匹配。

## Root Cause

错误处理链路把「发生了什么」和「怎么告诉用户」混成了一件事：

```go
// pkg/services/llm/openai.go（改造前）
if resp.StatusCode != http.StatusOK {
    body, _ := io.ReadAll(resp.Body)
    return nil, fmt.Errorf("http %d: %s", resp.StatusCode, string(body))
}
```

三个后果：

1. **性质丢失**。402 与 429 都是 `http 4xx: {body}`，机器读不出差别，只能读文本。
2. **端点与凭据外泄**。`body` 是上游原文，`err.Error()` 会经 `apiFail` 进入 HTTP 响应体、
   经持久化进入数据库行。请求体在出错路径上也被整段打印到标准输出。
3. **判定方式脆弱**。上游改一次文案，`strings.Contains` 的判定就失效，而且是静默失效。

## Solution

把「失败性质」从错误文本里拿出来，变成错误类型上的一个字段。

### 1. 结构化错误

`pkg/services/llm/errors.go` 新增 `UpstreamError`：

```go
type UpstreamError struct {
	Provider   string
	StatusCode int
	Code       string
	Type       string
	Category   ErrorCategory
	RetryAfter time.Duration
	Err        error
}
```

`Category` 是归一化后的失败性质（`quota_exhausted` / `rate_limited` / `auth_failed` /
`model_not_found` / `invalid_request` / `context_length_exceeded` / `server_error` /
`overloaded` / `network_error` / `canceled` / `unknown`），由供应商自己的错误码表
（`insufficient_quota`、`rate_limit_error`、`overloaded_error`…）与 HTTP 状态码共同判定。

`Error()` 只输出结构化字段，**不含响应正文，也不含端点地址**：传输层错误要剥掉
`url.Error` / `net.DNSError` / `net.OpError` 才留下错误文本，否则端点会随错误一起外泄。

### 2. 分类入口

```go
category, retryAfter := llm.Classify(err)
```

分类结果直接驱动降级编排：额度与限流不重试、立即换候选；服务端错误退避重试；
400 类是请求自身的问题，不动主模型的冷却窗口。

### 3. 文案按类别码查表

用户可见文案不再由错误串推导，而是查一张「类别码 → 文案」表
（`pkg/web/api/llm_error_text.go`）。Web 流式、Web 非流式、频道三条出口查同一张表，
同一类失败对用户说同一句话。上游换文案不影响用户看到的文案。

## Effect

- 失败性质成为可判定的数据，判定不再依赖字符串匹配。
- 错误文本不再携带上游正文与端点地址，响应体与数据库行里不再出现凭据片段。
- 出错路径不再打印整段请求体。
- 降级决策、用户文案与日志三处各取所需：决策看 `Category`，文案查表，日志记结构化字段。

## Prevention

- 上游错误一律构造为 `*UpstreamError`，不允许在 provider 层 `fmt.Errorf` 成字符串。
- 判断失败性质用 `llm.Classify`，不用 `strings.Contains`。
- 对外文案查表，不透传 `err.Error()`。
