package i18n

import (
	"context"
	"net/http/httptest"
	"testing"
)

func TestLookupFromHeader(t *testing.T) {
	cases := []struct {
		accept string
		want   string
	}{
		{"zh-CN,zh;q=0.9,en;q=0.8", CodeChs},
		{"zh-TW", CodeCht},
		{"zh-HK", CodeCht},
		{"zh-Hant-HK", CodeCht},
		{"zh", CodeChs},
		{"zh-Hans-SG", CodeChs},
		{"en-US,en;q=0.9", CodeEn},
		{"fr,fr-FR;q=0.9,en;q=0.8", CodeEn}, // 无中文头时显式 en 条目胜出
		{"de-DE,de;q=0.9", CodeChs},         // 无英中候选 → 服务端默认
		{"", CodeChs},
		{"ko-KR,ja;q=0.9", CodeChs},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept-Language", c.accept)
		if got := Lookup(r); got != c.want {
			t.Errorf("Accept-Language %q: got %q want %q", c.accept, got, c.want)
		}
	}
}

func TestLookupParamOverridesHeader(t *testing.T) {
	r := httptest.NewRequest("GET", "/?lang=zh-TW", nil)
	r.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if got := Lookup(r); got != CodeCht {
		t.Errorf("?lang override: got %q want %q", got, CodeCht)
	}
}

// TestTResolvesNotKey 锁死 Sprintf 查找路径：登记的键必须解析出译文而非键本身。
func TestTResolvesNotKey(t *testing.T) {
	key := "test.completeness.key"
	Register(key, [3]string{"EN text", "中文文案", "中文文案（繁）"})
	for _, code := range codes {
		if got := TextWith(code, key); got == key || got == "" {
			t.Errorf("code %s: TWith returned %q (unresolved)", code, got)
		}
	}
	if got := TextWith(CodeCht, key); got != "中文文案（繁）" {
		t.Errorf("cht: got %q", got)
	}
}

func TestTWithUnknownCodeFallsToDefault(t *testing.T) {
	Register("test.default.fallback", [3]string{"EN", "中", "繁"})
	if got := TextWith("ko", "test.default.fallback"); got != "中" {
		t.Errorf("unknown code: got %q want default chs", got)
	}
	if got := Text("test.default.fallback"); got != "中" {
		t.Errorf("T: got %q want default chs", got)
	}
}

func TestSetDefaultLang(t *testing.T) {
	t.Cleanup(func() { SetDefaultLang("zh-Hans") })
	SetDefaultLang("en")
	if DefaultCode() != CodeEn {
		t.Fatalf("DefaultCode = %q", DefaultCode())
	}
	if got := Text("test.default.fallback"); got != "EN" {
		t.Errorf("after default en: got %q", got)
	}
	SetDefaultLang("not a tag!!") // 解析失败保持现值
	if DefaultCode() != CodeEn {
		t.Errorf("invalid tag must not change default, got %q", DefaultCode())
	}
}

func TestContextCodeRoundTrip(t *testing.T) {
	ctx := ContextWithCode(context.Background(), CodeEn)
	code, ok := CodeFromContext(ctx)
	if !ok || code != CodeEn {
		t.Fatalf("round trip got %q ok=%v", code, ok)
	}
	if _, ok := CodeFromContext(context.Background()); ok {
		t.Error("empty ctx must report ok=false")
	}
}

func TestPromptName(t *testing.T) {
	want := map[string]string{
		CodeEn:  "English",
		CodeChs: "Simplified Chinese",
		CodeCht: "Traditional Chinese",
	}
	for code, name := range want {
		if got := PromptName(code); got != name {
			t.Errorf("PromptName(%q) = %q want %q", code, got, name)
		}
	}
	if got := PromptName(""); got != want[DefaultCode()] {
		t.Errorf("empty code must map to default, got %q", got)
	}
}
