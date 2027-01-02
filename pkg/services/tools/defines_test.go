package tools

import (
	"strings"
	"testing"
)

// MCP 结果的典型形状：bool 与带类型切片都曾被 formatValue 静默打空；
// []map[string]any 转 []any 后必须仍以 {键: 值} 形状打印，元素内层的键不能丢。
func TestResultLogsRendersNonContainerTypes(t *testing.T) {
	rl := ResultLogs{
		"isError": true,
		"content": []map[string]any{{"type": "text", "text": "owner_id and session_id are required"}},
		"n":       42,
	}
	s := rl.String()
	for _, want := range []string{
		"isError: true", "n: 42",
		"[{", "text: owner_id and session_id are required", "type: text",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("ResultLogs.String() = %q, missing %q", s, want)
		}
	}
}
