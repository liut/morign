package turns

import (
	"context"
	"sync"
	"sync/atomic"
)

// runHandle 是一次执行中轮次的取消入口。
type runHandle struct {
	userCancelled atomic.Bool
	cancel        context.CancelFunc
}

type registry struct {
	mu sync.Mutex
	m  map[string]*runHandle
}

func newRegistry() *registry {
	return &registry{m: make(map[string]*runHandle)}
}

func (r *registry) put(turnID string, cancel context.CancelFunc) *runHandle {
	h := &runHandle{cancel: cancel}
	r.mu.Lock()
	r.m[turnID] = h
	r.mu.Unlock()
	return h
}

func (r *registry) remove(turnID string, h *runHandle) {
	r.mu.Lock()
	if r.m[turnID] == h {
		delete(r.m, turnID)
	}
	r.mu.Unlock()
}

// cancel 命中未结束的轮次返回 true。先标记用户意图再取消，
// 让收口能把「用户停止」与「执行超时」区分开。
func (r *registry) cancel(turnID string) bool {
	r.mu.Lock()
	h := r.m[turnID]
	r.mu.Unlock()
	if h == nil {
		return false
	}
	h.userCancelled.Store(true)
	h.cancel()
	return true
}
