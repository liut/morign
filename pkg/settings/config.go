package settings

import (
	"log"
	"time"

	"github.com/kelseyhightower/envconfig"
)

// consts
const (
	Name = "Morign"

	// FallbackSlotCount 备用候选槽位数量（编译期常量）
	FallbackSlotCount = 3
)

// Config ...
type Config struct {
	Name         string `ignored:"true"`
	Version      string `ignored:"true"`
	PgStoreDSN   string `envconfig:"PG_STORE_DSN" default:"postgres://morign@localhost/morign?sslmode=disable"`
	PgTSConfig   string `envconfig:"PG_TS_CONFIG"`
	PgQueryDebug bool   `envconfig:"PG_QUERY_DEBUG"`
	DbAutoInit   bool   `envconfig:"DB_AUTO_INIT"`
	SentryDSN    string `envconfig:"SENTRY_DSN" `
	HTTPListen   string `envconfig:"HTTP_LISTEN" default:":5001" required:"true"`
	APIPrefix    string `envconfig:"API_PREFIX" default:"/api" desc:"API path prefix"`
	RedisURI     string `envconfig:"redis_uri" default:"redis://localhost:6379/1" required:"true"`

	AllowOrigins []string `envconfig:"allow_origins" default:"*" desc:"cors"` // CORS: 允许的 Origin 调用来源
	AuthRequired bool     `envconfig:"Auth_Required"`
	AuthSecret   string   `envconfig:"Auth_Secret" desc:"for chatgpt-web session only"`
	CookieName   string   `envconfig:"Cookie_Name" default:"oaic" desc:"for oauth client"`
	CookiePath   string   `envconfig:"Cookie_Path" default:"/" desc:"for oauth client"`
	CookieDomain string   `envconfig:"Cookie_Domain" desc:"for oauth client"`
	CookieMaxAge int      `envconfig:"Cookie_MaxAge" desc:"seconds of cookie maxAge"`

	OAuthAuthMCP bool   `envconfig:"OAuth_Auth_MCP" desc:"OAuth MCP need authorized first"`
	OAuthName    string `envconfig:"OAuth_Name" default:"oauth" desc:"Name of OAuth SP"`
	OAuthPathMCP string `envconfig:"OAuth_Path_MCP" desc:"OAuth SP as A MCP Server"`

	// BusPrefix is the base URL for Bus API calls (used by capability invoke)
	BusPrefix string `envconfig:"Bus_Prefix" desc:"Prefix for Bus API"`
	BusResult string `envconfig:"Bus_Result" default:"result"`

	// OAuthInternalURL is the base URL for aurora internal API calls
	OAuthInternalURL string `envconfig:"OAUTH_INTERNAL_URL" desc:"aurora internal API base URL, e.g. http://aurora:3560/api/intra"`
	ServiceAuthKey   string `envconfig:"SERVICE_AUTH_KEY" desc:"pre-shared key for aurora internal service calls"`

	SitePathMe   string `envconfig:"Site_Path_Me" desc:"OAuth SP Path of /api/me in whole site"`
	SiteTokenKey string `envconfig:"Site_Token_Key" default:"token" desc:"token key in whole site"`

	StrataMCPURL string `envconfig:"Strata_MCP_URL"`

	WebAppPath string `envconfig:"Web_App_Path" default:"/" desc:"web app path for oauth redirect"`

	PresetFile  string `envconfig:"preset_file" desc:"custom welcome and messages"`
	QAEmbedding bool   `envconfig:"QA_Embedding" desc:"enable embed QA into prompt"`
	QAChatLog   bool   `envconfig:"QA_chat_log"`

	AskRateLimit string `envconfig:"Ask_Rate_Limit" default:"20-H"`

	KeeperRole string   `envconfig:"Keeper_Role" default:"keeper" desc:"role required for write tools"`
	KeeperUIDs []string `envconfig:"Keeper_UIDs" desc:"uid list that bypasses role check"`

	// 相似度阈值 建议范围 0.39 - 0.65, 数值越大条件越宽
	VectorThreshold float32 `envconfig:"Vector_Threshold" default:"0.47"`
	// 相似度匹配数量
	VectorLimit int `envconfig:"Vector_Limit" default:"6"`

	// LLM调用循环次数限制，防止无限循环
	MaxLoopIterations int `envconfig:"MAX_LOOP_ITERATIONS" default:"12"`

	// 异步轮次：单轮执行上限、跨会话并发、事件日志保留期
	TurnTimeout       time.Duration `envconfig:"TURN_TIMEOUT" default:"10m"`
	TurnConcurrency   int           `envconfig:"TURN_CONCURRENCY" default:"4"`
	TurnEventRetention time.Duration `envconfig:"TURN_EVENT_RETENTION" default:"168h"`

	// 单次工具结果进入 LLM 上下文前的字符数上限，超出即截断；0 表示不限制
	ToolResultMaxChars int `envconfig:"TOOL_RESULT_MAX_CHARS" default:"20000"`

	// MCP 传输层单次 HTTP 请求（initialize / tools list / call tool）的超时秒数，
	// 兜底防挂起；须宽于工具自身的正常耗时，0 表示不限制
	MCPToolTimeoutSeconds int `envconfig:"MCP_TOOL_TIMEOUT_SECONDS" default:"900" desc:"MCP 传输层单次 HTTP 请求超时秒数，0 表示不限制"`

	// Skill 注入：频道默认加载的最近技能数量
	SkillDefaultCount int `envconfig:"SKILL_DEFAULT_COUNT" default:"5" desc:"频道默认加载的最近技能数量"`

	// Memory tier decay configuration
	MemoryLongTermThreshold  float64 `envconfig:"MEMORY_LONG_TERM_THRESHOLD" default:"0.8"`
	MemoryShortTermThreshold float64 `envconfig:"MEMORY_SHORT_TERM_THRESHOLD" default:"0.6"`
	MemoryReinforceFactor    float64 `envconfig:"MEMORY_REINFORCE_FACTOR" default:"0.3"`
	MemoryForgetThreshold    float64 `envconfig:"MEMORY_FORGET_THRESHOLD" default:"0.05"`
	MemoryPromoteW2S         int     `envconfig:"MEMORY_PROMOTE_W2S" default:"3"`
	MemoryPromoteS2L         int     `envconfig:"MEMORY_PROMOTE_S2L" default:"10"`

	// 备用模型候选槽位，编号从 1 连续。
	// 必须声明在所有 Provider 字段之前：envconfig 按字段声明顺序处理，遇到第一个
	// 缺失的 required 字段即返回，其后的字段不再被赋值。Provider.Model 带 required，
	// 槽位若在其后，缺少 MORIGN_EMBEDDING_MODEL 的部署会连候选链一起被清零。
	Fallback1 FallbackSlot `envconfig:"FALLBACK_1"`
	Fallback2 FallbackSlot `envconfig:"FALLBACK_2"`
	Fallback3 FallbackSlot `envconfig:"FALLBACK_3"`

	// 候选链的重试与冷却参数
	FallbackMaxRetries           int     `envconfig:"FALLBACK_MAX_RETRIES" default:"2" desc:"单个候选的重试次数"`
	FallbackBackoffBaseMS        int     `envconfig:"FALLBACK_BACKOFF_BASE_MS" default:"500" desc:"退避基数（毫秒）"`
	FallbackBackoffFactor        float64 `envconfig:"FALLBACK_BACKOFF_FACTOR" default:"2" desc:"退避倍数"`
	FallbackBackoffMaxMS         int     `envconfig:"FALLBACK_BACKOFF_MAX_MS" default:"5000" desc:"单次退避上限（毫秒）"`
	FallbackCooldownSeconds      int     `envconfig:"FALLBACK_COOLDOWN_SECONDS" default:"60" desc:"主模型短冷却（秒）"`
	FallbackQuotaCooldownSeconds int     `envconfig:"FALLBACK_QUOTA_COOLDOWN_SECONDS" default:"600" desc:"额度耗尽长冷却（秒）"`
	FallbackChainCooldownSeconds int     `envconfig:"FALLBACK_CHAIN_COOLDOWN_SECONDS" default:"5" desc:"候选链耗尽短冷却（秒）"`

	Embedding Provider
	Interact  Provider
	Summarize Provider
	Rerank    Provider

	// 是否启用 LLM 重排（默认关闭，验证效果后开启）
	RerankEnabled bool `envconfig:"RERANK_ENABLED" default:"false"`
	// 重排宽召回候选数量
	RerankRecallLimit int `envconfig:"RERANK_RECALL_LIMIT" default:"15"`
	// 重排结果缓存 TTL（秒）
	RerankCacheTTL int `envconfig:"RERANK_CACHE_TTL" default:"300"`

	// 服务端默认语言（BCP47 tag）。无浏览器语言上下文的路径（worker、频道）
	// 与请求语言不在支持列表时，文案与标题落这个语言。
	I18nDefaultLang string `envconfig:"I18N_DEFAULT_LANG" default:"zh-Hans" desc:"service default language, BCP47 tag"`
}

type Provider struct {
	APIKey string `envconfig:"Api_Key" `
	URL    string `envconfig:"url" `
	Model  string `envconfig:"MODEL" required:"true"`
	Type   string `envconfig:"type" default:"openai" desc:"provider type: openai, anthropic, openrouter, ollama"`
	Debug  bool   `envconfig:"debug" desc:"enable debug mode for this provider"`
	LogDir string `envconfig:"log_dir" desc:"directory to log LLM interactions, files named by date (jsonl format)"`

	Temperature    float64 `envconfig:"temperature"`
	TimeoutSeconds int     `envconfig:"timeout"`
}

// FallbackSlot 备用模型候选槽位，字段语义与 Provider 一致，但不做必填校验：
// 缺槽即视为未配置，而非加载失败。
//
// 内层字段一律不写 envconfig tag：键名由字段名派生（MORIGN_FALLBACK_<N>_MODEL /
// _URL / _APIKEY / _TYPE…），且没有 tag 就没有 envconfig 的裸名回退，多个槽位因此
// 不会读到同一个裸变量。注意 APIKEY 与主模型的 API_KEY 拼写不同。
type FallbackSlot struct {
	APIKey string
	URL    string
	Model  string
	Type   string `default:"openai" desc:"provider type: openai, anthropic, openrouter, ollama"`
	Debug  bool
	LogDir string

	Temperature    float64
	TimeoutSeconds int
}

// Configured 槽位是否已配置：模型名非空，且 URL 或 APIKey 至少一个非空。
// 半配置槽位视为未配置。
func (s FallbackSlot) Configured() bool {
	return s.Model != "" && (s.URL != "" || s.APIKey != "")
}

// AsProvider 转为等价的 Provider 配置。两者字段同名同序，转换在编译期保证一致。
func (s FallbackSlot) AsProvider() Provider {
	return Provider(s)
}

// FallbackSlots 按编号顺序返回全部备用槽位
func (c *Config) FallbackSlots() []FallbackSlot {
	return []FallbackSlot{c.Fallback1, c.Fallback2, c.Fallback3}
}

// FallbackCandidates 返回生效的备用候选链：按编号从 1 起取已配置的前缀，
// 某一级未配置完整则该级及其后一律不生效。无备用候选时返回空切片。
func (c *Config) FallbackCandidates() []FallbackSlot {
	slots := c.FallbackSlots()
	candidates := make([]FallbackSlot, 0, len(slots))
	for _, s := range slots {
		if !s.Configured() {
			break
		}
		candidates = append(candidates, s)
	}
	return candidates
}

func (c *Config) GetOAuthName() string {
	if len(c.OAuthName) > 0 {
		return c.OAuthName
	}
	return "oauth"
}

var (
	// Current 当前配置
	Current = new(Config)
)

func init() {
	if err := envconfig.Process(Name, Current); err != nil {
		log.Printf("envconfig process fail: %s", err)
	}

	Current.Name = Name
	Current.Version = version
}

// Usage 打印配置帮助
func Usage() error {
	log.Printf("ver: %s", Current.Version)
	return envconfig.Usage(Current.Name, Current)
}

// AllowAllOrigins ...
func AllowAllOrigins() bool {
	return 0 == len(Current.AllowOrigins) ||
		1 == len(Current.AllowOrigins) && Current.AllowOrigins[0] == "*"
}
