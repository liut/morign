package convo

// 事件与快照的协议类型：既是轮次事件的持久化形态（jsonb），也是对客户端的下发报文。
// 单一词汇表：存储、回放、SSE 三处共用，不存在镜像类型漂移。

// ChatMessage 是聊天事件的对外报文（各字段按事件类型选择性出现）。
type ChatMessage struct {
	ID    string `json:"id,omitempty"`
	Delta string `json:"delta,omitempty"`
	Text  string `json:"text,omitempty"`
	Think string `json:"think,omitempty"`
	Role  string `json:"role,omitempty"`
	Name  string `json:"name,omitempty"`

	// 写入一律走 SetToolCalls：直接赋值会漏掉过渡期的下划线别名，旧客户端将静默失去工具调用。
	ToolCalls []map[string]any `json:"toolCalls,omitempty"`

	// Deprecated: 过渡期兼容旧客户端，与 ToolCalls 内容相同。
	// 待所有客户端切换到 toolCalls 后移除，见 docs/plans/2026-11-12-001-fix-tool-call-json-naming-plan.md
	ToolCallsLegacy []map[string]any `json:"tool_calls,omitempty"`

	ToolCallID string `json:"toolCallID,omitempty"`

	// ToolResult 是工具执行结果的元信息：前端按 callID 与 ToolCalls 配对，
	// 把工具卡片从「已发起」更新到终态。结果正文不在报文里，需要时走 tool_result_read 回读。
	ToolResult *ChatToolResult `json:"toolResult,omitempty"`

	// ModelFallback 是模型降级或恢复的通知：前端按 kind 分流，展示当前这次回答
	// 是由哪个模型给出的。通知消息不含增量内容。
	ModelFallback *ChatModelFallback `json:"modelFallback,omitempty"`

	// Error 是失败反馈：本次请求没有拿到可用回答。带该字段的报文之后才是结束消息，
	// 前端据此区分失败与正常结束。
	Error *ChatError `json:"error,omitempty"`

	FinishReason   string `json:"finishReason,omitempty"`
	ConversationID string `json:"csid,omitempty"`
	Title          string `json:"title,omitempty"`
}

// SetToolCalls 写入工具调用，并同时填充过渡期的下划线别名。
// 别名字段由结构体承担，写入方不必关心协议兼容细节。
func (cm *ChatMessage) SetToolCalls(calls []map[string]any) {
	cm.ToolCalls = calls
	cm.ToolCallsLegacy = calls
}

// IsDone 报告报文是否是收口帧。
func (cm *ChatMessage) IsDone() bool {
	return cm.FinishReason != "" || cm.Title != ""
}

// ChatModelFallback 是降级/恢复通知的对外协议。
type ChatModelFallback struct {
	// Kind 通知类型：switched（本次发生切换）/ served_by_fallback（冷却窗口内由备用候选服务）/ restored（已回到主模型）。
	Kind string `json:"kind"`
	// FromModel 切换前的模型名。
	FromModel string `json:"fromModel,omitempty"`
	// FromProvider 切换前的供应商。
	FromProvider string `json:"fromProvider,omitempty"`
	// ToModel 切换后的模型名。
	ToModel string `json:"toModel,omitempty"`
	// ToProvider 切换后的供应商。
	ToProvider string `json:"toProvider,omitempty"`
	// Reason 失败性质码，取值见 llm.ErrorCategory；机器可读，供前端分流。
	Reason string `json:"reason,omitempty"`
	// Message 同一张文案表渲染出的可读说明。
	Message string `json:"message,omitempty"`
	// CooldownSeconds 主模型剩余冷却秒数，0 表示不在冷却中。
	CooldownSeconds int `json:"cooldownSeconds,omitempty"`
}

// ChatError 是失败反馈的对外协议：只含归一化类别码与可读文案，不含上游原始错误串。
type ChatError struct {
	// Code 归一化类别码，或链路级失败码 chain_exhausted。
	Code string `json:"code"`
	// Message 可读文案。
	Message string `json:"message"`
}

// ChatToolResult 是工具执行结果对外协议：只含元信息，不含结果正文。
type ChatToolResult struct {
	// CallID 是模型给出的工具调用编号，与 ToolCalls[].id 对应，是配对主键。
	CallID string `json:"callID"`
	// Name 是工具名。
	Name string `json:"name"`
	// Seq 是本次请求内的工具序号，从 0 起，跨轮递增；同一轮内的多个工具按调用顺序编号。
	Seq int `json:"seq"`
	// Status 是执行状态：ok / error / rejected。
	Status string `json:"status"`
	// Err 是错误码，仅失败时出现，取值见 llm.ToolError* 常量。
	Err string `json:"err,omitempty"`
	// Dur 是全流程耗时毫秒。
	Dur int `json:"dur"`
	// CLen 是结果内容的原始字符数（rune，未截断）。
	CLen int `json:"clen"`
}

// TurnRequest 是提交时落进轮次记录的执行快照（jsonb）：
// worker 领取时据此重跑 prepareChatRequest，排队轮次执行时才能看到前一轮的终答。
type TurnRequest struct {
	Prompt   string   `json:"prompt,omitempty"`
	Skills   []string `json:"skills,omitempty"`
	MCPs     []string `json:"mcps,omitempty"`
	Regen    bool     `json:"regen,omitempty"`
	RemoteIP string   `json:"remoteIP,omitempty"` // 提交来源 IP，问答日志元数据用
}
