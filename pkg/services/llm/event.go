package llm

import (
	"time"

	oid "github.com/cupogo/andvari/models/oid"
)

// NewEventID 生成新的 Event ID (OID)。
func NewEventID() string {
	return oid.NewID(oid.OtEvent).String()
}

// Pusher 是流式事件推送函数类型，供 parseStreamResponse 等底层解析器使用。
type Pusher func(*Event, error) bool

// Event 是系统中 Agent、Tool、Runner、Handler 之间通信的唯一介质。
type Event struct {
	ID        string // OID
	Timestamp time.Time
	Author string // "user" | "assistant" | toolName | "notice"

	// 对话内容
	Delta      string
	Think      string
	ToolCalls  []ToolCall
	StopReason FinishReason
	UserID     string // 用户标识，用于持久化 HistoryItem 时设置 UID
	UserPrompt string // 用户提问，用于持久化 HistoryItem 时配对
	Done       bool // 流式结束标记，零值 false = 未结束

	// Notice 非 nil 表示这是降级/恢复/失败通知事件：不含增量内容，
	// 且不进持久化路径（持久化适配层在入口统一拦截）。
	Notice *ModelNotice

	// 遥测
	Usage    *Usage
	Model    string
	MsgCount int            // 当前消息数，用于 UsageRecord
	Meta     map[string]any // 透传给 UsageRecord 的元数据

	ResponseID string

	// 工具结果
	ToolResult *ToolResult

	// 副作用
	Actions EventActions
}

// ModelNotice 降级、恢复与失败的对外通知载荷。
// Kind 区分三类通知，其余字段按类取用。
type ModelNotice struct {
	// Kind 通知类别，见 NoticeKind* 常量。
	Kind string

	// FromModel/FromProvider 切换前的模型与供应商；ToModel/ToProvider 切换后的。
	FromModel    string
	FromProvider string
	ToModel      string
	ToProvider   string

	// Reason 触发本次切换的归一化类别码。
	Reason string
	// CooldownSeconds 主模型冷却窗口的剩余秒数。
	CooldownSeconds int

	// Code 失败通知的对外失败码：归一化类别码或链路级失败码。
	Code string

	// PartialDelta/PartialThink 本次失败尝试已产出的文本。
	// 消费方按其长度从自己缓冲的尾部截断，从而把半截文本与后续完整答案分开。
	PartialDelta string
	PartialThink string
}

// 通知类别。
const (
	// NoticeKindSwitched 本次请求发生了候选切换。
	NoticeKindSwitched = "switched"
	// NoticeKindServedByFallback 冷却窗口内由备用候选服务，本次未发生切换。
	NoticeKindServedByFallback = "served_by_fallback"
	// NoticeKindRestored 主模型恢复。
	NoticeKindRestored = "restored"
	// NoticeKindFailed 最终失败。
	NoticeKindFailed = "failed"
)

// AuthorNotice 通知事件的 Author。通知不进配对历史，用非 assistant 的固定值标识。
const AuthorNotice = "notice"

// ToolResult 携带单次工具调用的执行结果。
type ToolResult struct {
	CallID     string
	Name       string
	Content    string
	Terminate  bool   // 工具请求终止 agent 循环
	Status     string // ToolStatusOK / ToolStatusError / ToolStatusRejected
	ErrorCode  string // 仅 Status != ToolStatusOK 时有值，取值见 ToolError* 常量
	Arguments  string // 入参原文
	Seq        int    // 轮内序号，还原调用与结果的配对顺序
	DurationMS int    // 全流程耗时毫秒：自收到调用起算，含校验、钩子与执行
	RuneCount int    // 结果内容的原始字符数（rune，未截断）：与被截断的 Content 分开统计
}

// ToolStatus 表示工具调用的执行状态。
const (
	ToolStatusOK       = "ok"       // 工具正常返回
	ToolStatusError    = "error"    // 调用未能完成，或工具自报业务错误
	ToolStatusRejected = "rejected" // 被前置策略拒绝，未进入执行
)

// ToolErrorCode 表示工具调用失败的原因。
const (
	ToolErrorInvalidArguments = "invalid_arguments" // 参数 JSON 解析失败
	ToolErrorUnsupportedType   = "unsupported_type"  // tool call 类型非 function
	ToolErrorPanic             = "panic"             // 工具内部 panic
	ToolErrorExecutionFailed   = "execution_failed"  // Registry.Invoke 返回 error
	ToolErrorToolError         = "tool_error"        // 工具自身返回业务错误
	ToolErrorPermissionDenied  = "permission_denied" // 策略门控拒绝
	ToolErrorRejected          = "rejected"          // BeforeToolCall 拒绝
)

// EventActions 是 Event 携带的副作用指令。
type EventActions struct {
	StateDelta map[string]any // session 级状态增量
}
