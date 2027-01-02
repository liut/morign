package stores

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/liut/morign/pkg/services/i18n"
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

// 标题/关键词模板的语言指令：非 en 冠在模板前（保住 "title:" 生成 cue），
// en 与无语言码原样返回。
func TestLanguagePrefixed(t *testing.T) {
	tpl := "Generate a title.%s\n\n%s\n\ntitle:"

	got := languagePrefixed(i18n.ContextWithCode(context.Background(), i18n.CodeChs), tpl)
	if !strings.HasPrefix(got, "Always respond in Simplified Chinese.\n\n") || !strings.HasSuffix(got, tpl) {
		t.Errorf("chs prefix wrong: %q", got)
	}
	got = languagePrefixed(i18n.ContextWithCode(context.Background(), i18n.CodeCht), tpl)
	if !strings.HasPrefix(got, "Always respond in Traditional Chinese.") {
		t.Errorf("cht prefix wrong: %q", got)
	}
	if got := languagePrefixed(i18n.ContextWithCode(context.Background(), i18n.CodeEn), tpl); got != tpl {
		t.Errorf("en must pass through: %q", got)
	}
	if got := languagePrefixed(context.Background(), tpl); got != tpl {
		t.Errorf("no code must pass through: %q", got)
	}
}
