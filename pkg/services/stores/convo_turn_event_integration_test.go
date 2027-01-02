//go:build integration

package stores

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cupogo/andvari/models/oid"

	"github.com/liut/morign/pkg/models/convo"
)

func newTurnFixture(t *testing.T, session oid.OID, key string) *convo.ChatTurn {
	t.Helper()
	sto := Sgt()
	turn, err := sto.Convo().CreateTurn(context.Background(), convo.ChatTurnBasic{
		SessionID:      session,
		IdempotencyKey: key,
		Source:         "test",
		Status:         convo.TurnStatusQueued,
		RequestDigest:  "digest",
		Request:        convo.TurnRequest{Prompt: "你好"},
	})
	if err != nil {
		t.Fatalf("CreateTurn() error = %v", err)
	}
	return turn
}

func TestIntegration_TurnEventReplay(t *testing.T) {
	sto := Sgt()
	ctx := context.Background()
	session := oid.NewID(oid.OtEvent)
	turn := newTurnFixture(t, session, turnKeyForTest()+"-evt")

	events := []convo.TurnEventBasic{
		{TurnID: turn.ID, Seq: 1, Data: convo.ChatMessage{Delta: "a"}},
		{TurnID: turn.ID, Seq: 2, Data: convo.ChatMessage{Delta: "b"}},
		{TurnID: turn.ID, Seq: 3, Data: convo.ChatMessage{FinishReason: "stop"}},
	}
	if err := sto.Convo().AppendTurnEvents(ctx, events); err != nil {
		t.Fatalf("AppendTurnEvents() error = %v", err)
	}

	all, err := sto.Convo().ListTurnEvents(ctx, turn.StringID(), 0, 0)
	if err != nil {
		t.Fatalf("ListTurnEvents() error = %v", err)
	}
	if len(all) != 3 || all[0].Seq != 1 || all[2].Seq != 3 {
		t.Fatalf("replay = %d rows, want 3 ordered", len(all))
	}

	tail, err := sto.Convo().ListTurnEvents(ctx, turn.StringID(), 2, 0)
	if err != nil {
		t.Fatalf("ListTurnEvents(after=2) error = %v", err)
	}
	if len(tail) != 1 || tail[0].Seq != 3 {
		t.Errorf("tail = %d rows, want seq 3 only", len(tail))
	}

	page, err := sto.Convo().ListTurnEvents(ctx, turn.StringID(), 0, 2)
	if err != nil {
		t.Fatalf("ListTurnEvents(limit) error = %v", err)
	}
	if len(page) != 2 || page[1].Seq != 2 {
		t.Errorf("page = %d rows, want first two", len(page))
	}

	// 唯一键 (turnID, seq)：重复写入必须被数据库层挡住。
	if err := sto.Convo().AppendTurnEvents(ctx, []convo.TurnEventBasic{
		{TurnID: turn.ID, Seq: 2, Data: convo.ChatMessage{Delta: "dup"}},
	}); err == nil {
		t.Error("AppendTurnEvents(dup seq) error = nil, want unique violation")
	}
}

func TestIntegration_ClaimNextTurn(t *testing.T) {
	sto := Sgt()
	ctx := context.Background()
	session := oid.NewID(oid.OtEvent)
	key := turnKeyForTest() + "-claim"

	turn := newTurnFixture(t, session, key)

	// 轮询领取直到命中本测试的轮次（开发库可能有并行数据）。
	var claimed *convo.ChatTurn
	deadline := time.Now().Add(10 * time.Second)
	for claimed == nil || claimed.StringID() != turn.StringID() {
		if time.Now().After(deadline) {
			t.Fatal("claimed target turn in time")
		}
		got, err := sto.Convo().ClaimNextTurn(ctx)
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("ClaimNextTurn() error = %v", err)
			}
			own, gerr := sto.Convo().GetTurnByIdempotencyKey(ctx, key)
			if gerr == nil && own.Status != convo.TurnStatusQueued {
				t.Fatal("our turn was claimed but not returned (impossible in serial test)")
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		claimed = got
	}

	found, err := sto.Convo().GetTurnByIdempotencyKey(ctx, key)
	if err != nil {
		t.Fatalf("GetTurnByIdempotencyKey() error = %v", err)
	}
	if found.Status != convo.TurnStatusRunning {
		t.Errorf("status = %v, want running", found.Status)
	}

	// 同会话串行：已有 running 时，同会话的下一条 queued 不得被领取。
	next := newTurnFixture(t, session, key+"-2")
	for range 3 {
		got, err := sto.Convo().ClaimNextTurn(ctx)
		if err == nil && got.SessionID == session {
			t.Errorf("claimed %s in a session that already has a running turn", got.StringID())
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatalf("ClaimNextTurn() error = %v", err)
		}
	}
	after, err := sto.Convo().GetTurnByIdempotencyKey(ctx, key+"-2")
	if err != nil {
		t.Fatalf("GetTurnByIdempotencyKey() error = %v", err)
	}
	if after.Status != convo.TurnStatusQueued {
		t.Errorf("second turn status = %v, want queued", after.Status)
	}

	// 收口，避免遗留 running。
	if err := sto.Convo().UpdateTurnStatus(ctx, turn.StringID(), convo.TurnStatusSucceeded, "ok"); err != nil {
		t.Fatalf("cleanup UpdateTurnStatus() error = %v", err)
	}
	if _, err := sto.Convo().MarkTurnCancelled(ctx, next.StringID()); err != nil {
		t.Fatalf("cleanup MarkTurnCancelled() error = %v", err)
	}
}

func TestIntegration_MarkTurnCancelled(t *testing.T) {
	sto := Sgt()
	ctx := context.Background()

	queued := newTurnFixture(t, oid.NewID(oid.OtEvent), turnKeyForTest()+"-cancel-q")
	hit, err := sto.Convo().MarkTurnCancelled(ctx, queued.StringID())
	if err != nil {
		t.Fatalf("MarkTurnCancelled() error = %v", err)
	}
	if !hit {
		t.Error("hit = false, want true for queued turn")
	}

	// 第二次不再命中（终态不可取消）。
	hit, err = sto.Convo().MarkTurnCancelled(ctx, queued.StringID())
	if err != nil {
		t.Fatalf("MarkTurnCancelled(second) error = %v", err)
	}
	if hit {
		t.Error("hit = true on second call, want false")
	}

	running := newTurnFixture(t, oid.NewID(oid.OtEvent), turnKeyForTest()+"-cancel-r")
	if err := sto.Convo().UpdateTurnStatus(ctx, running.StringID(), convo.TurnStatusRunning, ""); err != nil {
		t.Fatalf("UpdateTurnStatus() error = %v", err)
	}
	hit, err = sto.Convo().MarkTurnCancelled(ctx, running.StringID())
	if err != nil {
		t.Fatalf("MarkTurnCancelled(running) error = %v", err)
	}
	if hit {
		t.Error("hit = true for running turn, want false (running 取消归取消注册表)")
	}
	if err := sto.Convo().UpdateTurnStatus(ctx, running.StringID(), convo.TurnStatusCancelled, ""); err != nil {
		t.Fatalf("cleanup UpdateTurnStatus() error = %v", err)
	}
}

func TestIntegration_ListActiveTurns(t *testing.T) {
	sto := Sgt()
	ctx := context.Background()
	session := oid.NewID(oid.OtEvent)
	key := turnKeyForTest() + "-active"

	a := newTurnFixture(t, session, key+"-a")
	b := newTurnFixture(t, session, key+"-b")

	list, err := sto.Convo().ListSessionTurns(ctx, session.String(), "")
	if err != nil {
		t.Fatalf("ListSessionTurns() error = %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("active = %d, want 2", len(list))
	}

	if _, err := sto.Convo().MarkTurnCancelled(ctx, a.StringID()); err != nil {
		t.Fatalf("MarkTurnCancelled() error = %v", err)
	}
	list, err = sto.Convo().ListSessionTurns(ctx, session.String(), "")
	if err != nil {
		t.Fatalf("ListSessionTurns() error = %v", err)
	}
	if len(list) != 1 || list[0].StringID() != b.StringID() {
		t.Errorf("active after cancel = %d rows, want only %s", len(list), b.StringID())
	}

	// since 游标：b 之后完成的轮次（含终态、排除取消）应被发现。
	c := newTurnFixture(t, session, key+"-c")
	if err := sto.Convo().UpdateTurnStatus(ctx, c.StringID(), convo.TurnStatusSucceeded, "ok"); err != nil {
		t.Fatalf("UpdateTurnStatus() error = %v", err)
	}
	d := newTurnFixture(t, session, key+"-d")
	if _, err := sto.Convo().MarkTurnCancelled(ctx, d.StringID()); err != nil {
		t.Fatalf("MarkTurnCancelled() error = %v", err)
	}
	sinceList, err := sto.Convo().ListSessionTurns(ctx, session.String(), b.StringID())
	if err != nil {
		t.Fatalf("ListSessionTurns(since) error = %v", err)
	}
	var foundC, foundD bool
	for _, tv := range sinceList {
		switch tv.StringID() {
		case c.StringID():
			foundC = true
		case d.StringID():
			foundD = true
		}
	}
	if !foundC {
		t.Error("succeeded turn after cursor missing from since list")
	}
	if foundD {
		t.Error("cancelled turn must not appear in since list")
	}
	// 游标前的 b（未结束）不应出现——列表只含晚于游标的轮次。
	for _, tv := range sinceList {
		if tv.StringID() == b.StringID() {
			t.Error("cursor turn itself must not appear in since list")
		}
	}
}

func TestIntegration_TurnEventRetentionAndCascade(t *testing.T) {
	sto := Sgt()
	ctx := context.Background()
	session := oid.NewID(oid.OtEvent)
	turn := newTurnFixture(t, session, turnKeyForTest()+"-sweep")

	if err := sto.Convo().AppendTurnEvents(ctx, []convo.TurnEventBasic{
		{TurnID: turn.ID, Seq: 1, Data: convo.ChatMessage{Delta: "x"}},
	}); err != nil {
		t.Fatalf("AppendTurnEvents() error = %v", err)
	}

	// 未到保留期：不删。
	if _, err := sto.Convo().DeleteTerminalTurnEventsBefore(ctx, time.Now().Add(-7*24*time.Hour)); err != nil {
		t.Fatalf("DeleteTerminalTurnEventsBefore() error = %v", err)
	}
	rows, err := sto.Convo().ListTurnEvents(ctx, turn.StringID(), 0, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("events before retention = %d (err %v), want 1", len(rows), err)
	}

	// 轮次终态 + 保留期覆盖后删除。
	if err := sto.Convo().UpdateTurnStatus(ctx, turn.StringID(), convo.TurnStatusSucceeded, "ok"); err != nil {
		t.Fatalf("UpdateTurnStatus() error = %v", err)
	}
	n, err := sto.Convo().DeleteTerminalTurnEventsBefore(ctx, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("DeleteTerminalTurnEventsBefore(after) error = %v", err)
	}
	if n < 1 {
		t.Errorf("deleted = %d, want >= 1", n)
	}
	rows, err = sto.Convo().ListTurnEvents(ctx, turn.StringID(), 0, 0)
	if err != nil || len(rows) != 0 {
		t.Errorf("events after sweep = %d (err %v), want 0", len(rows), err)
	}
}
