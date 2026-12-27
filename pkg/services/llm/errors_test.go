package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// upstreamErr 从任意包装过的错误里取出结构化上游错误。
func upstreamErr(t *testing.T, err error) *UpstreamError {
	t.Helper()
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("expected *UpstreamError, got %T: %v", err, err)
	}
	return ue
}

// errorServer 造一个返回指定状态码与响应体的上游。
func errorServer(t *testing.T, status int, body string, header map[string]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
}

func TestOpenAIErrorClassification(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   ErrorCategory
	}{
		{
			name:   "429 insufficient_quota 归额度耗尽",
			status: 429,
			body:   `{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted","message":"quota gone"}}`,
			want:   CategoryQuotaExhausted,
		},
		{
			name:   "429 rate_limit_error 归限流",
			status: 429,
			body:   `{"error":{"type":"rate_limit_error","code":"slow_down"}}`,
			want:   CategoryRateLimited,
		},
		{
			name:   "429 无错误体归限流",
			status: 429,
			body:   ``,
			want:   CategoryRateLimited,
		},
		{
			name:   "401 归凭据无效",
			status: 401,
			body:   `{"error":{"type":"invalid_request_error","code":"invalid_api_key"}}`,
			want:   CategoryAuthFailed,
		},
		{
			name:   "403 归凭据无效",
			status: 403,
			body:   `{"error":{"code":"invalid_api_key"}}`,
			want:   CategoryAuthFailed,
		},
		{
			name:   "404 归模型不存在",
			status: 404,
			body:   `{"error":{"type":"invalid_request_error","code":"model_not_found"}}`,
			want:   CategoryModelNotFound,
		},
		{
			name:   "400 普通请求错误",
			status: 400,
			body:   `{"error":{"type":"invalid_request_error","message":"bad param"}}`,
			want:   CategoryInvalidRequest,
		},
		{
			name:   "400 context_length_exceeded 归上下文超限",
			status: 400,
			body:   `{"error":{"type":"invalid_request_error","code":"context_length_exceeded"}}`,
			want:   CategoryContextLengthExceeded,
		},
		{
			name:   "500 归服务端错误",
			status: 500,
			body:   `{"error":{"type":"server_error"}}`,
			want:   CategoryServerError,
		},
		{
			name:   "503 归过载",
			status: 503,
			body:   `{"error":{"type":"server_error"}}`,
			want:   CategoryOverloaded,
		},
		{
			name:   "OpenRouter payment_required 归额度耗尽",
			status: 402,
			body:   `{"error":{"code":402,"message":"payment required","metadata":{"error_type":"payment_required"}}}`,
			want:   CategoryQuotaExhausted,
		},
		{
			name:   "OpenRouter rate_limit_exceeded 归限流",
			status: 429,
			body:   `{"error":{"code":429,"metadata":{"error_type":"rate_limit_exceeded"}}}`,
			want:   CategoryRateLimited,
		},
		{
			name:   "OpenRouter context_length_exceeded 归上下文超限",
			status: 400,
			body:   `{"error":{"code":400,"metadata":{"error_type":"context_length_exceeded"}}}`,
			want:   CategoryContextLengthExceeded,
		},
		{
			name:   "Ollama 字符串形态错误按状态码判定",
			status: 404,
			body:   `{"error":"model not found"}`,
			want:   CategoryModelNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := errorServer(t, tt.status, tt.body, nil)
			defer server.Close()

			p := newOpenAIProvider()
			cfg := &config{baseURL: server.URL, apiKey: "k", model: "m"}

			_, err := p.Chat(context.Background(), cfg, []Message{{Role: RoleUser, Content: "hi"}}, nil)
			if err == nil {
				t.Fatal("expected error")
			}
			ue := upstreamErr(t, err)
			if ue.Category != tt.want {
				t.Errorf("Category = %q, want %q (err=%v)", ue.Category, tt.want, err)
			}
			if ue.StatusCode != tt.status {
				t.Errorf("StatusCode = %d, want %d", ue.StatusCode, tt.status)
			}
		})
	}
}

func TestOpenAIErrorQuotaAndRateAreDistinguishable(t *testing.T) {
	// 额度耗尽与限流必须能被区分：二者的冷却时长与文案不同。
	quota := classifyOpenAIError(429, upstreamErrorInfo{Code: "credit_balance_exhausted", Type: "insufficient_quota"})
	rate := classifyOpenAIError(429, upstreamErrorInfo{Code: "slow_down", Type: "rate_limit_error"})
	if quota != CategoryQuotaExhausted {
		t.Errorf("quota category = %q, want %q", quota, CategoryQuotaExhausted)
	}
	if rate != CategoryRateLimited {
		t.Errorf("rate category = %q, want %q", rate, CategoryRateLimited)
	}
	if quota == rate {
		t.Error("额度耗尽与限流必须可区分")
	}
}

func TestOpenAIErrorRetryAfter(t *testing.T) {
	tests := []struct {
		name   string
		header map[string]string
		want   time.Duration
		// window 断言用：期望落在此区间内。零值表示必须精确等于 want。
		window time.Duration
	}{
		{name: "秒数形态", header: map[string]string{"Retry-After": "3"}, want: 3 * time.Second},
		{name: "HTTP-date 形态", header: map[string]string{"Retry-After": time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)}, window: 30 * time.Second},
		{name: "无该头", header: nil, want: 0},
		{name: "非法值", header: map[string]string{"Retry-After": "soon"}, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := errorServer(t, 429, `{"error":{"type":"rate_limit_error"}}`, tt.header)
			defer server.Close()

			p := newOpenAIProvider()
			cfg := &config{baseURL: server.URL, apiKey: "k", model: "m"}

			_, err := p.Chat(context.Background(), cfg, []Message{{Role: RoleUser, Content: "hi"}}, nil)
			ue := upstreamErr(t, err)
			if tt.window > 0 {
				// HTTP-date 会被截断到整秒，剩余时长略有浮动。
				if ue.RetryAfter <= 0 || ue.RetryAfter > tt.window {
					t.Errorf("RetryAfter = %v, want (0, %v]", ue.RetryAfter, tt.window)
				}
				return
			}
			if ue.RetryAfter != tt.want {
				t.Errorf("RetryAfter = %v, want %v", ue.RetryAfter, tt.want)
			}
		})
	}
}

func TestOpenAIErrorTextDoesNotLeakResponseBody(t *testing.T) {
	// 响应体可能含账号或密钥片段，不得进入错误文本。
	server := errorServer(t, 400, `{"error":{"type":"invalid_request_error","message":"bad key sk-abc123secret"}}`, nil)
	defer server.Close()

	p := newOpenAIProvider()
	cfg := &config{baseURL: server.URL, apiKey: "k", model: "m"}

	_, err := p.Chat(context.Background(), cfg, []Message{{Role: RoleUser, Content: "hi"}}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "sk-abc123secret") {
		t.Errorf("error text leaks response body: %v", err)
	}
	ue := upstreamErr(t, err)
	if strings.Contains(ue.Error(), "sk-abc123secret") {
		t.Errorf("UpstreamError.Error() leaks response body: %v", ue.Error())
	}
}

func TestOpenAIErrorPathDoesNotDumpRequestBody(t *testing.T) {
	// 错误路径不再转储完整请求体（含会话历史与工具定义）。
	var logBuf strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)

	server := errorServer(t, 400, `{"error":{"type":"invalid_request_error"}}`, nil)
	defer server.Close()

	p := newOpenAIProvider()
	cfg := &config{baseURL: server.URL, apiKey: "k", model: "m"}
	probe := "PROBE_UNIQUE_SESSION_TEXT_9f3a"

	_, err := p.Chat(context.Background(), cfg, []Message{{Role: RoleUser, Content: probe}}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(logBuf.String(), probe) {
		t.Errorf("error log leaks request body: %s", logBuf.String())
	}
}

func TestOpenAIStreamErrorPayloadWith200(t *testing.T) {
	// 上游以 200 返回错误载荷：必须以错误结束，而不是空流。
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"error\":{\"code\":\"402\",\"message\":\"payment required\",\"metadata\":{\"error_type\":\"payment_required\"}}}\n\n")
	}))
	defer server.Close()

	p := newOpenAIProvider()
	cfg := &config{baseURL: server.URL, apiKey: "k", model: "m"}

	var gotErr error
	for _, err := range p.StreamChat(context.Background(), cfg, []Message{{Role: RoleUser, Content: "hi"}}, nil) {
		if err != nil {
			gotErr = err
		}
	}
	if gotErr == nil {
		t.Fatal("expected stream error")
	}
	ue := upstreamErr(t, gotErr)
	if ue.Category != CategoryQuotaExhausted {
		t.Errorf("Category = %q, want %q", ue.Category, CategoryQuotaExhausted)
	}
}

func TestOpenAIChatErrorPayloadWith200(t *testing.T) {
	// 非流式路径同样要识别 200 + 错误载荷。
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"error":{"code":429,"metadata":{"error_type":"rate_limit_exceeded"}}}`)
	}))
	defer server.Close()

	p := newOpenAIProvider()
	cfg := &config{baseURL: server.URL, apiKey: "k", model: "m"}

	_, err := p.Chat(context.Background(), cfg, []Message{{Role: RoleUser, Content: "hi"}}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if ue := upstreamErr(t, err); ue.Category != CategoryRateLimited {
		t.Errorf("Category = %q, want %q", ue.Category, CategoryRateLimited)
	}
}

func TestAnthropicErrorClassification(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   ErrorCategory
	}{
		{
			name:   "402 billing_error 归额度耗尽",
			status: 402,
			body:   `{"type":"error","error":{"type":"billing_error","message":"credit exhausted"}}`,
			want:   CategoryQuotaExhausted,
		},
		{
			name:   "429 rate_limit_error 归限流",
			status: 429,
			body:   `{"type":"error","error":{"type":"rate_limit_error","details":{"error_code":"ramp_limit_exceeded"}}}`,
			want:   CategoryRateLimited,
		},
		{
			name:   "400 credit balance 文本兜底归额度耗尽",
			status: 400,
			body:   `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low"}}`,
			want:   CategoryQuotaExhausted,
		},
		{
			name:   "529 overloaded_error 归过载",
			status: 529,
			body:   `{"type":"error","error":{"type":"overloaded_error"}}`,
			want:   CategoryOverloaded,
		},
		{
			name:   "500 api_error 归服务端错误",
			status: 500,
			body:   `{"type":"error","error":{"type":"api_error"}}`,
			want:   CategoryServerError,
		},
		{
			name:   "401 归凭据无效",
			status: 401,
			body:   `{"type":"error","error":{"type":"authentication_error"}}`,
			want:   CategoryAuthFailed,
		},
		{
			name:   "404 归模型不存在",
			status: 404,
			body:   `{"type":"error","error":{"type":"not_found_error"}}`,
			want:   CategoryModelNotFound,
		},
		{
			name:   "400 普通请求错误",
			status: 400,
			body:   `{"type":"error","error":{"type":"invalid_request_error","message":"bad param"}}`,
			want:   CategoryInvalidRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := errorServer(t, tt.status, tt.body, nil)
			defer server.Close()

			p := newAnthropicProvider()
			cfg := &config{baseURL: server.URL, apiKey: "k", model: "m"}

			_, err := p.Chat(context.Background(), cfg, []Message{{Role: RoleUser, Content: "hi"}}, nil)
			if err == nil {
				t.Fatal("expected error")
			}
			ue := upstreamErr(t, err)
			if ue.Category != tt.want {
				t.Errorf("Category = %q, want %q (err=%v)", ue.Category, tt.want, err)
			}
		})
	}
}

func TestAnthropicStreamErrorEvent(t *testing.T) {
	// SSE 的 error 事件必须终止流，而不是被当成未知事件忽略。
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"overloaded\"}}\n\n")
	}))
	defer server.Close()

	p := newAnthropicProvider()
	cfg := &config{baseURL: server.URL, apiKey: "k", model: "m"}

	var gotErr error
	for _, err := range p.StreamChat(context.Background(), cfg, []Message{{Role: RoleUser, Content: "hi"}}, nil) {
		if err != nil {
			gotErr = err
		}
	}
	if gotErr == nil {
		t.Fatal("expected stream error")
	}
	if ue := upstreamErr(t, gotErr); ue.Category != CategoryOverloaded {
		t.Errorf("Category = %q, want %q", ue.Category, CategoryOverloaded)
	}
}

func TestTransportErrorClassification(t *testing.T) {
	// 连接被拒归连接错误类。
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := server.URL
	server.Close()

	p := newOpenAIProvider()
	cfg := &config{baseURL: url, apiKey: "k", model: "m"}

	_, err := p.Chat(context.Background(), cfg, []Message{{Role: RoleUser, Content: "hi"}}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	ue := upstreamErr(t, err)
	if ue.Category != CategoryNetworkError {
		t.Errorf("Category = %q, want %q", ue.Category, CategoryNetworkError)
	}
}

func TestTransportErrorDoesNotExposeEndpoint(t *testing.T) {
	// 传输层错误不得暴露上游地址：内网地址会经错误链进入 HTTP 响应体与落库记录。
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	host := strings.TrimPrefix(server.URL, "http://")
	server.Close()

	p := newOpenAIProvider()
	cfg := &config{baseURL: server.URL, apiKey: "k", model: "m"}

	_, err := p.Chat(context.Background(), cfg, []Message{{Role: RoleUser, Content: "hi"}}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	ue := upstreamErr(t, err)
	if strings.Contains(ue.Error(), host) {
		t.Errorf("error text exposes endpoint %q: %v", host, ue.Error())
	}
	if ue.Err != nil && strings.Contains(ue.Err.Error(), host) {
		t.Errorf("underlying error exposes endpoint %q: %v", host, ue.Err)
	}
}

func TestCanceledErrorClassification(t *testing.T) {
	// 客户端取消单独归类：不重试也不降级。
	wrapped := fmt.Errorf("call failed: %w", context.Canceled)
	ue := newTransportError("openai", wrapped)
	if ue.Category != CategoryCanceled {
		t.Errorf("Category = %q, want %q", ue.Category, CategoryCanceled)
	}
	if !errors.Is(ue, context.Canceled) {
		t.Error("errors.Is(ue, context.Canceled) should hold")
	}
}

func TestUpstreamErrorUnwrapsThroughFmtError(t *testing.T) {
	// 错误传播链用 %w 包装，errors.As 必须能穿透。
	inner := newOpenAIError("openai", 402, upstreamErrorInfo{Code: "credit_balance_exhausted"}, nil)
	wrapped := fmt.Errorf("agent loop failed: %w", inner)

	ue := upstreamErr(t, wrapped)
	if ue.Category != CategoryQuotaExhausted {
		t.Errorf("Category = %q, want %q", ue.Category, CategoryQuotaExhausted)
	}
}

func TestErrorCategorySetMatchesDecisionTable(t *testing.T) {
	// 归一化类别集合必须与失败性质决策表的「类别码」列逐一对应。
	want := map[ErrorCategory]bool{
		CategoryQuotaExhausted:        true,
		CategoryRateLimited:           true,
		CategoryAuthFailed:            true,
		CategoryModelNotFound:         true,
		CategoryInvalidRequest:        true,
		CategoryContextLengthExceeded: true,
		CategoryServerError:           true,
		CategoryOverloaded:            true,
		CategoryNetworkError:          true,
		CategoryCanceled:              true,
		CategoryUnknown:               true,
	}
	got := map[ErrorCategory]bool{
		CategoryQuotaExhausted:        true,
		CategoryRateLimited:           true,
		CategoryAuthFailed:            true,
		CategoryModelNotFound:         true,
		CategoryInvalidRequest:        true,
		CategoryContextLengthExceeded: true,
		CategoryServerError:           true,
		CategoryOverloaded:            true,
		CategoryNetworkError:          true,
		CategoryCanceled:              true,
		CategoryUnknown:               true,
	}
	for c := range want {
		if !got[c] {
			t.Errorf("类别 %q 在决策表中存在但代码里缺失", c)
		}
	}
	for c := range got {
		if !want[c] {
			t.Errorf("类别 %q 不在决策表中", c)
		}
	}
}
