package turns

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/cupogo/andvari/models/oid"

	"github.com/liut/morign/pkg/models/convo"
)

// TurnStore 是 worker 所需的轮次存储面。
type TurnStore interface {
	ClaimNextTurn(ctx context.Context) (*convo.ChatTurn, error)
	UpdateTurnStatus(ctx context.Context, id string, status convo.TurnStatus, result string) error
	AppendTurnEvents(ctx context.Context, events []convo.TurnEventBasic) error
}

// Reclaimer 处理上一进程遗留的非终态轮次。
type Reclaimer interface {
	ReclaimInterruptedTurns(ctx context.Context) (int, error)
}

// EmitFunc 投递一条事件报文，序号由 worker 分配。
type EmitFunc func(cm *convo.ChatMessage)

// Handler 执行一轮聊天的全部业务：组装上下文、跑 agent loop、
// 把事件（含收口的 done）经 emit 投递。返回值供 worker 写终态。
type Handler interface {
	Execute(ctx context.Context, turn *convo.ChatTurn, emit EmitFunc) (answer string, toolRan bool, err error)
}

// Options worker 参数。
type Options struct {
	Timeout       time.Duration // 单轮执行上限（R16）
	PollInterval  time.Duration // 无可领取时的轮询间隔
	MaxConcurrent int           // 跨会话并发上限
	Logger        *slog.Logger
}

// Worker 领取 queued 轮次并执行，事件双写 hub 与日志。
type Worker struct {
	sto       TurnStore
	rec       Reclaimer
	h         Handler
	opts      Options
	hub       *hub
	creg      *registry
	log       *slog.Logger
	sem       chan struct{}
	wg        sync.WaitGroup
	bootstrap context.Context
}

func New(sto TurnStore, rec Reclaimer, h Handler, opts Options) *Worker {
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Minute
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 300 * time.Millisecond
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 4
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Worker{
		sto: sto, rec: rec, h: h, opts: opts,
		hub: newHub(), creg: newRegistry(), log: opts.Logger,
		sem: make(chan struct{}, opts.MaxConcurrent),
	}
}

// Subscribe 挂到某轮次的实时事件流上，cancel 注销。
func (w *Worker) Subscribe(turnID string) (<-chan Event, func()) {
	return w.hub.subscribe(turnID)
}

// Cancel 停止未结束的轮次；queued 轮次不经此处（由存储层条件更新收口）。
func (w *Worker) Cancel(turnID string) bool {
	return w.creg.cancel(turnID)
}

// Run 主循环：崩溃恢复一次，然后持续领取。ctx 结束即停止接新任务；
// Wait 等待执行中的轮次全部结束。
func (w *Worker) Run(ctx context.Context) error {
	w.bootstrap = ctx
	if w.rec != nil {
		if n, err := w.rec.ReclaimInterruptedTurns(ctx); err != nil {
			w.log.Warn("turn worker: reclaim failed", "err", err)
		} else if n > 0 {
			w.log.Info("turn worker: reclaimed turns", "n", n)
		}
	}
	ticker := time.NewTicker(w.opts.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if len(w.sem) == cap(w.sem) {
			continue
		}
		w.sem <- struct{}{}
		turn, err := w.sto.ClaimNextTurn(ctx)
		if err != nil {
			<-w.sem
			if !errors.Is(err, ErrNoWork) && ctx.Err() == nil {
				w.log.Warn("turn worker: claim failed", "err", err)
			}
			continue
		}
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			defer func() { <-w.sem }()
			w.runTurn(turn)
		}()
	}
}

// Wait 等未结束的轮次全部收口（Run 返回后调用）。
func (w *Worker) Wait() { w.wg.Wait() }

var ErrNoWork = errors.New("turns: no work")

func (w *Worker) runTurn(turn *convo.ChatTurn) {
	turnID := turn.StringID()
	w.log.Info("turn worker: run begin", "turn", turnID, "session", turn.SessionID.String())

	cctx, cancel := context.WithTimeout(context.WithoutCancel(w.bootstrap), w.opts.Timeout)
	h := w.creg.put(turnID, cancel)
	defer func() {
		w.creg.remove(turnID, h)
		cancel()
		w.hub.closeTurn(turnID)
	}()

	sinkFailed := func() {
		// sink 写失败借用取消通道；分类时以 userCancelled 区分真实取消。
		h.cancel()
	}
	snk := newSink(w.sto, turnID, sinkFailed)
	snk.start()

	var seq int
	var seqMu sync.Mutex
	emit := func(cm *convo.ChatMessage) {
		seqMu.Lock()
		seq++
		n := seq
		seqMu.Unlock()
		snk.add(n, cm)
		w.hub.publish(turnID, Event{Seq: n, Data: cm})
	}

	answer, toolRan, runErr := w.h.Execute(cctx, turn, emit)
	snk.flushSync()

	status, result := classify(cctx, h.userCancelled.Load(), toolRan, runErr, snk.err(), answer)
	uctx, ucancel := context.WithTimeout(context.WithoutCancel(cctx), 10*time.Second)
	defer ucancel()
	if err := w.sto.UpdateTurnStatus(uctx, turnID, status, result); err != nil {
		w.log.Warn("turn worker: update status failed", "turn", turnID, "status", status.String(), "err", err)
	}
	w.log.Info("turn worker: run end", "turn", turnID, "status", status.String())
}

// classify 执行结果到轮次终态的分类。判定顺序即优先级：
// 事件日志写坏 > 用户取消 > 执行上下文终结（超时按失败）> 运行错误。
func classify(runCtx context.Context, userCancelled, toolRan bool, runErr, sinkErr error, answer string) (convo.TurnStatus, string) {
	switch {
	case sinkErr != nil:
		// 日志出现缺口，本轮流不可回放完整：按中断收口，原始记录仍在。
		return convo.TurnStatusInterrupted, sinkErr.Error()
	case runErr == nil:
		return convo.TurnStatusSucceeded, answer
	case userCancelled || errors.Is(runCtx.Err(), context.Canceled):
		if toolRan {
			return convo.TurnStatusInterrupted, "" // 副作用可能已发生
		}
		return convo.TurnStatusCancelled, ""
	case runCtx.Err() != nil:
		return convo.TurnStatusFailed, runCtx.Err().Error() // 超时
	default:
		return convo.TurnStatusFailed, runErr.Error()
	}
}

func oidCast(s string) oid.OID { return oid.Cast(s) }
