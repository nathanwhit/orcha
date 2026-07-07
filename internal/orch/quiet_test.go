package orch

import (
	"errors"
	"strings"
	"testing"

	"github.com/nathanwhit/orcha/internal/model"
	"github.com/nathanwhit/orcha/internal/store"
)

func TestQuietTargetReservationGatesPlacementUntilReleased(t *testing.T) {
	o, st := newTestOrch(t)
	tgt := addTarget(t, st, "bench", model.TargetLocal, 4)

	owner := quietSession(t, st, tgt.ID, model.RoleImplementer, model.SessionRunning)
	peer := quietSession(t, st, tgt.ID, model.RoleManager, model.SessionRunning)

	res, err := o.RequestQuietTarget(owner.ID, "startup benchmark")
	if err != nil {
		t.Fatalf("request quiet: %v", err)
	}
	if res.Ready {
		t.Fatal("target should not be quiet while another session is active")
	}
	if res.ActivePeerRuns != 1 {
		t.Fatalf("active peers=%d, want 1", res.ActivePeerRuns)
	}
	if _, err := o.SelectTarget(TargetRequest{}); !errors.Is(err, ErrNoTarget) {
		t.Fatalf("normal placement while quiet pending err=%v, want ErrNoTarget", err)
	}

	if _, err := st.UpdateSessionStatus(peer.ID, model.SessionSucceeded); err != nil {
		t.Fatalf("finish peer: %v", err)
	}
	res, err = o.RequestQuietTarget(owner.ID, "startup benchmark")
	if err != nil {
		t.Fatalf("request quiet after drain: %v", err)
	}
	if !res.Ready || res.ActivePeerRuns != 0 {
		t.Fatalf("ready=%v active=%d, want ready with no peers", res.Ready, res.ActivePeerRuns)
	}
	if _, err := o.SelectTarget(TargetRequest{}); !errors.Is(err, ErrNoTarget) {
		t.Fatalf("normal placement while quiet held err=%v, want ErrNoTarget", err)
	}

	released, err := o.ReleaseQuietTarget(owner.ID)
	if err != nil {
		t.Fatalf("release quiet: %v", err)
	}
	if !released {
		t.Fatal("release reported no lock held")
	}
	got, err := o.SelectTarget(TargetRequest{})
	if err != nil {
		t.Fatalf("placement after release: %v", err)
	}
	if got.ID != tgt.ID {
		t.Fatalf("placed on %s, want %s", got.ID, tgt.ID)
	}
}

func TestQuietTargetCannotReleaseAnotherSessionLease(t *testing.T) {
	o, st := newTestOrch(t)
	tgt := addTarget(t, st, "bench", model.TargetLocal, 4)
	owner := quietSession(t, st, tgt.ID, model.RoleImplementer, model.SessionRunning)
	other := quietSession(t, st, tgt.ID, model.RoleReviewer, model.SessionRunning)

	if _, err := o.RequestQuietTarget(owner.ID, "benchmark"); err != nil {
		t.Fatalf("request quiet: %v", err)
	}
	if _, err := o.ReleaseQuietTarget(other.ID); !errors.Is(err, store.ErrLockHeld) {
		t.Fatalf("release by other err=%v, want lock held", err)
	}
}

func TestQuietTargetMCPTools(t *testing.T) {
	o, st := newTestOrch(t)
	tgt := addTarget(t, st, "bench", model.TargetLocal, 4)
	worker := quietSession(t, st, tgt.ID, model.RoleImplementer, model.SessionRunning)

	msg, err := o.mcpRequestQuietTarget(reportCtx(worker.ID), map[string]any{"reason": "microbench"})
	if err != nil {
		t.Fatalf("mcp request quiet: %v", err)
	}
	if !strings.Contains(msg, "quiet target ready") {
		t.Fatalf("request message = %q", msg)
	}
	msg, err = o.mcpReleaseQuietTarget(reportCtx(worker.ID), nil)
	if err != nil {
		t.Fatalf("mcp release quiet: %v", err)
	}
	if !strings.Contains(msg, "quiet target released") {
		t.Fatalf("release message = %q", msg)
	}
}

func TestSweepStaleQuietTargetLocks(t *testing.T) {
	o, st := newTestOrch(t)
	tgt := addTarget(t, st, "bench", model.TargetLocal, 4)
	worker := quietSession(t, st, tgt.ID, model.RoleImplementer, model.SessionRunning)

	if _, err := o.RequestQuietTarget(worker.ID, "benchmark"); err != nil {
		t.Fatalf("request quiet: %v", err)
	}
	if _, held, err := st.LockHolder(quietTargetLockKey(tgt.ID)); err != nil || !held {
		t.Fatalf("quiet lock held=%v err=%v, want held", held, err)
	}
	if _, err := st.UpdateSessionStatus(worker.ID, model.SessionSucceeded); err != nil {
		t.Fatalf("finish worker: %v", err)
	}
	o.SweepStaleQuietTargetLocks()
	if _, held, err := st.LockHolder(quietTargetLockKey(tgt.ID)); err != nil || held {
		t.Fatalf("quiet lock held=%v err=%v, want released", held, err)
	}
}

func quietSession(t *testing.T, st interface {
	CreateSession(*model.Session) error
}, targetID string, role model.SessionRole, status model.SessionStatus) *model.Session {
	t.Helper()
	s := &model.Session{Role: role, Agent: model.AgentClaude, Status: status, TargetID: targetID}
	if err := st.CreateSession(s); err != nil {
		t.Fatalf("create session: %v", err)
	}
	return s
}
