package api

import (
	"bytes"
	"context"
	"encoding/json"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/liut/morign/pkg/services/agent"
	"github.com/liut/morign/pkg/services/llm"
)

// scriptedClient 按脚本产出事件，最后产出错误（若有）。
// 用于表达「产出半截后失败」。
type scriptedClient struct {
	steps [][]*llm.Event
	err   error
}

func (c *scriptedClient) StreamChat(ctx context.Context, messages []llm.Message, tools []llm.ToolDefinition) iter.Seq2[*llm.Event, error] {
	return func(yield func(*llm.Event, error) bool) {
		for _, evs := range c.steps {
			for _, ev := range evs {
				if !yield(ev, nil) {
					return
				}
			}
		}
		if c.err != nil {
			yield(nil, c.err)
		}
	}
}

func (c *scriptedClient) Chat(ctx context.Context, messages []llm.Message, tools []llm.ToolDefinition) (*llm.ChatResult, error) {
	return &llm.ChatResult{}, c.err
}

func (c *scriptedClient) Generate(ctx context.Context, prompt string) (string, *llm.Usage, error) {
	return "", nil, nil
}

func (c *scriptedClient) Embedding(ctx context.Context, texts []string) ([]float64, error) {
	return nil, nil
}

// 端到端：主模型产出半截后额度耗尽 → 降级通知 → web 层截断 → 备用模型的完整答案。
//
// 断成两半的责任边界在这里被验一遍：agent 负责把「本次尝试产出的半截文本」放进
// 通知里，web 层负责按它的长度把缓冲尾部切掉。两边对不齐，原始记录里就会多出
// 主模型的半截文本，配对历史里就会多出被截掉的答案。
func TestFallbackFlowTruncatesPartialAndNotifies(t *testing.T) {
	primary := &scriptedClient{
		steps: [][]*llm.Event{{
			{Author: "assistant", Delta: "半截"},
		}},
		err: &llm.UpstreamError{
			Provider:   "openai",
			StatusCode: 402,
			Category:   llm.CategoryQuotaExhausted,
		},
	}
	fallback := &scriptedClient{
		steps: [][]*llm.Event{{
			{Author: "assistant", Delta: "完整答案"},
			{Author: "assistant", Done: true},
		}},
	}

	chain := agent.NewModelChain([]agent.ChainCandidate{
		{Client: primary, Model: "m0", Provider: "openai"},
		{Client: fallback, Model: "m1", Provider: "openai"},
	}, agent.ChainParams{
		MaxRetries:    2,
		BackoffBase:   time.Millisecond,
		BackoffFactor: 2,
		BackoffMax:    5 * time.Millisecond,
		Cooldown:      time.Minute,
		QuotaCooldown: 10 * time.Minute,
		ChainCooldown: time.Second,
	})

	loop := agent.NewAgentLoop(agent.AgentLoopConfig{Chain: chain})

	var (
		answer  string
		partial string
		buf     bytes.Buffer
		chunk   int
	)
	for event, err := range loop.Run(context.Background(), nil, nil) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if event.Notice != nil {
			a, _, p := applyNotice(answer, "", event.Notice)
			answer, partial = a, p
			chunk++
			if !writeModelFallback(&buf, string(rune('0'+chunk)), event.Notice, "") {
				t.Fatal("writeModelFallback failed")
			}
			continue
		}
		answer += event.Delta
	}

	if answer != "完整答案" {
		t.Errorf("answer = %q, want 完整答案 (partial must be truncated)", answer)
	}
	if partial != "半截" {
		t.Errorf("partial = %q, want 半截", partial)
	}

	payloads := ssePayloads(t, buf.String())
	if len(payloads) != 1 {
		t.Fatalf("expected 1 notice payload, got %d: %q", len(payloads), buf.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(payloads[0]), &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	mf, ok := decoded["modelFallback"].(map[string]any)
	if !ok {
		t.Fatalf("payload has no modelFallback: %s", payloads[0])
	}
	if mf["kind"] != llm.NoticeKindSwitched {
		t.Errorf("kind = %v, want %q", mf["kind"], llm.NoticeKindSwitched)
	}
	if mf["toModel"] != "m1" {
		t.Errorf("toModel = %v, want m1", mf["toModel"])
	}
	if mf["reason"] != string(llm.CategoryQuotaExhausted) {
		t.Errorf("reason = %v, want %q", mf["reason"], llm.CategoryQuotaExhausted)
	}
	// 半截文本不进对外报文：它只进原始记录。
	if strings.Contains(buf.String(), "半截") {
		t.Errorf("partial text must not reach the client: %q", buf.String())
	}
}
