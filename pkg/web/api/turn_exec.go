package api

import (
	"context"
	"errors"
	"time"

	"github.com/cupogo/andvari/models/oid"

	"github.com/liut/morign/pkg/models/convo"
	"github.com/liut/morign/pkg/services/agent"
	"github.com/liut/morign/pkg/services/stores"
	"github.com/liut/morign/pkg/services/turns"
	"github.com/liut/morign/pkg/settings"
)

// turnRunner 把 web/api 的聊天能力适配成 turns.Handler：
// 轮次记录 → 请求重建 → agent loop → 事件经内核投递。
type turnRunner struct {
	a *api
}

// withTurnOwner 重建请求者身份上下文（与频道侧 runMessage 同款）：
// 工具集过滤与 keeper 判定依赖 User，MCP 的 Authorization 头依赖 token，
// 而完整用户（UID/Roles）由 token 缓存经 UserFromContext 惰性还原——
// 所以优先还原 token，拿不到时退化为按轮次归属者注入最小身份。
func withTurnOwner(ctx context.Context, owner oid.OID) context.Context {
	if owner == oid.ZeroID {
		return ctx
	}
	ctx = ContextWithUser(ctx, convo.NewUserWithID(owner))
	if tok, err := stores.LoadTokenWithUser(ctx, owner.String()); err == nil && tok != "" {
		return stores.OAuthContextWithToken(ctx, tok)
	}
	if tok, exp, err := IssueToken(ctx, owner.String()); err == nil && tok != "" {
		ttl := time.Duration(exp) * time.Second
		if ttl <= 0 {
			ttl = stores.TokenExpire
		}
		_ = stores.SaveTokenWithExpiry(ctx, owner.String(), tok, ttl)
		return stores.OAuthContextWithToken(ctx, tok)
	}
	logger().Warn("turn worker: owner token unavailable, identity degraded", "owner", owner.String())
	return ctx
}

// turnStore 桥接 stores 的轮次存储面：stores 领取无活时返回 ErrNotFound，
// turns 契约要求 ErrNoWork。不翻译的话 worker 每轮空转都记一条 Warn。
type convoTurnStore struct {
	sto stores.ConvoStore
}

func (t convoTurnStore) ClaimNextTurn(ctx context.Context) (*convo.ChatTurn, error) {
	return claimOrNoWork(t.sto.ClaimNextTurn(ctx))
}

func claimOrNoWork(turn *convo.ChatTurn, err error) (*convo.ChatTurn, error) {
	if errors.Is(err, stores.ErrNotFound) {
		return nil, turns.ErrNoWork
	}
	return turn, err
}

func (t convoTurnStore) UpdateTurnStatus(ctx context.Context, id string, status convo.TurnStatus, result string) error {
	return t.sto.UpdateTurnStatus(ctx, id, status, result)
}

func (t convoTurnStore) AppendTurnEvents(ctx context.Context, events []convo.TurnEventBasic) error {
	return t.sto.AppendTurnEvents(ctx, events)
}

func (tr *turnRunner) Execute(ctx context.Context, turn *convo.ChatTurn, emit turns.EmitFunc) (answer string, toolRan bool, err error) {
	a := tr.a

	// 身份先于一切：工具集过滤、per-user MCP 鉴权、记录归属都从这里取请求者。
	// 异步轮次的归属者必须非零（提交口强制登录）；为零说明数据异常，身份无从重建，工具面将按无权限降级。
	if turn.OwnerID == oid.ZeroID {
		logger().Warn("turn worker: turn has no owner, identity cannot be rebuilt", "turn", turn.StringID())
	}
	ctx = withTurnOwner(ctx, turn.OwnerID)

	snap := turn.Request
	cs := stores.NewConversation(ctx, turn.SessionID.String())
	param := &ChatRequest{
		Prompt:         snap.Prompt,
		ConversationID: cs.GetID(),
		Regenerate:     snap.Regen,
		Skills:         snap.Skills,
		MCPs:           snap.MCPs,
	}
	ccr := a.prepareChatRequest(ctx, param)
	ccr.turnID = turn.StringID()
	ccr.remoteIP = snap.RemoteIP

	loop := agent.NewAgentLoop(agent.AgentLoopConfig{
		LLM:      a.llm,
		ToolExec: a.toolExec,
		MaxLoop:  settings.Current.MaxLoopIterations,
		Chain:    a.chain,
	})

	ctx = stores.ContextWithTurnID(ctx, turn.StringID())
	ctx = stores.ContextWithConvoID(ctx, cs.GetID())

	logger().Info("turn worker: execute", "turn", turn.StringID(), "csid", cs.GetID(),
		"msgs", len(ccr.messages), "prompt", snap.Prompt)

	out := a.consumeTurn(ctx, loop, ccr, func(cm *ChatMessage) {
		emit(cm)
	})
	return out.answer, out.toolRan, out.runErr
}
