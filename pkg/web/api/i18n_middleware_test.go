package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/liut/morign/pkg/services/i18n"
	"github.com/liut/morign/pkg/services/llm"
)

// i18nMiddleware 与 apiFailLLM 的真实拼接链路：chi 路由 → middleware 写 ctx
// → 错误路径经 i18n.Lookup(r) 取串。桩的只有失败本身（构造 UpstreamError）。
func TestI18nMiddlewareEndToEnd(t *testing.T) {
	quota := &llm.UpstreamError{Provider: "p", StatusCode: 402, Category: llm.CategoryQuotaExhausted}
	router := chi.NewRouter()
	router.Use(i18nMiddleware)
	router.Get("/fail", func(w http.ResponseWriter, r *http.Request) {
		apiFailLLM(w, r, 500, quota)
	})
	router.Get("/ctx", func(w http.ResponseWriter, r *http.Request) {
		code, ok := i18n.CodeFromContext(r.Context())
		if !ok {
			t.Error("middleware must have injected the language code")
		}
		_, _ = w.Write([]byte(code))
	})

	cases := []struct {
		accept    string
		wantLang  string
		wantMsgIs func(string) bool
	}{
		{"en-US,en;q=0.9", i18n.CodeEn, func(s string) bool { return s == llmErrorText(string(llm.CategoryQuotaExhausted), i18n.CodeEn) }},
		{"zh-CN,zh;q=0.9", i18n.CodeChs, func(s string) bool { return s == llmErrorText(string(llm.CategoryQuotaExhausted), i18n.CodeChs) }},
		{"zh-TW", i18n.CodeCht, func(s string) bool { return s == llmErrorText(string(llm.CategoryQuotaExhausted), i18n.CodeCht) }},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/fail", nil)
		req.Header.Set("Accept-Language", c.accept)
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("body %q: %v", rec.Body.String(), err)
		}
		msg, _ := body["message"].(string)
		if !c.wantMsgIs(msg) {
			t.Errorf("Accept-Language %q: message = %q", c.accept, msg)
		}
		if code, _ := body["code"].(string); code != string(llm.CategoryQuotaExhausted) {
			t.Errorf("code must stay the category code, got %q", code)
		}

		rec2 := httptest.NewRecorder()
		req2 := httptest.NewRequest("GET", "/ctx", nil)
		req2.Header.Set("Accept-Language", c.accept)
		router.ServeHTTP(rec2, req2)
		if rec2.Body.String() != c.wantLang {
			t.Errorf("ctx code = %q, want %q", rec2.Body.String(), c.wantLang)
		}
	}
}

// ?lang 参数覆盖 header（调试通道）。
func TestI18nMiddlewareParamOverride(t *testing.T) {
	router := chi.NewRouter()
	router.Use(i18nMiddleware)
	router.Get("/ctx", func(w http.ResponseWriter, r *http.Request) {
		code, _ := i18n.CodeFromContext(r.Context())
		_, _ = w.Write([]byte(code))
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/ctx?lang=zh-TW", nil)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	router.ServeHTTP(rec, req)
	if rec.Body.String() != i18n.CodeCht {
		t.Errorf("ctx code = %q, want %q", rec.Body.String(), i18n.CodeCht)
	}
}
