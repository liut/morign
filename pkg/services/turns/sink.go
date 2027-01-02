package turns

import (
	"context"
	"sync"
	"time"

	"github.com/liut/morign/pkg/models/convo"
)

// batchStore 是 sink 所需的最小持久面。
type batchStore interface {
	AppendTurnEvents(ctx context.Context, events []convo.TurnEventBasic) error
}

const (
	flushInterval = 50 * time.Millisecond
	flushMaxSize  = 20
	flushRetries  = 3
)

// sink 把事件按 ~50ms/20 条聚合落库，让流式 UX 不等 PG；
// 终态前必须 flushSync，否则事件流的尾读会永久缺尾。
// 批量写失败重试耗尽后放弃执行（cancelRun）并记录 errOnce，
// 由 runTurn 收口为 interrupted——禁止静默跳过留下日志空洞。
type sink struct {
	sto      batchStore
	turnID   string
	interval time.Duration
	maxSize  int

	mu     sync.Mutex
	buf    []convo.TurnEventBasic
	stopCh chan struct{}
	doneCh chan struct{}

	cancelRun func()
	errOnce   sync.Once
	writeErr  error
}

func newSink(sto batchStore, turnID string, cancelRun func()) *sink {
	return &sink{
		sto:       sto,
		turnID:    turnID,
		interval:  flushInterval,
		maxSize:   flushMaxSize,
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
		cancelRun: cancelRun,
	}
}

func (s *sink) start() {
	go s.loop()
}

func (s *sink) loop() {
	defer close(s.doneCh)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.flushPending()
		case <-s.stopCh:
			return
		}
	}
}

func (s *sink) add(seq int, cm *convo.ChatMessage) {
	s.mu.Lock()
	s.buf = append(s.buf, convo.TurnEventBasic{TurnID: oidCast(s.turnID), Seq: seq, Data: *cm})
	full := len(s.buf) >= s.maxSize
	s.mu.Unlock()
	if full {
		s.flushPending()
	}
}

func (s *sink) take() []convo.TurnEventBasic {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf) == 0 {
		return nil
	}
	out := s.buf
	s.buf = nil
	return out
}

func (s *sink) flushPending() {
	events := s.take()
	if len(events) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	for range flushRetries {
		if err = s.sto.AppendTurnEvents(ctx, events); err == nil {
			return
		}
	}
	s.fail(err)
}

// flushSync 终止前同步清空剩余事件。
func (s *sink) flushSync() {
	close(s.stopCh)
	<-s.doneCh
	s.flushPending()
}

func (s *sink) fail(err error) {
	s.errOnce.Do(func() {
		s.writeErr = err
		if s.cancelRun != nil {
			s.cancelRun()
		}
	})
}

func (s *sink) err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeErr
}
