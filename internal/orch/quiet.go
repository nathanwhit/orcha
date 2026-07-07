package orch

import (
	"fmt"
	"strings"

	"github.com/nathanwhit/orcha/internal/model"
	"github.com/nathanwhit/orcha/internal/store"
)

// QuietTargetReservation reports whether a session's target is ready for a
// benchmark-quality exclusive section.
type QuietTargetReservation struct {
	TargetID       string
	TargetName     string
	Ready          bool
	ActivePeerRuns int
}

func quietTargetLockKey(targetID string) string { return "target_quiet:" + targetID }

// RequestQuietTarget reserves the caller's current target against new placement.
// The reservation becomes benchmark-ready once every other starting/running
// session on that target has drained. The caller itself remains active and is
// excluded from the peer count.
func (o *Orchestrator) RequestQuietTarget(sessionID, reason string) (*QuietTargetReservation, error) {
	sess, err := o.st.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	if sess.Status.IsTerminal() {
		return nil, fmt.Errorf("orch: terminal session %s cannot reserve a quiet target", sessionID)
	}
	if sess.Status != model.SessionStarting && sess.Status != model.SessionRunning {
		return nil, fmt.Errorf("orch: session %s is %s; only live sessions can reserve a quiet target", sessionID, sess.Status)
	}
	if sess.TargetID == "" {
		return nil, fmt.Errorf("orch: session %s is not placed on a target", sessionID)
	}
	tgt, err := o.st.GetTarget(sess.TargetID)
	if err != nil {
		return nil, err
	}

	key := quietTargetLockKey(tgt.ID)
	holder, held, err := o.st.LockHolder(key)
	if err != nil {
		return nil, err
	}
	alreadyHeld := held && holder == sessionID
	if held && holder != sessionID {
		return nil, fmt.Errorf("%w: target %s is already quiet-reserved by session %s", store.ErrLockHeld, tgt.Name, holder)
	}
	if !alreadyHeld {
		reason = strings.TrimSpace(reason)
		if reason == "" {
			reason = "quiet benchmark section"
		}
		if err := o.st.AcquireLock(key, model.LockTargetQuiet, sessionID, reason); err != nil {
			return nil, err
		}
		o.audit(sess.ObjectiveID, sessionID, "quiet_target_requested",
			"reserved "+tgt.Name+" against new placement for "+reason,
			model.JSONMap{"target_id": tgt.ID, "reason": reason})
	}

	peers, err := o.st.CountActiveSessionsOnTarget(tgt.ID, sessionID)
	if err != nil {
		return nil, err
	}
	ready := peers == 0
	activity := "quiet target reserved for benchmark"
	if !ready {
		activity = fmt.Sprintf("waiting for quiet target (%d active session(s) remain)", peers)
	}
	_, _ = o.st.UpdateSessionRuntime(sessionID, func(s *model.Session) {
		s.CurrentActivity = activity
	})
	o.notifyChange()
	return &QuietTargetReservation{
		TargetID:       tgt.ID,
		TargetName:     tgt.Name,
		Ready:          ready,
		ActivePeerRuns: peers,
	}, nil
}

// ReleaseQuietTarget releases a quiet-target reservation held by sessionID. It
// is idempotent when the session holds no quiet reservation on its current
// target, but refuses to release another session's reservation.
func (o *Orchestrator) ReleaseQuietTarget(sessionID string) (bool, error) {
	sess, err := o.st.GetSession(sessionID)
	if err != nil {
		return false, err
	}
	if sess.TargetID == "" {
		return false, nil
	}
	key := quietTargetLockKey(sess.TargetID)
	holder, held, err := o.st.LockHolder(key)
	if err != nil {
		return false, err
	}
	if !held {
		return false, nil
	}
	if holder != sessionID {
		return false, fmt.Errorf("%w: quiet target is held by session %s", store.ErrLockHeld, holder)
	}
	if err := o.st.ReleaseLock(key, sessionID); err != nil {
		return false, err
	}
	tgtName := sess.TargetID
	if tgt, err := o.st.GetTarget(sess.TargetID); err == nil {
		tgtName = tgt.Name
	}
	_, _ = o.st.UpdateSessionRuntime(sessionID, func(s *model.Session) {
		if strings.HasPrefix(s.CurrentActivity, "quiet target reserved") ||
			strings.HasPrefix(s.CurrentActivity, "waiting for quiet target") {
			s.CurrentActivity = ""
		}
	})
	o.audit(sess.ObjectiveID, sessionID, "quiet_target_released",
		"released quiet target "+tgtName, model.JSONMap{"target_id": sess.TargetID})
	o.notifyChange()
	return true, nil
}

// SweepStaleQuietTargetLocks releases quiet target locks whose owning session no
// longer has a live run status.
func (o *Orchestrator) SweepStaleQuietTargetLocks() {
	n, err := o.st.SweepStaleQuietTargetLocks()
	if err != nil || n == 0 {
		return
	}
	o.audit("", "", "quiet_targets_swept", fmt.Sprintf("released %d stale quiet target lease(s)", n), nil)
	o.notifyChange()
}

func (o *Orchestrator) quietLockedByOther(targetID, sessionID string) bool {
	holder, held, err := o.st.LockHolder(quietTargetLockKey(targetID))
	if err != nil || !held {
		return false
	}
	return holder != "" && holder != sessionID
}
