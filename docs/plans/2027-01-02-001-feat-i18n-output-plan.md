# 多语言输出（i18n output）实施计划

日期：2027-01-02
状态：已完成（feat/i18n-output，2027-01-02 实施+评审收官）
参考：`hyyl.xyz/cupola/celeste/pkg/services/stores/errors.go` 与 `celeste/pkg/models/td/i18n.go`（catalog.Builder 直登记模式，本计划采用）、`aurora/pkg/services/i18n`（ctx 传递与 Cataloger 先例）、Calisyn `src/store/modules/app`（前端 7 locale）

## 背景与决策

morrigan 用户可见文本分两类，两条线分别处理：

1. **确定性文案**（LLM 失败类别码文案、少量校验文案）→ 内置字典翻译。
2. **LLM 生成内容**（回答语言、会话标题语言）→ 提示词注入，零翻译成本。

已定方向（评审通过项）：

- **用 `golang.org/x/text` 的 `language` + `message`/`catalog`（Builder 直登记模式，celeste 先例）**，go.mod 已锁 v0.35.0，实测结论见下；不用 gotext codegen，`catalog_gen.go` 类文件不存在。
- **不改数据表、不改 wire 请求契约、前端 Calisyn 零改动**。
- 语言来源以浏览器 `Accept-Language` 为准（`?lang`/cookie 覆盖通道保留，属 `GetTag` 既有形状）；异步 worker 无请求头，吃服务端默认值。
- 语言范围：字典 **en / zh-Hans / zh-Hant** 三种，其余 tag 由 matcher 就近归一；提示词注入语言同样取匹配结果。

## x/text v0.35.0 实测结论（scratch 探针，2027-01-02）

1. `message.DefaultCatalog.Languages()` 返回**空切片且不 panic**，`NewMatcher(nil)` 同样不 panic（匹配返回 `und`/conf=No）。即现状是静默退化为英文源串，不是崩溃；替换 matcher 数据源属安全修复。
2. `ParseAcceptLanguage` 处理带 q 值多语言头正确（签名为 `(tags, q, err)` 三返回值）；空 header 返回空切片、err=nil。`MatchStrings` 接受原始 header 字符串（内部解析），现有 `GetTag(r)` 的调用形状不用变。
3. CLDR 归一开箱即用：`zh → Hans-CN`（Parent=zh）；`zh-TW / zh-HK → Parent=zh-Hant`；`zh-Hant-HK → zh-Hant`；`zh-Hans-SG → conf=High 命中 zh-Hans`。
4. **坑一：matcher 返回值带区域扩展**——`Match(zh-TW)` 返回 `zh-Hant-u-rg-twzzzz`，`tag == language.TraditionalChinese` 为 **false**，aurora `GetCode` 的 tag 等值写法不照抄。**但此坑仅限自行等值比较**：该扩展 tag 直接喂 `message.NewPrinter`，catalog 内部走标签链解析，正确命中 zh-Hant 译文（实测）。
5. **坑二：`Printer.Sprint` 不做 catalog 查找**（设计如此，等同本地化数字格式的 fmt.Sprint），**只有 `Sprintf(key, args...)` 走查找**——celeste 全部用 Sprintf 正是这个原因。首测误用 Sprint 曾得出「v0.35.0 查找失效」的错误结论，v0.14/0.35/0.42 三版本行为一致。代码只用 Sprintf，单测锁死。
6. **坑三：缺语言列 = 无声漏源串**。builder 只登记 zh-Hans 列时，zh-Hant printer 返回 key 本身（`Fallback(en)` 救不了「fallback 语言也没登记」）。celeste 每键连英文列一起显式登记就是这个原因。防御见设计 C：单一数据源 `[3]string` 结构 + init 循环登记三列 + 测试逐键×逐语言断言解析成功。
7. v0.35.0 已无 `display` 包、无 `Tag.DisplayName`、无 `Canonicalize/MustCanonicalize`。提示词需要的语言名自带 3 行小表。
8. `catalog.NewBuilder(catalog.Fallback(...))` 接受选项；`SetString` 的模板串（`"retry in %d s"`）带格式化参数穿 catalog 正常（实测 `5 秒后重试`）。
9. 行为备忘：匹配无视 q 权重，所有候选同等参与（`fr;q=0.9,en;q=0.1` 命中 en）。对三语言字典无影响；纯 `de-DE,de` 头经 `MatchStrings` 尾参兜底落 zh-Hans。

## 现状锚点

- `pkg/web/i18n/locales.go`：已有 `GetTag(r)`（param>cookie>Accept-Language，兜底 zh-Hans），但 matcher 建自空 catalog（上述死依赖），`GetPrinter` 因此从未真正翻译过任何东西。
- `pkg/web/api/llm_error_text.go:16` `llmErrorTexts`：`map[码]string` 硬编码中文，13 行；消费点共 6 处，横跨流式/非流式/频道三条路径：
  - `convo_basic.go:85,91,101`（Notice 降级说明、ChatError 构造）
  - `api.go:391`（HTTP 失败信封）
  - `handle_platform.go:398,405`（频道侧文案）
- `pkg/services/agent/prompt.go` `SystemPromptParts.SessionConstants`：会话生命周期内恒定的尾部块，语言指令放这里，不破坏共享前缀缓存。
- 标题生成 `stores.GetHistorySummary`：两个调用点 `turn_core.go:183`（流式+async worker 共用内核）、`handle_convo.go:366`（非流式）。模板 `TitleTpl` 无输出语言指令，标题语言随机。

## 设计

### A. i18n 包迁址并改造（`pkg/web/i18n` → `pkg/services/i18n`）

- **包整体移到 `pkg/services/i18n`**（git mv，同 aurora 布局）。理由：本方案的语言消费方 `agent`（prompt 注入）与 `stores`（标题生成）都在 services 侧，需要 `CodeFromContext`；i18n 留在 `pkg/web` 会制造 services→web 的反向依赖。包自身依赖只有 x/text + net/http 解析，无 services 内部依赖，可独立测试，符合服务包布局两个条件。
- 现仅 `pkg/web/resp/resp.go` 一个 importer，改 import 路径即可；`GetTag` 收 `*http.Request` 的形状保留（aurora 同款，不构成问题）。
- 删除 `init()` 里对空 `message.DefaultCatalog.Languages()` 的 matcher 依赖（死代码），改为显式列表 `supported = []language.Tag{en, zh-Hans, zh-Hant}`（下标即语言码：0=en、1=chs、2=cht）。
- `GetTag` 对外形状保留（param > cookie > Accept-Language，尾参兜底 zh-Hans），内部走 `m.Match(...)` 同时拿 Tag 与 **idx**。
- 字典 catalog：`var dict = catalog.NewBuilder(catalog.Fallback(language.English))`，init 里按设计 C 的表循环 `SetString` 登记三列（celeste 模式，无 codegen）。**三个 printer 预构建为包级变量**（每语言码一个 `message.NewPrinter(tag, message.Catalog(dict))`），零每请求分配。
- 新增 `context.go`：`ContextWithCode(ctx, code)` / `CodeFromContext(ctx) (string, bool)`——ctx 传语言码不传 Tag（绕开坑一的等值陷阱；printer 查找虽不受扩展 tag 影响，但语言名表与默认值判断都要一个稳定 key）。
- `locales.go` 里的校验文案（`Field.GetMessage`、`GetDecodeValueError`，3 条，现输出英文源串）并入同一字典与 printer，签名收语言码。

### B. 请求入口 → ctx

- `pkg/web/api/api.go` 挂一个极薄 middleware（与 `OAuthTokenMiddleware` 并列 `r.Use`）：解析一次 `Accept-Language` 写入 ctx（语言码）。API 组内全部下游（`consumeTurn` 内核、prompt 组装、标题生成）从 ctx 取语言码，不逐处传 `r`。

### C. 确定性文案字典化

- `llmErrorTexts` 改为 `map[码][3]string`（下标对齐 supported 列表）：现有中文值归入 chs 列，补 en、cht 两列。表留在 `web/api`（类别码来自 `llm`/`agent`），init 循环经 i18n 导出的 `Register(key string, texts [3]string)` 登记三列进 dict（catalog key 用类别码字符串，机器串即可，不必是英文句）；依赖方向 web→services，合规。
- `llmErrorText(code string, lang string)` / `llmErrorTextOf(err error, lang string)`：`printers[lang].Sprintf(code)`。lang 空串（ctx 无值，即 worker/后台路径）取服务端默认（env `I18N_DEFAULT_LANG`，兜底 zh-Hans——站点主语言不变，现有中文用户零感知）。

- 六个消费点全部改从 ctx 取语言码。**同表三线**：流式（`consumeTurn` 错误帧）、非流式（`convo_basic` 构造 ChatError）、频道（`handle_platform` 无请求头 → 天然落默认值）。一次改完，验收三线各验一条。

### D. LLM 输出语言注入

- **回答**：prompt 组装处从 ctx 取语言码，非 en 时向 `SessionConstants` 追加一行 `Respond in <语言名> regardless of the language of the question.`。语言名表 3 行（English / Simplified Chinese / Traditional Chinese）——v0.35.0 无 DisplayName 可用（实测 7），此表不可避。语言在会话内恒定，放 `SessionConstants` 尾部不破坏前缀缓存（`prompt_test.go` 前缀稳定性测试加断言）。
- **标题**：`GetHistorySummary(ctx, ...)` 内从 ctx 取语言码，非默认语言时在模板后追加输出语言指令（`TitleTpl` 本体与 preset 覆盖机制不动）；`KeywordTpl` 同理一处。
- 已知退化（本期接受）：浏览器头不含英/中文时落兜底 zh-Hans（如纯 `fr` 头）；Calisyn es/ko/ru/vi 用户的回答语言以浏览器头为准，而非前端应用内选择——不改契约的必然结果，前端零改动的代价写在这里备查。

### E. 配置

- `pkg/settings` 增加默认语言项（env `I18N_DEFAULT_LANG`，默认 `zh-Hans`）。字典某语言列缺失 → 回落默认列，再回落 en。

## 测试

- i18n 包单测：`zh-CN→chs`、`zh-TW/zh-HK/zh-Hant-HK→cht`、`zh→chs`、`zh-Hans-SG→chs`、`en-US→en`、纯 `de`→兜底 chs；断言走语言码，**不断言 Tag 等值**（实测坑一的回归网）。
- **字典完备性测试（坑三的网）**：遍历 `llmErrorTexts` 全部键 × 三个 printer，断言各自解析出的文案不等于键本身——漏登记任何一格直接红。
- `llm_error_text_test.go` 扩：同一码在三种语言码下的取串断言 + 空 lang 走默认值；取串只用 `Sprintf` 路径（坑二）。
- `prompt_dump_test.go` 扩：ctx 带/不带语言码两次组装，断言语言指令只出现在 `SessionConstants` 尾部、前缀块字节不变。
- 运行时验证（非纯 mock）：起本地服务，`Accept-Language: en` 与 `zh-CN` 各发一条请求，比对非流式失败信封与 legacy SSE 错误帧的文案语言；turn-async 错误帧验证落默认中文；频道线由单测覆盖。

## 不做清单

- ChatTurn/请求结构任何字段改动（含 jsonb 快照加 Lang 字段——async worker 语言覆盖留待确有需求再议）。
- 前端 Calisyn 改动；`docs/*.yaml` 契约改动；数据库迁移；`make codegen` 不涉及。
- 回答正文的后置翻译（不做，靠提示注入）。

## 风险

- 错误文案表改动触碰刚定型的失败反馈语义（`docs/solutions/` 两篇复盘）：只改取串函数，不动分流码与帧结构。
- `SessionConstants` 追加块若误入 `Base`，会打断 provider 端前缀缓存——测试锁死位置。
- matcher 归一行为全部以实测为准写入单测（zh 无地区落 Hans-CN、q 权重不参与、matcher 输出 tag 不可自行等值比较），不靠记忆。
- catalog 查找路径有两个静默失败面（Sprint 误用、缺语言列漏源串），分别由「只用 Sprintf」的用法约定 + 字典完备性测试兜住。
