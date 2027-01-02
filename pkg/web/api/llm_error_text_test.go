package api

import (
	"fmt"
	"testing"

	"github.com/liut/morign/pkg/services/agent"
	"github.com/liut/morign/pkg/services/i18n"
	"github.com/liut/morign/pkg/services/llm"
)

// 循环耗尽必须归到专属码并拿到专属文案，不落 unknown 兜底句。
func TestMaxIterationsErrorMapping(t *testing.T) {
	wrapped := fmt.Errorf("agent wrapper: %w", agent.ErrMaxIterations)

	if code := llmErrorCode(wrapped); code != agent.MaxIterationsCode {
		t.Errorf("llmErrorCode = %q, want %q", code, agent.MaxIterationsCode)
	}
	text := llmErrorText(agent.MaxIterationsCode, "")
	if text == "" || text == llmErrorText(string(llm.CategoryUnknown), "") {
		t.Errorf("llmErrorText = %q, want dedicated text", text)
	}
}

// TestErrorDictCompleteness 是「缺语言列 = 无声漏源串」的回归网：
// 每个键在三种语言码下都必须解析出译文（catalog 未命中会回显 key 本身）。
func TestErrorDictCompleteness(t *testing.T) {
	languages := []string{i18n.CodeEn, i18n.CodeChs, i18n.CodeCht}
	check := func(table map[string][3]string, label string) {
		for key := range table {
			for _, lang := range languages {
				got := i18n.TextWith(lang, key)
				if got == key || got == "" {
					t.Errorf("%s[%s][%s] unresolved: %q", label, key, lang, got)
				}
			}
		}
	}
	check(llmErrorTexts, "llmErrorTexts")
	check(noticeTexts, "noticeTexts")
}

// 同一失败在不同 Accept-Language 下说不同语言的话，码不变。
func TestErrorTextLanguageRouting(t *testing.T) {
	code := string(llm.CategoryRateLimited)
	zh := llmErrorText(code, i18n.CodeChs)
	en := llmErrorText(code, i18n.CodeEn)
	cht := llmErrorText(code, i18n.CodeCht)
	if zh == en || zh == cht || en == cht {
		t.Errorf("three languages must differ: zh=%q en=%q cht=%q", zh, en, cht)
	}
	// 未知码：任何语言都落到 CategoryUnknown 的对应语言列，不透出机器串。
	for _, lang := range []string{i18n.CodeEn, i18n.CodeChs, ""} {
		got := llmErrorText("no_such_code", lang)
		want := llmErrorText(string(llm.CategoryUnknown), lang)
		if got != want || got == "no_such_code" {
			t.Errorf("unknown code lang=%q got %q want %q", lang, got, want)
		}
	}
}

// 降级通知文案同样按语言渲染（web 通知行与失败行同源同语言）。
func TestNoticeTextsLanguageRouting(t *testing.T) {
	restoredZh := i18n.TextWith(i18n.CodeChs, noticeKeyRestored)
	restoredEn := i18n.TextWith(i18n.CodeEn, noticeKeyRestored)
	if restoredZh == restoredEn {
		t.Errorf("notice text must differ by language: %q vs %q", restoredZh, restoredEn)
	}
	mf := modelFallbackForJSON(&llm.ModelNotice{Kind: llm.NoticeKindRestored}, i18n.CodeEn)
	if mf.Message != restoredEn {
		t.Errorf("fallback message = %q, want %q", mf.Message, restoredEn)
	}
}
