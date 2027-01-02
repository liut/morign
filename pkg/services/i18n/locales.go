// Package i18n 提供请求语言解析与确定性文案的字典渲染。
//
// 语言来源优先级：?lang 参数 > lang cookie > Accept-Language 头 > 服务端默认
// （settings: I18N_DEFAULT_LANG）。浏览器 tag 经 x/text matcher 归一到三种
// 语言码之一：en / chs / cht。
//
// 文案登记走 catalog.Builder（无 gotext codegen），取串只走 Printer.Sprintf
// ——Sprint 设计上不做 catalog 查找，误用会把 key 原样输出。
package i18n

import (
	"net/http"

	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"golang.org/x/text/message/catalog"
)

// 字典语言码，与 supported 列表下标一一对应。
const (
	CodeEn  = "en"
	CodeChs = "chs"
	CodeCht = "cht"
)

var (
	supported = []language.Tag{language.English, language.SimplifiedChinese, language.TraditionalChinese}
	codes     = []string{CodeEn, CodeChs, CodeCht}
	matcher   = language.NewMatcher(supported)

	dict = catalog.NewBuilder(catalog.Fallback(language.English))

	// printers 按语言码预构建；Builder 可变，登记先后不影响已持有的引用。
	printers map[string]*message.Printer
	// tagsByCode 的取值须是 BCP47 tag 串：语言码 "chs" 无法被
	// MatchStrings 解析，会退化为 und 使无候选请求落到 supported 首位 en。
	tagsByCode  = map[string]string{CodeEn: "en", CodeChs: "zh-Hans", CodeCht: "zh-Hant"}
	promptNames = map[string]string{
		CodeEn:  "English",
		CodeChs: "Simplified Chinese",
		CodeCht: "Traditional Chinese",
	}

	defaultCode = CodeChs
)

func init() {
	printers = make(map[string]*message.Printer, len(supported))
	for i, tag := range supported {
		printers[codes[i]] = message.NewPrinter(tag, message.Catalog(dict))
	}

	Register("Error:Field validation for '%s' failed ",
		[3]string{"Error:Field validation for '%s' failed ", "字段 '%s' 校验失败 ", "欄位 '%s' 校驗失敗 "})
	Register("Error: can not decode '%s' with %s",
		[3]string{"Error: can not decode '%s' with %s", "'%s' 无法按 %s 解码", "'%s' 無法按 %s 解碼"})
}

// SetDefaultLang 设置服务端默认语言（BCP47 tag 串，经 matcher 归一）。
// 启动装配时由 main 调用；解析失败保持现值。
func SetDefaultLang(tag string) {
	if t, err := language.Parse(tag); err == nil {
		defaultCode = codeOf(t)
	}
}

// DefaultCode 返回当前服务端默认语言码。
func DefaultCode() string { return defaultCode }

// GetTag 解析请求语言：?lang > cookie lang > Accept-Language > 服务端默认。
// 语言参数只取 URL query 与 cookie，不走 FormValue——后者对 form 编码的
// POST 会消耗 body，本函数可能在 middleware（每请求）里被调用。
func GetTag(r *http.Request) language.Tag {
	tag, _ := language.MatchStrings(matcher, langParam(r), r.Header.Get("Accept-Language"), tagsByCode[defaultCode])
	return tag
}

func langParam(r *http.Request) string {
	if s := r.URL.Query().Get("lang"); s != "" {
		return s
	}
	if c, err := r.Cookie("lang"); err == nil {
		return c.String()
	}
	return ""
}

// Lookup 返回请求归一后的字典语言码。
func Lookup(r *http.Request) string { return codeOf(GetTag(r)) }

// codeOf 经 matcher 归一到 supported 下标。匹配结果 tag 带区域扩展
// （如 zh-Hant-u-rg-twzzzz），只可取 idx 等值，不可与列表 tag 直接 ==。
func codeOf(t language.Tag) string {
	_, idx, _ := matcher.Match(t)
	return codes[idx]
}

// Register 登记一条文案的三语列，列序与 supported（en/chs/cht）对齐。
func Register(key string, texts [3]string) {
	for i, tag := range supported {
		_ = dict.SetString(tag, key, texts[i])
	}
}

// TextWith 按语言码取串并格式化；code 空串或未知码走服务端默认。
func TextWith(code, key string, args ...any) string {
	p, ok := printers[code]
	if !ok {
		p = printers[defaultCode]
	}
	return p.Sprintf(key, args...)
}

// Text 按服务端默认语言取串，供无请求上下文路径（worker、频道、后台）使用。
func Text(key string, args ...any) string { return TextWith("", key, args...) }

// PromptName 返回语言码对应的提示词语言名。
func PromptName(code string) string {
	if code == "" {
		code = defaultCode
	}
	return promptNames[code]
}

// Field field validate failed
type Field string

// Field name
func (f Field) Field() string {
	return string(f)
}

func (f Field) GetMessage(r *http.Request) string {
	return TextWith(Lookup(r), "Error:Field validation for '%s' failed ", string(f))
}

// FieldError ...
type FieldError interface {
	Field() string
}

func GetDecodeValueError(r *http.Request, value, codec string) string {
	return TextWith(Lookup(r), "Error: can not decode '%s' with %s", value, codec)
}

type StringError string

func (se StringError) GetMessage(r *http.Request) string {
	return TextWith(Lookup(r), string(se))
}
