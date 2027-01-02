package api

import (
	"errors"
	"testing"

	"github.com/cupogo/andvari/models/oid"

	"github.com/liut/morign/pkg/models/convo"
	"github.com/liut/morign/pkg/services/stores"
	"github.com/liut/morign/pkg/services/turns"
)

func TestClaimOrNoWork(t *testing.T) {
	turn := &convo.ChatTurn{}
	if got, err := claimOrNoWork(turn, nil); err != nil || got != turn {
		t.Errorf("success passthrough: got %v, err %v", got, err)
	}
	if got, err := claimOrNoWork(nil, stores.ErrNotFound); !errors.Is(err, turns.ErrNoWork) || got != nil {
		t.Errorf("ErrNotFound should map to turns.ErrNoWork, got err %v", err)
	}
	boom := errors.New("boom")
	if _, err := claimOrNoWork(nil, boom); !errors.Is(err, boom) {
		t.Errorf("other errors pass through, got %v", err)
	}
}

func TestStreamLimiterCap(t *testing.T) {
	l := newStreamLimiter()
	owner := oid.NewID(oid.OtEvent)
	for range maxStreamsPerUser {
		if !l.acquire(owner) {
			t.Fatal("acquire should succeed below cap")
		}
	}
	if l.acquire(owner) {
		t.Fatal("acquire should fail at cap")
	}
	l.release(owner)
	if !l.acquire(owner) {
		t.Fatal("acquire should succeed after release")
	}
	// 其他用户不受影响。
	if !l.acquire(oid.NewID(oid.OtEvent)) {
		t.Fatal("different owner should not be limited")
	}
}
