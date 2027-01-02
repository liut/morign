package i18n

import "context"

type ctxKey int

const codeKey ctxKey = iota

// ContextWithCode 把归一语言码写入 ctx，入口 middleware 调用一次。
func ContextWithCode(ctx context.Context, code string) context.Context {
	return context.WithValue(ctx, codeKey, code)
}

// CodeFromContext 读取 ctx 中的语言码；无值时 ok=false（调用方走默认）。
func CodeFromContext(ctx context.Context) (code string, ok bool) {
	code, ok = ctx.Value(codeKey).(string)
	return
}
