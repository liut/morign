//go:build integration

package stores

import (
	"context"
	"testing"

	"github.com/cupogo/andvari/models/oid"

	"github.com/liut/morign/pkg/services/llm"
)

// 通知事件不进持久化：它没有内容，也不该在原始记录里留下一行。
func TestIntegration_NoticeEventNotPersisted(t *testing.T) {
	sto := Sgt()
	ctx := context.Background()
	owner := newAccountID()
	asOwner := withAccount(ctx, owner)

	turn := testTurnFor(t, ctx, "notice")
	sessionID := oid.NewID(oid.OtEvent).String()
	tctx := withTurnScope(asOwner, turn.StringID(), sessionID)
	hs := NewHistoryStore(sto)

	err := hs.AppendEvent(tctx, sessionID, &llm.Event{
		Author: llm.AuthorNotice,
		Notice: &llm.ModelNotice{
			Kind:         llm.NoticeKindSwitched,
			PartialDelta: "半截",
		},
	})
	if err != nil {
		t.Fatalf("AppendEvent(notice) error = %v", err)
	}

	msgs, _, err := sto.Convo().ListMessage(tctx, &ConvoMessageSpec{SessionID: sessionID})
	if err != nil {
		t.Fatalf("ListMessage() error = %v", err)
	}
	if len(msgs) != 0 {
		t.Errorf("messages = %d, want 0 (notice must not be persisted)", len(msgs))
	}
}

// 半截文本只经 AppendRawMessage 进原始记录：它是留痕，不是配对历史的一部分。
func TestIntegration_AppendRawMessage(t *testing.T) {
	sto := Sgt()
	ctx := context.Background()
	owner := newAccountID()
	asOwner := withAccount(ctx, owner)

	turn := testTurnFor(t, ctx, "raw")
	sessionID := oid.NewID(oid.OtEvent).String()
	tctx := withTurnScope(asOwner, turn.StringID(), sessionID)
	hs := NewHistoryStore(sto)

	if err := hs.AppendRawMessage(tctx, sessionID, "assistant", "主模型的半截"); err != nil {
		t.Fatalf("AppendRawMessage() error = %v", err)
	}

	msgs, _, err := sto.Convo().ListMessage(tctx, &ConvoMessageSpec{SessionID: sessionID})
	if err != nil {
		t.Fatalf("ListMessage() error = %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("messages = %d, want 1", len(msgs))
	}
	m := msgs[0]
	if m.Role != "assistant" {
		t.Errorf("role = %q, want assistant", m.Role)
	}
	if m.Content != "主模型的半截" {
		t.Errorf("content = %q, want 主模型的半截", m.Content)
	}
	if m.OwnerID != owner {
		t.Errorf("owner = %v, want %v", m.OwnerID, owner)
	}
	if m.TurnID != oid.Cast(turn.StringID()) {
		t.Errorf("turn = %v, want %v", m.TurnID, turn.StringID())
	}
}
