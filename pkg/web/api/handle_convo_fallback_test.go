package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"testing"

	"github.com/liut/morign/pkg/services/llm"
	"github.com/liut/morign/pkg/settings"
)

// 降级通知的报文：带通知字段，不含增量内容。
func TestWriteModelFallbackPayload(t *testing.T) {
	notice := &llm.ModelNotice{
		Kind:            llm.NoticeKindSwitched,
		FromModel:       "gpt-4o",
		FromProvider:    "openai",
		ToModel:         "claude-opus-5",
		ToProvider:      "anthropic",
		Reason:          string(llm.CategoryQuotaExhausted),
		CooldownSeconds: 600,
	}

	var buf bytes.Buffer
	if !writeModelFallback(&buf, "1", notice, "") {
		t.Fatal("writeModelFallback failed")
	}

	payloads := ssePayloads(t, buf.String())
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d: %q", len(payloads), buf.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(payloads[0]), &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}

	if _, ok := decoded["delta"]; ok {
		t.Errorf("notice payload must not carry delta: %s", payloads[0])
	}
	mf, ok := decoded["modelFallback"].(map[string]any)
	if !ok {
		t.Fatalf("payload has no modelFallback: %s", payloads[0])
	}
	want := map[string]any{
		"kind":            llm.NoticeKindSwitched,
		"fromModel":       "gpt-4o",
		"fromProvider":    "openai",
		"toModel":         "claude-opus-5",
		"toProvider":      "anthropic",
		"reason":          string(llm.CategoryQuotaExhausted),
		"cooldownSeconds": float64(600),
	}
	for key, value := range want {
		if mf[key] != value {
			t.Errorf("modelFallback[%s] = %v, want %v", key, mf[key], value)
		}
	}
	if mf["message"] != llmErrorText(string(llm.CategoryQuotaExhausted), "") {
		t.Errorf("modelFallback.message = %v, want table text", mf["message"])
	}
}

// 通知里的 reason 是类别码而非散文：额度与限流必须能区分开。
func TestModelFallbackReasonIsCategoryCode(t *testing.T) {
	quota := modelFallbackForJSON(&llm.ModelNotice{
		Kind:   llm.NoticeKindSwitched,
		Reason: string(llm.CategoryQuotaExhausted),
	}, "")
	rate := modelFallbackForJSON(&llm.ModelNotice{
		Kind:   llm.NoticeKindSwitched,
		Reason: string(llm.CategoryRateLimited),
	}, "")

	if quota.Reason == rate.Reason {
		t.Errorf("quota and rate must have different reason codes, both %q", quota.Reason)
	}
	if quota.Reason != string(llm.CategoryQuotaExhausted) {
		t.Errorf("reason = %q, want %q", quota.Reason, llm.CategoryQuotaExhausted)
	}
}

// 恢复通知与冷却期内的备用服务各有自己的 kind。
func TestModelFallbackKinds(t *testing.T) {
	restored := modelFallbackForJSON(&llm.ModelNotice{Kind: llm.NoticeKindRestored}, "")
	if restored.Kind != llm.NoticeKindRestored {
		t.Errorf("kind = %q, want %q", restored.Kind, llm.NoticeKindRestored)
	}
	if restored.Message == "" {
		t.Error("restored notice must carry a readable message")
	}

	served := modelFallbackForJSON(&llm.ModelNotice{Kind: llm.NoticeKindServedByFallback}, "")
	if served.Kind != llm.NoticeKindServedByFallback {
		t.Errorf("kind = %q, want %q", served.Kind, llm.NoticeKindServedByFallback)
	}
}

// 失败反馈：带 code 与 message，且链耗尽单列一个码。
func TestWriteChatErrorPayload(t *testing.T) {
	var buf bytes.Buffer
	if !writeChatError(&buf, "1", llm.ChainExhaustedCode, "") {
		t.Fatal("writeChatError failed")
	}

	payloads := ssePayloads(t, buf.String())
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(payloads[0]), &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	e, ok := decoded["error"].(map[string]any)
	if !ok {
		t.Fatalf("payload has no error: %s", payloads[0])
	}
	if e["code"] != llm.ChainExhaustedCode {
		t.Errorf("error.code = %v, want %q", e["code"], llm.ChainExhaustedCode)
	}
	if e["message"] != llmErrorText(llm.ChainExhaustedCode, "") {
		t.Errorf("error.message = %v, want table text", e["message"])
	}
}

// 链耗尽与「未识别」对用户是两回事：码不能混。
func TestChainExhaustedIsNotUnknown(t *testing.T) {
	if llmErrorCode(fmt.Errorf("agent loop: %w", llm.ErrChainExhausted)) == string(llm.CategoryUnknown) {
		t.Error("chain exhaustion must not be reported as unknown")
	}
	if llmErrorCode(fmt.Errorf("agent loop: %w", llm.ErrChainExhausted)) != llm.ChainExhaustedCode {
		t.Error("chain exhaustion must carry its own code")
	}
}

// 半截文本从缓冲尾部切掉，切分后 answer 只剩真正产出的内容。
func TestApplyNoticeTruncatesPartial(t *testing.T) {
	notice := &llm.ModelNotice{
		Kind:         llm.NoticeKindSwitched,
		PartialDelta: "半截",
		PartialThink: "半截推理",
	}

	answer, think, partial := applyNotice("前半截", "思考半截推理", notice)
	if answer != "前" {
		t.Errorf("answer = %q, want 前", answer)
	}
	if think != "思考" {
		t.Errorf("think = %q, want 思考", think)
	}
	if partial != "半截" {
		t.Errorf("partial = %q, want 半截", partial)
	}
}

// 没有半截产出时不做切分，也不产出半截文本。
func TestApplyNoticeWithoutPartial(t *testing.T) {
	answer, think, partial := applyNotice("完整答案", "完整推理", &llm.ModelNotice{Kind: llm.NoticeKindSwitched})
	if answer != "完整答案" || think != "完整推理" || partial != "" {
		t.Errorf("answer=%q think=%q partial=%q, want unchanged", answer, think, partial)
	}
}

// 半截文本不进对外报文：通知消息里不能出现它。
func TestModelFallbackOmitsPartialText(t *testing.T) {
	notice := &llm.ModelNotice{
		Kind:         llm.NoticeKindSwitched,
		PartialDelta: "半截内容",
	}
	var buf bytes.Buffer
	if !writeModelFallback(&buf, "1", notice, "") {
		t.Fatal("writeModelFallback failed")
	}
	if strings.Contains(buf.String(), "半截内容") {
		t.Errorf("partial text must not reach the client: %q", buf.String())
	}
}

// 文案按类别码查表：换一个上游错误文本不影响文案。
func TestLLMErrorTextByCategory(t *testing.T) {
	quota := &llm.UpstreamError{
		Provider:   "openai",
		StatusCode: 402,
		Category:   llm.CategoryQuotaExhausted,
	}
	quota2 := &llm.UpstreamError{
		Provider:   "openai",
		StatusCode: 402,
		Category:   llm.CategoryQuotaExhausted,
		Err:        errors.New("insufficient_quota: 上游换了说法"),
	}

	text := translateLLMErrorToUser(quota, "")
	if text != translateLLMErrorToUser(quota2, "") {
		t.Errorf("text must not depend on upstream wording: %q vs %q", text, translateLLMErrorToUser(quota2, ""))
	}
	if !strings.Contains(text, "额度") {
		t.Errorf("quota text = %q, want a quota wording", text)
	}
}

// 频道侧的失败文案与 Web 侧同源。
func TestTranslateLLMErrorToUserByCategory(t *testing.T) {
	cases := []struct {
		category llm.ErrorCategory
		want     string
	}{
		{llm.CategoryRateLimited, llmErrorText(string(llm.CategoryRateLimited), "")},
		{llm.CategoryQuotaExhausted, llmErrorText(string(llm.CategoryQuotaExhausted), "")},
		{llm.CategoryAuthFailed, llmErrorText(string(llm.CategoryAuthFailed), "")},
		{llm.CategoryUnknown, llmErrorText(string(llm.CategoryUnknown), "")},
	}
	for _, c := range cases {
		err := &llm.UpstreamError{Provider: "openai", Category: c.category}
		if got := translateLLMErrorToUser(err, ""); got != c.want {
			t.Errorf("category %q text = %q, want %q", c.category, got, c.want)
		}
	}
}

// 频道侧只发简短提示，不展开降级细节。
func TestChannelNoticeText(t *testing.T) {
	switched := channelNoticeText(&llm.ModelNotice{Kind: llm.NoticeKindSwitched})
	if !strings.Contains(switched, "备用模型") {
		t.Errorf("switched text = %q, want mention 备用模型", switched)
	}
	if strings.Contains(switched, "openai") || strings.Contains(switched, "quota_exhausted") {
		t.Errorf("channel notice should stay short: %q", switched)
	}

	restored := channelNoticeText(&llm.ModelNotice{Kind: llm.NoticeKindRestored})
	if !strings.Contains(restored, "恢复") {
		t.Errorf("restored text = %q, want mention 恢复", restored)
	}

	if got := channelNoticeText(&llm.ModelNotice{Kind: llm.NoticeKindFailed}); got != "" {
		t.Errorf("failed notice should not produce a channel message, got %q", got)
	}
}

// 备用候选构造失败时跳过该级，进程不退出，其余候选仍可用。
func TestBuildModelChainSkipsFailedSlot(t *testing.T) {
	cfg := &settings.Config{
		Interact: settings.Provider{Model: "m0", Type: "openai"},
		Fallback1: settings.FallbackSlot{
			Model:  "m1",
			Type:   "not-a-provider",
			APIKey: "x",
		},
	}

	chain := buildModelChain(nil, cfg)
	if chain.Len() != 1 {
		t.Errorf("chain length = %d, want 1 (failed slot skipped)", chain.Len())
	}
	if chain.HasFallback() {
		t.Error("chain must not report a fallback candidate")
	}
}

// 主模型是候选 0：复用同一个 client 实例，不另造一份。
func TestBuildModelChainPrimaryIsFirstCandidate(t *testing.T) {
	cfg := &settings.Config{
		Interact: settings.Provider{Model: "m0", Type: "openai"},
	}
	primary := &stubLLM{}
	chain := buildModelChain(primary, cfg)

	cand := chain.CandidateAt(0)
	if cand == nil {
		t.Fatal("no candidate 0")
	}
	if cand.Client != primary {
		t.Error("candidate 0 must be the primary client instance")
	}
	if cand.Model != "m0" {
		t.Errorf("model = %q, want m0", cand.Model)
	}
}

// 编号断档时其后的级别整队失效。
func TestBuildModelChainIgnoresSlotsAfterGap(t *testing.T) {
	cfg := &settings.Config{
		Interact: settings.Provider{Model: "m0", Type: "openai"},
		Fallback2: settings.FallbackSlot{
			Model:  "m2",
			Type:   "openai",
			APIKey: "x",
		},
	}

	chain := buildModelChain(&stubLLM{}, cfg)
	if chain.Len() != 1 {
		t.Errorf("chain length = %d, want 1 (slot 2 invalid without slot 1)", chain.Len())
	}
}

// stubLLM 只需要满足 llm.Client 的形状。
type stubLLM struct{}

func (s *stubLLM) Chat(ctx context.Context, messages []llm.Message, tools []llm.ToolDefinition) (*llm.ChatResult, error) {
	return &llm.ChatResult{}, nil
}

func (s *stubLLM) StreamChat(ctx context.Context, messages []llm.Message, tools []llm.ToolDefinition) iter.Seq2[*llm.Event, error] {
	return func(yield func(*llm.Event, error) bool) {}
}

func (s *stubLLM) Generate(ctx context.Context, prompt string) (string, *llm.Usage, error) {
	return "", nil, nil
}

func (s *stubLLM) Embedding(ctx context.Context, texts []string) ([]float64, error) {
	return nil, nil
}
