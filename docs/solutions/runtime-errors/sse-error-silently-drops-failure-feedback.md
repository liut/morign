---
title: "SSE 出错只 break 不下发，前端无法区分失败与正常结束"
category: runtime-errors
date: 2026-12-13
tags: [sse, streaming, error, frontend, observability]
status: open
related:
  - docs/plans/2026-12-06-002-feat-model-fallback-plan.md
issues:
  - "模型调用失败时，前端收到的是一条正常结束的报文，看不出这次请求其实没成"
  - "非流式接口把上游错误串原样回给用户，界面上出现 `http 402: {...}` 这样的机器串"
  - "失败与成功在报文层面完全同形，无法据此统计失败率"
---

# SSE 出错只 break 不下发，前端无法区分失败与正常结束

## Problem

一次模型调用失败时，SSE 流里没有任何失败信息：前端收到的是一段正常结束的报文，
与模型成功回答时的报文形态完全一致。界面停在半句话上，用户不知道发生了什么。

## Root Cause

`pkg/web/api/handle_convo.go` 的事件循环里，错误分支只做了两件事：

```go
for event, err := range loop.Run(cctx, ccr.messages, ccr.tools) {
	if err != nil {
		logger().Info("agent loop error", "err", err)
		runErr = err
		break          // ← 直接跳出循环
	}
	...
}
```

`break` 之后，代码照常写结束消息与 `[DONE]`：

```go
_ = writeEvent(w, strconv.Itoa(chunkIdx), &doneCm)
_ = writeEvent(w, strconv.Itoa(chunkIdx), esDone)
```

结束消息与 `[DONE]` 的形态与成功时一模一样。失败信息只进了服务端日志，
没有进入报文。

非流式路径是另一个出口，也有同样的问题：`apiFail` 把 `err.Error()` 原样放进响应体的
`message` 字段，用户看到的是 `http 402: {...}` 这样的机器串。

## Solution

### 1. 失败反馈是一条独立报文

失败时在结束消息之前先写一条带失败字段的报文，结束消息与 `[DONE]` 保持既有形态不变：

```go
// ChatMessage
Error *ChatError `json:"error,omitempty"`

type ChatError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
```

前端按字段存在性分流：有 `error` 字段的报文意味着这次请求没拿到可用回答，
其后的结束消息不再被当作成功。

### 2. 失败码是归一化类别码

`code` 取上游失败的归一化类别码（`quota_exhausted` / `rate_limited` / …），
链路级失败另取 `chain_exhausted`——「所有候选都没成」与「不知道哪错了」对用户是两回事。

### 3. 文案查表

`message` 由后端按类别码查表渲染（`pkg/web/api/llm_error_text.go`），
不把上游错误串透给用户，也不让前端自己维护一份措辞映射。
Web 流式、Web 非流式与频道三条出口查同一张表。

### 4. 非流式路径同构

非流式失败改用 `apiFailLLM`：响应体带 `code` 与查表得到的 `message`，
不再是 `err.Error()` 的原样转发。

## Effect

- 前端能区分失败与正常结束：报文里有 `error` 字段即失败。
- 失败可统计：`code` 是机器可读的类别码，可直接聚合。
- 用户看到的是可读文案，不是上游机器串。

## Prevention

- 任何对外出口（流式、非流式、频道）都要有失败反馈通道，不能只记日志。
- 对外文案查表，不透传 `err.Error()`。
- 出错分支要显式写失败报文，不能靠 `break` 后复用成功路径的收尾逻辑。
