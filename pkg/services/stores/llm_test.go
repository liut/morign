package stores

import (
	"errors"
	"testing"

	"github.com/liut/morign/pkg/services/llm"
	"github.com/liut/morign/pkg/settings"
)

// 备用候选构造失败必须返回错误，不能退出进程
func TestNewFallbackCandidateUnsupportedProvider(t *testing.T) {
	slot := settings.FallbackSlot{Model: "m", URL: "https://fb.example.com/v1", Type: "gemini"}

	candidate, err := NewFallbackCandidate(slot)
	if err == nil {
		t.Fatal("NewFallbackCandidate 应返回错误")
	}
	if !errors.Is(err, llm.ErrUnsupportedProvider) {
		t.Errorf("err = %v, want ErrUnsupportedProvider", err)
	}
	if candidate.Client != nil {
		t.Error("构造失败时不应返回 client")
	}
}

func TestNewFallbackCandidate(t *testing.T) {
	slot := settings.FallbackSlot{Model: "m", URL: "https://fb.example.com/v1", Type: "openai"}

	candidate, err := NewFallbackCandidate(slot)
	if err != nil {
		t.Fatalf("NewFallbackCandidate: %v", err)
	}
	if candidate.Client == nil {
		t.Error("client 为 nil")
	}
	if candidate.Model != "m" || candidate.Provider != "openai" {
		t.Errorf("candidate = %+v, want model m / provider openai", candidate)
	}
}

// 构造失败的槽位被跳过，其余候选仍可用
func TestNewFallbackCandidatesSkipsFailedSlot(t *testing.T) {
	slots := []settings.FallbackSlot{
		{Model: "m1", URL: "https://fb1.example.com/v1", Type: "openai"},
		{Model: "m2", URL: "https://fb2.example.com/v1", Type: "gemini"},
		{Model: "m3", URL: "https://fb3.example.com/v1", Type: "openai"},
	}

	candidates := NewFallbackCandidates(slots)
	if len(candidates) != 2 {
		t.Fatalf("len(candidates) = %d, want 2", len(candidates))
	}
	if candidates[0].Model != "m1" || candidates[1].Model != "m3" {
		t.Errorf("candidates = %q / %q, want m1 / m3", candidates[0].Model, candidates[1].Model)
	}
}
