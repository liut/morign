package api

import (
	"fmt"
	"testing"

	"github.com/liut/morign/pkg/services/agent"
	"github.com/liut/morign/pkg/services/llm"
)

// 循环耗尽必须归到专属码并拿到专属文案，不落 unknown 兜底句。
func TestMaxIterationsErrorMapping(t *testing.T) {
	wrapped := fmt.Errorf("agent wrapper: %w", agent.ErrMaxIterations)

	if code := llmErrorCode(wrapped); code != agent.MaxIterationsCode {
		t.Errorf("llmErrorCode = %q, want %q", code, agent.MaxIterationsCode)
	}
	text := llmErrorText(agent.MaxIterationsCode)
	if text == "" || text == llmErrorText(string(llm.CategoryUnknown)) {
		t.Errorf("llmErrorText = %q, want dedicated text", text)
	}
}
