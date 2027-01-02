package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/cupogo/andvari/models/oid"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/render"
	"github.com/marcsv/go-binder/binder"

	"github.com/liut/morign/pkg/models/convo"
	"github.com/liut/morign/pkg/services/stores"
	"github.com/liut/morign/pkg/services/turns"
	"github.com/liut/morign/pkg/web/resp"
)

// turnFail 新端点的失败响应：传输层状态与信封 status 一致。
// apiFail（HTTP 恒 200）是旧路径姿态；新契约供 axios 按真状态码拦截（如 401 跳登录）。
func turnFail(w http.ResponseWriter, r *http.Request, code int, message string) {
	logger().Info("turns: request fail", "code", code, "msg", message, "uri", r.RequestURI)
	render.Status(r, code)
	render.JSON(w, r, resp.Failure{Code: code, Message: message})
}

func init() {
	regHI(true, "POST", "/turns/{tid}/cancel", "", func(a *api) http.HandlerFunc {
		return a.cancelTurn
	})
	regHI(true, "GET", "/conversation/{csid}/turns", "", func(a *api) http.HandlerFunc {
		return a.conversationTurns
	})
	regHI(true, "GET", "/turns/{tid}/events", "", func(a *api) http.HandlerFunc {
		return a.turnEvents
	})
}

// maxStreamsPerUser 单用户并发事件流上限，超限 429。
const maxStreamsPerUser = 4

const replayPageSize = 500

type streamLimiter struct {
	mu     sync.Mutex
	counts map[oid.OID]int
}

func newStreamLimiter() *streamLimiter {
	return &streamLimiter{counts: make(map[oid.OID]int)}
}

func (l *streamLimiter) acquire(owner oid.OID) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.counts[owner] >= maxStreamsPerUser {
		return false
	}
	l.counts[owner]++
	return true
}

func (l *streamLimiter) release(owner oid.OID) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.counts[owner] <= 1 {
		delete(l.counts, owner)
		return
	}
	l.counts[owner]--
}

// turnUser 要求登录身份（R14）：新的轮次端点不接受匿名。
func turnUser(ctx context.Context) (oid.OID, bool) {
	user, ok := stores.UserFromContext(ctx)
	if !ok {
		return oid.ZeroID, false
	}
	id := oid.Cast(user.OID)
	if !id.Valid() {
		return oid.ZeroID, false
	}
	return id, true
}

// loadOwnedTurn 读取轮次并校验归属。非法编号与不存在同义（404），不泄漏为 503。
func (a *api) loadOwnedTurn(ctx context.Context, tid string) (*convo.ChatTurn, oid.OID, int) {
	id, ok := turnUser(ctx)
	if !ok {
		return nil, oid.ZeroID, http.StatusUnauthorized
	}
	if !oid.Cast(tid).Valid() {
		return nil, id, http.StatusNotFound
	}
	turn, err := a.sto.Convo().GetChatTurn(ctx, tid)
	if err != nil {
		if errors.Is(err, stores.ErrNotFound) || errors.Is(err, stores.ErrInvalidID) {
			return nil, id, http.StatusNotFound
		}
		return nil, id, http.StatusServiceUnavailable
	}
	if turn.OwnerID != id && !stores.IsKeeper(ctx) {
		return nil, id, http.StatusForbidden
	}
	return turn, id, 0
}

// @Tags 聊天
// @Summary 提交聊天轮次（异步）
// @Accept json
// @Produce json
// @Param token header string false "登录票据凭证"
// @Param chatRequest body ChatRequest true "聊天请求"
// @Success 202 {object} Done "result 含 turnId 与 csid"
// @Failure 400 {object} Failure "请求或参数错误"
// @Failure 401 {object} Failure "未登录"
// @Failure 403 {object} Failure "无权限"
// @Router /api/turns [post]
func (a *api) postTurn(w http.ResponseWriter, r *http.Request) {
	if _, ok := turnUser(r.Context()); !ok {
		turnFail(w, r, http.StatusUnauthorized, "需要登录身份")
		return
	}
	var param ChatRequest
	if err := binder.BindBody(r, &param); err != nil {
		turnFail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	ccr := a.prepareChatRequest(r.Context(), &param)

	gate, err := a.acquireChatTurn(r.Context(), &param, ccr, true)
	if err != nil {
		logger().Warn("submit turn: acquire failed", "err", err)
		if errors.Is(err, ErrTurnConflict) {
			turnFail(w, r, http.StatusConflict, err.Error())
			return
		}
		turnFail(w, r, http.StatusServiceUnavailable, "服务暂不可用")
		return
	}
	if gate.Denied {
		turnFail(w, r, http.StatusForbidden, "无权访问该轮次")
		return
	}
	// Proceed / Replay / attach 一律 202：结果与进度统一经 events 取回。
	render.Status(r, http.StatusAccepted)
	success(w, r, M{"turnId": gate.ID, "csid": ccr.cs.GetID()})
}

// @Tags 聊天
// @Summary 取消聊天轮次
// @Produce json
// @Param token header string false "登录票据凭证"
// @Param tid path string true "轮次编号"
// @Success 202 {object} Done
// @Failure 401 {object} Failure "未登录"
// @Failure 403 {object} Failure "无权限"
// @Failure 404 {object} Failure "轮次不存在"
// @Failure 409 {object} Failure "轮次已终态"
// @Router /api/turns/{tid}/cancel [post]
func (a *api) cancelTurn(w http.ResponseWriter, r *http.Request) {
	tid := chi.URLParam(r, "tid")
	if _, code := a.checkTurnAccess(r.Context(), tid); code != 0 {
		turnFail(w, r, code, http.StatusText(code))
		return
	}
	// 先试取消执行中的轮次，再试 queued 条件更新；都未命中说明状态已推进或已终态。
	if a.turns != nil && a.turns.Cancel(tid) {
		render.Status(r, http.StatusAccepted)
		success(w, r, M{"turnId": tid})
		return
	}
	hit, err := a.sto.Convo().MarkTurnCancelled(r.Context(), tid)
	if err != nil {
		turnFail(w, r, http.StatusServiceUnavailable, "服务暂不可用")
		return
	}
	if hit {
		render.Status(r, http.StatusAccepted)
		success(w, r, M{"turnId": tid})
		return
	}
	turnFail(w, r, http.StatusConflict, "轮次不在可取消状态")
}

// checkTurnAccess 只做归属校验（不返回对象），返回错误码，0 表示放行。
func (a *api) checkTurnAccess(ctx context.Context, tid string) (oid.OID, int) {
	_, _, code := a.loadOwnedTurn(ctx, tid)
	return oid.ZeroID, code
}

// @Tags 聊天
// @Summary 会话轮次（默认未结束的；带 since 时含游标后的终态）
// @Produce json
// @Param token header string false "登录票据凭证"
// @Param csid path string true "会话ID"
// @Param since query string false "轮次游标：返回晚于该轮次的全部非取消轮次（含终态）"
// @Success 200 {object} Done
// @Failure 401 {object} Failure "未登录"
// @Failure 403 {object} Failure "他人会话"
// @Router /api/conversation/{csid}/turns [get]
func (a *api) conversationTurns(w http.ResponseWriter, r *http.Request) {
	id, ok := turnUser(r.Context())
	if !ok {
		turnFail(w, r, http.StatusUnauthorized, "需要登录身份")
		return
	}
	csid := chi.URLParam(r, "csid")
	// 新会话的本地占位 ID 或已消失的会话都没有未结束的轮次：返回空列表，不是错误。
	if !oid.Cast(csid).Valid() {
		success(w, r, M{"turns": []M{}})
		return
	}
	if _, code := a.checkSessionAccess(r.Context(), csid); code == http.StatusForbidden {
		turnFail(w, r, code, http.StatusText(code))
		return
	} else if code != 0 {
		success(w, r, M{"turns": []M{}})
		return
	}
	since := r.URL.Query().Get("since")
	if since != "" && !oid.Cast(since).Valid() {
		turnFail(w, r, http.StatusBadRequest, "无效的 since 游标")
		return
	}
	list, err := a.sto.Convo().ListSessionTurns(r.Context(), csid, since)
	if err != nil {
		turnFail(w, r, http.StatusServiceUnavailable, "服务暂不可用")
		return
	}
	turns := make([]M, 0, len(list))
	for _, t := range list {
		if t.OwnerID != id && !stores.IsKeeper(r.Context()) {
			continue
		}
		turns = append(turns, M{
			"turnId":    t.StringID(),
			"status":    t.Status.String(),
			"createdAt": t.CreatedAt,
		})
	}
	success(w, r, M{"turns": turns})
}

// checkSessionAccess 会话归属校验：会话不存在 404，他人会话 403。
func (a *api) checkSessionAccess(ctx context.Context, csid string) (int, int) {
	if _, ok := turnUser(ctx); !ok {
		return 0, http.StatusUnauthorized
	}
	sess, err := a.sto.Convo().GetSession(ctx, csid)
	if err != nil {
		if errors.Is(err, stores.ErrNotFound) || errors.Is(err, stores.ErrInvalidID) {
			return 0, http.StatusNotFound
		}
		return 0, http.StatusServiceUnavailable
	}
	if sess.OwnerID != oid.ZeroID {
		uid, _ := turnUser(ctx)
		if sess.OwnerID != uid && !stores.IsKeeper(ctx) {
			return 0, http.StatusForbidden
		}
	}
	return 0, 0
}

// turnEvents 轮次事件流：先订阅后回放，游标续传，终态收口。
//
// @Tags 聊天
// @Summary 轮次事件流
// @Produce text/event-stream
// @Param token header string false "登录票据凭证"
// @Param tid path string true "轮次编号"
// @Param after query int false "游标：仅回放 seq 大于该值的事件"
// @Success 200 {string} string "SSE 事件流"
// @Failure 401 {object} Failure "未登录"
// @Failure 403 {object} Failure "无权限"
// @Failure 429 {object} Failure "并发事件流超限"
// @Router /api/turns/{tid}/events [get]
func (a *api) turnEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported!", http.StatusInternalServerError)
		return
	}
	tid := chi.URLParam(r, "tid")
	turn, uid, code := a.loadOwnedTurn(r.Context(), tid)
	if code != 0 {
		turnFail(w, r, code, http.StatusText(code))
		return
	}
	if !a.streams.acquire(uid) {
		turnFail(w, r, http.StatusTooManyRequests, "并发事件流超限")
		return
	}
	defer a.streams.release(uid)

	after := 0
	if v := r.URL.Query().Get("after"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			after = n
		}
	} else if v := r.Header.Get("Last-Event-ID"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			after = n
		}
	}

	// 先订阅后回放：回放与订阅的交界处按 seq 去重，不允许出现空洞。
	var live <-chan turns.Event
	var unsub func()
	if !turn.Status.Terminal() && a.turns != nil {
		live, unsub = a.turns.Subscribe(tid)
		defer unsub()
	}

	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Content-Type", "text/event-stream")
	flusher.Flush()

	cursor := after
	send := func(seq int, data *convo.ChatMessage) bool {
		return writeEvent(w, strconv.Itoa(seq), data)
	}

	// replayPage 回放一页；返回是否已到末页。
	replayPage := func() (bool, error) {
		page, err := a.sto.Convo().ListTurnEvents(r.Context(), tid, cursor, replayPageSize)
		if err != nil {
			return true, err
		}
		for _, ev := range page {
			if !send(ev.Seq, &ev.Data) {
				return true, nil
			}
			cursor = ev.Seq
		}
		return len(page) < replayPageSize, nil
	}

	// drainLive 清空订阅通道里已缓存且大于游标的事件。
	drainLive := func() bool {
		for {
			select {
			case ev, okCh := <-live:
				if !okCh {
					live = nil
					return true
				}
				if ev.Seq <= cursor {
					continue
				}
				if !send(ev.Seq, ev.Data) {
					return false
				}
				cursor = ev.Seq
			default:
				return true
			}
		}
	}

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	reclaimCheck := time.NewTicker(5 * time.Second)
	defer reclaimCheck.Stop()

	for {
		// 回放（分页）直到末页。
		for {
			done, err := replayPage()
			if err != nil {
				return
			}
			if !drainLive() {
				return
			}
			if done {
				break
			}
		}

		// 跟随。
		if live == nil {
			if !a.sendTerminalTail(r.Context(), w, flusher, tid, &cursor) {
				return
			}
			return
		}
		select {
		case ev, okCh := <-live:
			if !okCh {
				live = nil
				continue
			}
			if ev.Seq > cursor {
				if !send(ev.Seq, ev.Data) {
					return
				}
				cursor = ev.Seq
			}
		case <-heartbeat.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			flusher.Flush()
		case <-reclaimCheck.C:
			// 崩溃遗留等非闭环路径：执行体不再存在且已终态时收口。
			cur, err := a.sto.Convo().GetChatTurn(r.Context(), tid)
			if err == nil && cur.Status.Terminal() {
				if !a.sendTerminalTail(r.Context(), w, flusher, tid, &cursor) {
					return
				}
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

// sendTerminalTail 终态收口：补读尾部日志，若缺 done 帧则合成一条，最后 [DONE]。
func (a *api) sendTerminalTail(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, tid string, cursor *int) bool {
	flusher.Flush()
	for {
		page, err := a.sto.Convo().ListTurnEvents(ctx, tid, *cursor, replayPageSize)
		if err != nil {
			return false
		}
		sawDone := false
		for _, ev := range page {
			if !writeEvent(w, strconv.Itoa(ev.Seq), &ev.Data) {
				return false
			}
			*cursor = ev.Seq
			if ev.Data.IsDone() {
				sawDone = true
			}
		}
		if len(page) < replayPageSize {
			if !sawDone {
				// 日志为空且轮次有终答：以 Result 合成一条 delta，避免空白。
				turn, err := a.sto.Convo().GetChatTurn(ctx, tid)
				if err == nil && *cursor == 0 && turn.Result != "" {
					*cursor++
					var cm ChatMessage
					cm.Delta = turn.Result
					if !writeEvent(w, strconv.Itoa(*cursor), &cm) {
						return false
					}
				}
				// 合成 done 收口帧。
				*cursor++
				var cm ChatMessage
				cm.ConversationID = ""
				if turn, err := a.sto.Convo().GetChatTurn(ctx, tid); err == nil {
					cm.ConversationID = turn.SessionID.String()
					cm.FinishReason = turn.Status.String()
				}
				if !writeEvent(w, strconv.Itoa(*cursor), &cm) {
					return false
				}
			}
			writeEvent(w, strconv.Itoa(*cursor+1), esDone)
			return true
		}
	}
}
