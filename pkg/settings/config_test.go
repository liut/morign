package settings

import (
	"fmt"
	"os"
	"testing"

	"github.com/kelseyhightower/envconfig"
)

// processConfig 在补齐必需变量后解析一份独立配置，避免污染 Current
func processConfig(t *testing.T) *Config {
	t.Helper()
	t.Setenv("MORIGN_HTTP_LISTEN", ":0")
	t.Setenv("MORIGN_REDIS_URI", "redis://localhost:6379/1")
	for _, name := range []string{"INTERACT", "EMBEDDING", "SUMMARIZE", "RERANK"} {
		t.Setenv("MORIGN_"+name+"_MODEL", "test-model")
	}

	cfg := new(Config)
	if err := envconfig.Process(Name, cfg); err != nil {
		t.Fatalf("envconfig.Process: %v", err)
	}
	return cfg
}

// unsetEnv 取消一个环境变量，测试结束后恢复原值
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
}

// clearFallbackEnv 清掉全部备用候选相关的环境变量，槽位内层键名由字段名派生
func clearFallbackEnv(t *testing.T) {
	t.Helper()
	for i := 1; i <= FallbackSlotCount; i++ {
		for _, suffix := range []string{"MODEL", "URL", "APIKEY", "TYPE", "DEBUG", "LOGDIR", "TEMPERATURE", "TIMEOUTSECONDS"} {
			unsetEnv(t, fmt.Sprintf("MORIGN_FALLBACK_%d_%s", i, suffix))
		}
	}
}

func TestToolResultMaxCharsDefault(t *testing.T) {
	t.Setenv("MORIGN_TOOL_RESULT_MAX_CHARS", "")
	if err := os.Unsetenv("MORIGN_TOOL_RESULT_MAX_CHARS"); err != nil {
		t.Fatal(err)
	}

	if got := processConfig(t).ToolResultMaxChars; got != 20000 {
		t.Errorf("ToolResultMaxChars = %d, want 20000", got)
	}
}

func TestToolResultMaxCharsFromEnv(t *testing.T) {
	t.Setenv("MORIGN_TOOL_RESULT_MAX_CHARS", "1234")

	if got := processConfig(t).ToolResultMaxChars; got != 1234 {
		t.Errorf("ToolResultMaxChars = %d, want 1234", got)
	}
}

func TestFallbackSlotCountMatchesSlots(t *testing.T) {
	clearFallbackEnv(t)

	if got := len(processConfig(t).FallbackSlots()); got != FallbackSlotCount {
		t.Errorf("len(FallbackSlots()) = %d, want %d", got, FallbackSlotCount)
	}
}

func TestFallbackCandidatesSingleSlot(t *testing.T) {
	clearFallbackEnv(t)
	t.Setenv("MORIGN_FALLBACK_1_MODEL", "fb-1")
	t.Setenv("MORIGN_FALLBACK_1_URL", "https://fb1.example.com/v1")
	t.Setenv("MORIGN_FALLBACK_1_APIKEY", "fb-key-1")
	t.Setenv("MORIGN_FALLBACK_1_DEBUG", "true")
	t.Setenv("MORIGN_FALLBACK_1_LOGDIR", "/tmp/fb-logs")
	t.Setenv("MORIGN_FALLBACK_1_TEMPERATURE", "0.3")
	t.Setenv("MORIGN_FALLBACK_1_TIMEOUTSECONDS", "42")

	candidates := processConfig(t).FallbackCandidates()
	if len(candidates) != 1 {
		t.Fatalf("len(FallbackCandidates()) = %d, want 1", len(candidates))
	}
	got := candidates[0]
	if got.Model != "fb-1" || got.URL != "https://fb1.example.com/v1" || got.APIKey != "fb-key-1" {
		t.Errorf("candidate = %+v, want fb-1 / https://fb1.example.com/v1 / fb-key-1", got)
	}
	if got.Type != "openai" {
		t.Errorf("candidate.Type = %q, want openai", got.Type)
	}
	if !got.Debug || got.LogDir != "/tmp/fb-logs" || got.Temperature != 0.3 || got.TimeoutSeconds != 42 {
		t.Errorf("candidate = %+v, want debug/logdir/temperature/timeout 均已赋值", got)
	}
}

func TestFallbackCandidatesThreeSlotsInOrder(t *testing.T) {
	clearFallbackEnv(t)
	for i := 1; i <= FallbackSlotCount; i++ {
		t.Setenv(fmt.Sprintf("MORIGN_FALLBACK_%d_MODEL", i), fmt.Sprintf("fb-%d", i))
		t.Setenv(fmt.Sprintf("MORIGN_FALLBACK_%d_URL", i), fmt.Sprintf("https://fb%d.example.com/v1", i))
		t.Setenv(fmt.Sprintf("MORIGN_FALLBACK_%d_APIKEY", i), fmt.Sprintf("fb-key-%d", i))
	}

	candidates := processConfig(t).FallbackCandidates()
	if len(candidates) != FallbackSlotCount {
		t.Fatalf("len(FallbackCandidates()) = %d, want %d", len(candidates), FallbackSlotCount)
	}
	for i, c := range candidates {
		if want := fmt.Sprintf("fb-%d", i+1); c.Model != want {
			t.Errorf("candidate[%d].Model = %q, want %q", i, c.Model, want)
		}
	}
}

// 编号必须从 1 连续：只配第 2 级时第 1 级缺槽，整队失效
func TestFallbackCandidatesTruncatedWhenFirstSlotMissing(t *testing.T) {
	clearFallbackEnv(t)
	t.Setenv("MORIGN_FALLBACK_2_MODEL", "fb-2")
	t.Setenv("MORIGN_FALLBACK_2_URL", "https://fb2.example.com/v1")
	t.Setenv("MORIGN_FALLBACK_2_APIKEY", "fb-key-2")

	if got := len(processConfig(t).FallbackCandidates()); got != 0 {
		t.Errorf("len(FallbackCandidates()) = %d, want 0", got)
	}
}

// 半配置槽位视为未配置：第 1 级只有模型名时，第 2 级即便配全也不生效
func TestFallbackCandidatesTruncatedWhenSlotHalfConfigured(t *testing.T) {
	clearFallbackEnv(t)
	t.Setenv("MORIGN_FALLBACK_1_MODEL", "fb-1")
	t.Setenv("MORIGN_FALLBACK_2_MODEL", "fb-2")
	t.Setenv("MORIGN_FALLBACK_2_URL", "https://fb2.example.com/v1")
	t.Setenv("MORIGN_FALLBACK_2_APIKEY", "fb-key-2")

	if got := len(processConfig(t).FallbackCandidates()); got != 0 {
		t.Errorf("len(FallbackCandidates()) = %d, want 0", got)
	}
}

// 裸名 MODEL / API_KEY 不得污染备用槽位：槽位内层无 envconfig tag，无裸名回退
func TestFallbackCandidatesNotPollutedByBareEnvNames(t *testing.T) {
	clearFallbackEnv(t)
	t.Setenv("MODEL", "bare-model")
	t.Setenv("API_KEY", "bare-key")
	t.Setenv("MORIGN_FALLBACK_1_MODEL", "fb-1")
	t.Setenv("MORIGN_FALLBACK_1_URL", "https://fb1.example.com/v1")
	t.Setenv("MORIGN_FALLBACK_1_APIKEY", "fb-key-1")

	cfg := processConfig(t)
	candidates := cfg.FallbackCandidates()
	if len(candidates) != 1 {
		t.Fatalf("len(FallbackCandidates()) = %d, want 1", len(candidates))
	}
	if candidates[0].Model != "fb-1" || candidates[0].APIKey != "fb-key-1" {
		t.Errorf("candidate = %+v, want fb-1 / fb-key-1", candidates[0])
	}
	if cfg.Fallback2.Model != "" || cfg.Fallback2.APIKey != "" {
		t.Errorf("Fallback2 = %+v, want empty (裸名不得回退到槽位)", cfg.Fallback2)
	}
}

// 槽位类型不带必填校验：全部缺失时 Process 不报错，主模型配置仍正常赋值
func TestFallbackSlotsAbsentKeepsConfigValid(t *testing.T) {
	clearFallbackEnv(t)

	cfg := processConfig(t)
	if cfg.Interact.Model != "test-model" {
		t.Errorf("Interact.Model = %q, want test-model", cfg.Interact.Model)
	}
	if got := len(cfg.FallbackCandidates()); got != 0 {
		t.Errorf("len(FallbackCandidates()) = %d, want 0", got)
	}
}

// 槽位声明在 Provider 字段之前：Process 在第一个 required 字段处提前返回后，
// 槽位字段仍已被赋值
func TestFallbackSlotsAssignedBeforeRequiredEarlyReturn(t *testing.T) {
	clearFallbackEnv(t)
	unsetEnv(t, "MORIGN_EMBEDDING_MODEL")
	unsetEnv(t, "MODEL")
	t.Setenv("MORIGN_FALLBACK_1_MODEL", "fb-1")
	t.Setenv("MORIGN_FALLBACK_1_URL", "https://fb1.example.com/v1")
	t.Setenv("MORIGN_FALLBACK_1_APIKEY", "fb-key-1")

	cfg := new(Config)
	if err := envconfig.Process(Name, cfg); err == nil {
		t.Fatal("envconfig.Process 应因缺少必填的 Embedding.Model 报错")
	}
	if cfg.Fallback1.Model != "fb-1" || cfg.Fallback1.URL != "https://fb1.example.com/v1" || cfg.Fallback1.APIKey != "fb-key-1" {
		t.Errorf("Fallback1 = %+v, want fb-1 / https://fb1.example.com/v1 / fb-key-1", cfg.Fallback1)
	}
}

func TestFallbackRetryAndCooldownDefaults(t *testing.T) {
	clearFallbackEnv(t)

	cfg := processConfig(t)
	if cfg.FallbackMaxRetries != 2 {
		t.Errorf("FallbackMaxRetries = %d, want 2", cfg.FallbackMaxRetries)
	}
	if cfg.FallbackBackoffBaseMS != 500 {
		t.Errorf("FallbackBackoffBaseMS = %d, want 500", cfg.FallbackBackoffBaseMS)
	}
	if cfg.FallbackBackoffFactor != 2 {
		t.Errorf("FallbackBackoffFactor = %v, want 2", cfg.FallbackBackoffFactor)
	}
	if cfg.FallbackBackoffMaxMS != 5000 {
		t.Errorf("FallbackBackoffMaxMS = %d, want 5000", cfg.FallbackBackoffMaxMS)
	}
	if cfg.FallbackCooldownSeconds != 60 {
		t.Errorf("FallbackCooldownSeconds = %d, want 60", cfg.FallbackCooldownSeconds)
	}
	if cfg.FallbackQuotaCooldownSeconds != 600 {
		t.Errorf("FallbackQuotaCooldownSeconds = %d, want 600", cfg.FallbackQuotaCooldownSeconds)
	}
	if cfg.FallbackChainCooldownSeconds != 5 {
		t.Errorf("FallbackChainCooldownSeconds = %d, want 5", cfg.FallbackChainCooldownSeconds)
	}
}
