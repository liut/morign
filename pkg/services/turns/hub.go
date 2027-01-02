// Package turns 提供聊天轮次的后台执行：队列领取、事件 fanout、取消与终态收口。
package turns

import (
	"sync"

	"github.com/liut/morign/pkg/models/convo"
)

// Event 是一条带轮内序号的事件。
type Event struct {
	Seq  int
	Data *convo.ChatMessage
}

const subBufSize = 512

type subChan chan Event

// hub 是进程内按轮次的 fanout。广播即时、不阻塞执行；
// 慢订阅者触发丢最旧策略——广播面允许丢，日志面才是事实源。
type hub struct {
	mu   sync.Mutex
	subs map[string]map[*subChan]struct{}
}

func newHub() *hub {
	return &hub{subs: make(map[string]map[*subChan]struct{})}
}

// subscribe 注册某轮次的实时订阅，cancel 负责注销。
func (h *hub) subscribe(turnID string) (<-chan Event, func()) {
	ch := make(subChan, subBufSize)
	h.mu.Lock()
	defer h.mu.Unlock()
	set := h.subs[turnID]
	if set == nil {
		set = make(map[*subChan]struct{})
		h.subs[turnID] = set
	}
	set[&ch] = struct{}{}
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if s := h.subs[turnID]; s != nil {
			delete(s, &ch)
			if len(s) == 0 {
				delete(h.subs, turnID)
			}
		}
	}
}

func (h *hub) publish(turnID string, ev Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for p := range h.subs[turnID] {
		select {
		case *p <- ev:
		default:
			// 满则丢最旧，保证最新事件可达。
			select {
			case <-*p:
			default:
			}
			select {
			case *p <- ev:
			default:
			}
		}
	}
}

// closeTurn 关闭该轮次的全部订阅（终态后调用），订阅端以通道关闭感知结束。
func (h *hub) closeTurn(turnID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for p := range h.subs[turnID] {
		close(*p)
	}
	delete(h.subs, turnID)
}
