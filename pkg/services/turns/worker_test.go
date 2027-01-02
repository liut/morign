package turns

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cupogo/andvari/models/oid"

	"github.com/liut/morign/pkg/models/convo"
)

type fakeStore struct {
	mu        sync.Mutex
	queue     []*convo.ChatTurn
	claimed   int
	events    map[string][]convo.TurnEventBasic
	statuses  map[string]convo.TurnStatus
	results   map[string]string
	appendErr error
	appendRun func(n int) error
}

func newFakeStore(turns ...*convo.ChatTurn) *fakeStore {
	return &fakeStore{
		queue:    turns,
		events:   make(map[string][]convo.TurnEventBasic),
		statuses: make(map[string]convo.TurnStatus),
		results:  make(map[string]string),
	}
}

func makeTurn(session int64) *convo.ChatTurn {
	t := convo.NewChatTurnWithBasic(convo.ChatTurnBasic{
		SessionID:      oid.OID(session),
		IdempotencyKey: oid.OID(session).String() + "-k",
	})
	t.Status = convo.TurnStatusQueued
	return t
}

func (f *fakeStore) ClaimNextTurn(_ context.Context) (*convo.ChatTurn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queue) == 0 {
		return nil, ErrNoWork
	}
	t := f.queue[0]
	f.queue = f.queue[1:]
	f.claimed++
	return t, nil
}

func (f *fakeStore) UpdateTurnStatus(_ context.Context, id string, status convo.TurnStatus, result string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses[id] = status
	f.results[id] = result
	return nil
}

func (f *fakeStore) AppendTurnEvents(_ context.Context, events []convo.TurnEventBasic) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.appendErr != nil {
		return f.appendErr
	}
	if f.appendRun != nil {
		if err := f.appendRun(len(events)); err != nil {
			return err
		}
	}
	id := events[0].TurnID.String()
	f.events[id] = append(f.events[id], events...)
	return nil
}

func (f *fakeStore) got(id string) []convo.TurnEventBasic {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.events[id]
}

// fakeHandler 可编排：发事件、观察 ctx、控制返回。
type fakeHandler struct {
	fn func(ctx context.Context, emit EmitFunc) (string, bool, error)
}

func (h fakeHandler) Execute(ctx context.Context, _ *convo.ChatTurn, emit EmitFunc) (string, bool, error) {
	return h.fn(ctx, emit)
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newTestWorker(sto *fakeStore, h Handler, opts Options) *Worker {
	if opts.PollInterval == 0 {
		opts.PollInterval = 10 * time.Millisecond
	}
	return New(sto, nil, h, opts)
}

func TestWorkerRunEmitOrder(t *testing.T) {
	turn := makeTurn(1)
	sto := newFakeStore(turn)
	h := fakeHandler{fn: func(_ context.Context, emit EmitFunc) (string, bool, error) {
		emit(&convo.ChatMessage{Delta: "a"})
		emit(&convo.ChatMessage{Delta: "b"})
		emit(&convo.ChatMessage{Delta: "c"})
		return "abc", false, nil
	}}
	w := newTestWorker(sto, h, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	waitUntil(t, func() bool {
		sto.mu.Lock()
		defer sto.mu.Unlock()
		return sto.statuses[turn.StringID()] == convo.TurnStatusSucceeded
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("轮次以错误收口: %v", err)
	}
	w.Wait()

	events := sto.got(turn.StringID())
	if len(events) != 3 {
		t.Fatalf("events = %d, want 3", len(events))
	}
	for i, ev := range events {
		if ev.Seq != i+1 {
			t.Fatalf("event %d seq = %d", i, ev.Seq)
		}
	}
	if got := sto.results[turn.StringID()]; got != "abc" {
		t.Fatalf("result = %q", got)
	}
}

func TestWorkerCancelRunning(t *testing.T) {
	turn := makeTurn(2)
	sto := newFakeStore(turn)
	entered := make(chan struct{})
	h := fakeHandler{fn: func(ctx context.Context, _ EmitFunc) (string, bool, error) {
		close(entered)
		<-ctx.Done()
		return "", false, ctx.Err()
	}}
	w := newTestWorker(sto, h, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	<-entered
	if !w.Cancel(turn.StringID()) {
		t.Fatal("cancel should hit running turn")
	}
	waitUntil(t, func() bool {
		sto.mu.Lock()
		defer sto.mu.Unlock()
		return sto.statuses[turn.StringID()] == convo.TurnStatusCancelled
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("轮次以错误收口: %v", err)
	}
	w.Wait()
}

func TestWorkerCancelWithToolRanInterrupted(t *testing.T) {
	turn := makeTurn(3)
	sto := newFakeStore(turn)
	entered := make(chan struct{})
	h := fakeHandler{fn: func(ctx context.Context, _ EmitFunc) (string, bool, error) {
		close(entered)
		<-ctx.Done()
		return "", true, ctx.Err() // 已发生工具调用
	}}
	w := newTestWorker(sto, h, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	<-entered
	w.Cancel(turn.StringID())
	waitUntil(t, func() bool {
		sto.mu.Lock()
		defer sto.mu.Unlock()
		return sto.statuses[turn.StringID()] == convo.TurnStatusInterrupted
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("轮次以错误收口: %v", err)
	}
	w.Wait()
}

func TestWorkerTimeoutFailed(t *testing.T) {
	turn := makeTurn(4)
	sto := newFakeStore(turn)
	h := fakeHandler{fn: func(ctx context.Context, _ EmitFunc) (string, bool, error) {
		<-ctx.Done()
		return "", false, ctx.Err()
	}}
	w := newTestWorker(sto, h, Options{Timeout: 50 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	waitUntil(t, func() bool {
		sto.mu.Lock()
		defer sto.mu.Unlock()
		return sto.statuses[turn.StringID()] == convo.TurnStatusFailed
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("轮次以错误收口: %v", err)
	}
	w.Wait()
}

func TestWorkerSinkWriteFailureInterrupted(t *testing.T) {
	turn := makeTurn(5)
	sto := newFakeStore(turn)
	sto.appendErr = errors.New("pg down")
	h := fakeHandler{fn: func(ctx context.Context, emit EmitFunc) (string, bool, error) {
		emit(&convo.ChatMessage{Delta: "x"})
		<-ctx.Done() // sink 失败会借用取消通道结束执行
		return "", true, ctx.Err()
	}}
	w := newTestWorker(sto, h, Options{Timeout: 5 * time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	waitUntil(t, func() bool {
		sto.mu.Lock()
		defer sto.mu.Unlock()
		return sto.statuses[turn.StringID()] == convo.TurnStatusInterrupted
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("轮次以错误收口: %v", err)
	}
	w.Wait()
}

func TestWorkerHubStreamAndClose(t *testing.T) {
	turn := makeTurn(6)
	sto := newFakeStore(turn)
	entered := make(chan struct{})
	release := make(chan struct{})
	h := fakeHandler{fn: func(_ context.Context, emit EmitFunc) (string, bool, error) {
		emit(&convo.ChatMessage{Delta: "one"})
		close(entered)
		<-release
		emit(&convo.ChatMessage{Delta: "two"})
		return "onetwo", false, nil
	}}
	w := newTestWorker(sto, h, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	<-entered

	ch, unsub := w.Subscribe(turn.StringID())
	defer unsub()
	emit2 := func() { close(release) }
	go emit2()

	// 先订后读语义的最小面：订阅后发布的事件必须可达。
	select {
	case ev := <-ch:
		if ev.Data == nil || ev.Data.Delta != "two" {
			t.Fatalf("event data = %+v", ev.Data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscriber missed published event")
	}

	waitUntil(t, func() bool {
		sto.mu.Lock()
		defer sto.mu.Unlock()
		return sto.statuses[turn.StringID()] == convo.TurnStatusSucceeded
	})
	// 终态后订阅通道关闭。
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("channel should be closed after terminal")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("channel not closed after terminal")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("轮次以错误收口: %v", err)
	}
	w.Wait()
}
