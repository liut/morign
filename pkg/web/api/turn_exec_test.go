package api

import (
	"context"
	"testing"

	"github.com/cupogo/andvari/models/oid"

	"github.com/liut/morign/pkg/models/convo"
	"github.com/liut/morign/pkg/models/mcps"
	"github.com/liut/morign/pkg/services/stores"
)

// worker 重建的身份（最小 User + 会话/轮次锚点）必须满足 HeaderFuncFor 的
// ownerSession 场景：X-Owner-Id 与 X-Session-Id 两个头都要能取到。
func TestOwnerSessionHeadersOnRebuiltIdentity(t *testing.T) {
	owner := oid.NewID(oid.OtAccount)
	csid := oid.NewID(oid.OtEvent).String()

	ctx := ContextWithUser(context.Background(), convo.NewUserWithID(owner))
	ctx = stores.ContextWithConvoID(ctx, csid)

	hf := stores.HeaderFuncFor(mcps.HeaderCateOwnerID | mcps.HeaderCateSessionID)
	if hf == nil {
		t.Fatal("HeaderFuncFor(ownerID|sessionID) = nil")
	}
	h := hf(ctx)
	if h["X-Owner-Id"] != owner.String() {
		t.Errorf("X-Owner-Id = %q, want %q", h["X-Owner-Id"], owner.String())
	}
	if h["X-Session-Id"] != csid {
		t.Errorf("X-Session-Id = %q, want %q", h["X-Session-Id"], csid)
	}
}

// 缺一侧就必须整体不出头：半个 ownerSession 头不如没有。
func TestOwnerSessionHeadersMissingParts(t *testing.T) {
	owner := oid.NewID(oid.OtAccount)
	csid := oid.NewID(oid.OtEvent).String()
	hf := stores.HeaderFuncFor(mcps.HeaderCateOwnerID | mcps.HeaderCateSessionID)

	noUser := stores.ContextWithConvoID(context.Background(), csid)
	if h := hf(noUser); h != nil {
		t.Errorf("with no user: headers = %v, want nil", h)
	}

	noCSID := ContextWithUser(context.Background(), convo.NewUserWithID(owner))
	if h := hf(noCSID); h != nil {
		t.Errorf("with no csid: headers = %v, want nil", h)
	}
}
