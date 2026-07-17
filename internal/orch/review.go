package orch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/nathanwhit/orcha/internal/mcp"
	"github.com/nathanwhit/orcha/internal/model"
)

// Adversarial review gate.
//
// When a project opts in (Project.ReviewGate, toggled from the dashboard),
// publish_pr will not open a PR until an independent reviewer — running on a
// DIFFERENT provider than the implementer, so a second model cross-examines the
// work — approves the exact diff being shipped. PublishPR auto-spawns that
// reviewer and holds the publish; the reviewer's submit_review verdict either
// auto-opens the PR (approve) or hands the findings back to the manager
// (request_changes). The verdict is keyed to a fingerprint of the diff, so any
// later change to the implementer's work invalidates a stale approval and a
// re-publish triggers a fresh review.

const (
	reviewApprove        = "approve"
	reviewRequestChanges = "request_changes"
)

// reviewGateEnabled reports whether the project for repo has the gate on. A repo
// with no registered project (or any lookup error) is gate-off — the feature is
// strictly opt-in.
func (o *Orchestrator) reviewGateEnabled(repo string) bool {
	if repo == "" {
		return false
	}
	p, err := o.st.GetProjectByRepo(repo)
	if err != nil {
		return false
	}
	return p.ReviewGate
}

// reviewGuidanceFor returns the project's free-text reviewer guidance for repo,
// or "" when there is no project or no guidance set.
func (o *Orchestrator) reviewGuidanceFor(repo string) string {
	if repo == "" {
		return ""
	}
	p, err := o.st.GetProjectByRepo(repo)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(p.ReviewGuidance)
}

// reviewBound reports whether a reviewer session was spawned by the review gate
// (it carries the reviewed session id). Only these get the submit_review surface;
// a reviewer a manager spawns by hand keeps the ordinary worker surface
// (report_result), since it has nothing to bind a verdict to.
func reviewBound(sess *model.Session) bool {
	if sess.Metadata == nil {
		return false
	}
	id, _ := sess.Metadata["reviews_session"].(string)
	return id != ""
}

// diffFingerprint hashes a diff so a verdict can be tied to the exact change it
// reviewed. If the implementer changes anything afterward, the fingerprint moves
// and the prior verdict no longer applies.
func diffFingerprint(diff string) string {
	sum := sha256.Sum256([]byte(diff))
	return hex.EncodeToString(sum[:])
}

// otherProvider returns a registered provider different from kind — the
// cross-provider adversary. With only one provider registered it returns kind (a
// same-provider review, which the caller audits as degraded).
func (o *Orchestrator) otherProvider(kind model.AgentKind) model.AgentKind {
	o.mu.Lock()
	defer o.mu.Unlock()
	for k := range o.providers {
		if k != kind {
			return k
		}
	}
	return kind
}

// activeReviewerFor returns a non-terminal reviewer session already reviewing
// implID's branch at fingerprint fp, or nil — the guard that stops a second
// publish_pr from spawning a duplicate reviewer for the same diff (mirrors
// activePRFollowup). Branch is part of the match because one session can publish
// several branches, and two of them could legitimately carry the same diff.
func (o *Orchestrator) activeReviewerFor(objectiveID, implID, branch, fp string) *model.Session {
	for _, s := range o.activeReviewersFor(objectiveID, implID) {
		if rb, _ := s.Metadata["review_branch"].(string); rb != branch {
			continue
		}
		if rf, _ := s.Metadata["review_fingerprint"].(string); rf == fp {
			return s
		}
	}
	return nil
}

// reviewerHoldingCheckout returns a reviewer of implID that is still using the
// implementer's checkout, or nil. A reviewer inherits that one checkout, so this
// reports whether a named-branch publish may switch it to another branch.
//
// "Still using it" is not the same as "not terminal": submit_review is by
// contract how a reviewer finishes, but it does not end the session — the agent
// exits on its own and the watcher marks it terminal some time later. Waiting for
// terminal would stall the next branch behind a reviewer that is already done.
func (o *Orchestrator) reviewerHoldingCheckout(objectiveID, implID string) *model.Session {
	for _, s := range o.activeReviewersFor(objectiveID, implID) {
		if submitted, _ := s.Metadata["review_submitted"].(bool); !submitted {
			return s
		}
	}
	return nil
}

func (o *Orchestrator) activeReviewersFor(objectiveID, implID string) []*model.Session {
	sessions, err := o.st.ListSessionsByObjective(objectiveID)
	if err != nil {
		return nil
	}
	var out []*model.Session
	for _, s := range sessions {
		if s.Role != model.RoleReviewer || s.Status.IsTerminal() {
			continue
		}
		if ri, _ := s.Metadata["reviews_session"].(string); ri != implID {
			continue
		}
		out = append(out, s)
	}
	return out
}

// publishState is one branch's publish attempt and the verdict on it, held on
// the implementer session. It is keyed by branch rather than stored flat because
// a session can publish more than one branch (a manager splitting a mixed branch
// into focused PRs): with a single slot, the second publish_pr would overwrite
// the first's held intent, and the first reviewer's approval would then replay
// the SECOND branch's spec — opening the wrong PR.
type publishState struct {
	Verdict     string
	Fingerprint string
	Findings    string
	ReviewedBy  string
	Pending     *PublishSpec // the held publish intent, replayed on approval
}

// readPublishState returns the state for a branch, or the zero value. Session
// metadata is JSON in the store, so round-tripped values arrive as map[string]any
// while a same-process write is still a model.JSONMap; both are handled.
func readPublishState(s *model.Session, branch string) publishState {
	var ps publishState
	if s == nil || s.Metadata == nil {
		return ps
	}
	rec := asMap(asMap(s.Metadata["publishes"])[branch])
	if rec == nil {
		return ps
	}
	ps.Verdict = asString(rec["verdict"])
	ps.Fingerprint = asString(rec["fingerprint"])
	ps.Findings = asString(rec["findings"])
	ps.ReviewedBy = asString(rec["reviewed_by"])
	if pm := asMap(rec["pending_publish"]); pm != nil {
		ps.Pending = &PublishSpec{
			Title:         asString(pm["title"]),
			Body:          asString(pm["body"]),
			CommitMessage: asString(pm["commit_message"]),
			BaseBranch:    asString(pm["base_branch"]),
			Branch:        asString(pm["branch"]),
		}
	}
	return ps
}

// updatePublishState mutates one branch's state in place, leaving other branches'
// records untouched.
func (o *Orchestrator) updatePublishState(sessID, branch string, mut func(ps *publishState)) error {
	_, err := o.st.UpdateSessionRuntime(sessID, func(s *model.Session) {
		ps := readPublishState(s, branch)
		mut(&ps)
		if s.Metadata == nil {
			s.Metadata = model.JSONMap{}
		}
		all := asMap(s.Metadata["publishes"])
		if all == nil {
			all = map[string]any{}
		}
		rec := model.JSONMap{
			"verdict":     ps.Verdict,
			"fingerprint": ps.Fingerprint,
			"findings":    ps.Findings,
			"reviewed_by": ps.ReviewedBy,
		}
		if ps.Pending != nil {
			rec["pending_publish"] = model.JSONMap{
				"title":          ps.Pending.Title,
				"body":           ps.Pending.Body,
				"commit_message": ps.Pending.CommitMessage,
				"base_branch":    ps.Pending.BaseBranch,
				"branch":         ps.Pending.Branch,
			}
		}
		all[branch] = rec
		s.Metadata["publishes"] = all
	})
	return err
}

// stashPendingPublish records the publish intent for a branch so the reviewer can
// replay it (open the PR with the manager's title/body) once it approves.
func (o *Orchestrator) stashPendingPublish(sessID, branch string, spec PublishSpec) error {
	return o.updatePublishState(sessID, branch, func(ps *publishState) {
		ps.Pending = &spec
	})
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

// asMap normalizes a JSON-ish value to a plain map, accepting both the
// map[string]any that comes back from the store and the model.JSONMap a
// same-process write leaves behind.
func asMap(v any) map[string]any {
	switch m := v.(type) {
	case map[string]any:
		return m
	case model.JSONMap:
		return map[string]any(m)
	}
	return nil
}

// firstLine returns the first non-empty line of s, bounded, for compact error
// messages relayed to the manager.
func firstLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			return truncateRunes(t, 200)
		}
	}
	return truncateRunes(strings.TrimSpace(s), 200)
}

// spawnReviewer creates the adversarial reviewer for impl's change: a one-shot
// reviewer on the other provider, with its own fresh checkout (provisioned by
// ensureWorkspace, since RoleReviewer needs an isolated workspace) and the diff
// inlined into its goal. It carries the reviewed session id and the diff
// fingerprint in metadata so submit_review and the gate can correlate the verdict.
func (o *Orchestrator) spawnReviewer(ctx context.Context, impl *model.Session, repo, branch, fp string) (*model.Session, error) {
	reviewer := o.otherProvider(impl.Agent)
	meta := model.JSONMap{
		"reviews_session":    impl.ID,
		"review_branch":      branch,
		"review_fingerprint": fp,
		// Inherit the implementer's ACTUAL checkout (its branch with the change
		// applied) instead of a clean tree with the diff pasted into the prompt. The
		// implementer is terminal by review time, so there is no concurrent writer.
		// This is the fix for three problems at once: the diff no longer bloats the
		// launch command (which blew tmux's length cap and took the fleet down), the
		// reviewer can actually build/test the real change, and any fix it commits
		// lands on the branch the PR ships from — no stranded review commits.
		"depends_on": []string{impl.ID},
	}
	// Inherit the implementer's repo source too (for forge ops / fallback).
	for _, k := range []string{"repo", "push_repo", "clone_url", "base_branch"} {
		if v, ok := impl.Metadata[k].(string); ok && v != "" {
			meta[k] = v
		}
	}
	// Project-specific guidance, if the maintainers set any, is given its own
	// clearly-labelled section so the reviewer weights it heavily.
	guidanceSection := ""
	if g := o.reviewGuidanceFor(repo); g != "" {
		guidanceSection = fmt.Sprintf("Project-specific review guidance from the maintainers — weight this heavily:\n%s\n\n", g)
	}
	// Point the reviewer at the change in its own checkout rather than inlining it.
	diffHint := "Run `git diff` against the base branch (and `git log -p`) to see exactly what changed."
	ws, wsErr := o.st.GetWorkspace(impl.WorkspaceID)
	if wsErr == nil && ws != nil && ws.BaseSHA != "" {
		diffHint = fmt.Sprintf("Run `git diff %s..HEAD` and `git log -p %s..HEAD` to see exactly what changed.", ws.BaseSHA, ws.BaseSHA)
	}
	// A review of a named branch has to happen ON that branch. The reviewer
	// inherits this very checkout and may commit fixes that ship with the PR, so
	// leaving HEAD on the implementer's own branch would review the wrong tree and
	// strand any fix on a branch nothing publishes. Switch before the session
	// exists, so the reviewer never observes the old HEAD. Callers serialize
	// named-branch reviews, so nothing else is using the checkout here.
	if wsErr == nil && ws != nil && ws.Path != "" && branch != "" && branch != ws.BranchName {
		if err := o.forgeForWorkspace(ws).CheckoutRef(ctx, ws.Path, branch); err != nil {
			return nil, fmt.Errorf("could not check out %s for review: %w", branch, err)
		}
	}
	goal := fmt.Sprintf(
		"Adversarially review the implementer's change before it ships as a PR.\n\n"+
			"The implementer was given this task:\n%s\n\n"+
			"YOUR CHECKOUT IS THE CHANGE: you are on the implementer's branch with the work "+
			"applied. %s Build and run the relevant tests for real.\n\n"+
			"%s"+
			"Find real problems — bugs, regressions, missed requirements, broken or missing "+
			"tests, security issues — do not rubber-stamp. If you find a clear, contained fix you "+
			"MAY make and commit it on this branch (it will ship with the PR); otherwise report it "+
			"as a finding. When done, call submit_review with verdict %q only if it is genuinely "+
			"ready to ship, or %q with specific, actionable findings (file:line). That tool call is "+
			"how you finish your review.",
		strings.TrimSpace(impl.Goal), diffHint, guidanceSection, reviewApprove, reviewRequestChanges)

	spec := SpawnSpec{
		Role:     model.RoleReviewer,
		Agent:    reviewer,
		Mode:     model.ModeNoninteractive,
		Title:    "Review: " + impl.Title,
		Goal:     goal,
		Metadata: meta,
	}
	var (
		sess *model.Session
		err  error
	)
	if impl.ParentSessionID != "" {
		sess, err = o.SpawnSession(impl.ParentSessionID, spec)
	} else {
		spec.ObjectiveID = impl.ObjectiveID
		sess, err = o.CreateSession(spec)
	}
	if err != nil {
		return nil, err
	}
	o.audit(impl.ObjectiveID, sess.ID, "review_spawned",
		fmt.Sprintf("adversarial review of session %s on provider %s", impl.ID, reviewer),
		model.JSONMap{"reviews_session": impl.ID, "provider": string(reviewer), "same_provider": reviewer == impl.Agent})
	return sess, nil
}

// mcpSubmitReview is the reviewer's submit_review tool: it records the verdict on
// the reviewed session (where the publish gate reads it), then routes — approve
// replays the held publish so the PR opens, request_changes hands the findings to
// the manager and leaves the publish blocked.
func (o *Orchestrator) mcpSubmitReview(ctx context.Context, args map[string]any) (string, error) {
	id := mcp.SessionFromContext(ctx)
	if id == "" {
		return "", fmt.Errorf("no session bound to request")
	}
	reviewer, err := o.st.GetSession(id)
	if err != nil {
		return "", err
	}
	verdict := strings.TrimSpace(mcp.StringArg(args, "verdict"))
	if verdict != reviewApprove && verdict != reviewRequestChanges {
		return "", fmt.Errorf("verdict must be %q or %q", reviewApprove, reviewRequestChanges)
	}
	summary := strings.TrimSpace(mcp.StringArg(args, "summary"))
	if summary == "" {
		return "", fmt.Errorf("summary is required")
	}
	findings := mcp.StringsArg(args, "findings")
	if verdict == reviewRequestChanges && len(findings) == 0 {
		// A rejection with no specifics gives the manager nothing to act on.
		return "", fmt.Errorf("request_changes needs at least one specific finding")
	}

	implID, _ := reviewer.Metadata["reviews_session"].(string)
	fp, _ := reviewer.Metadata["review_fingerprint"].(string)
	if implID == "" {
		return "", fmt.Errorf("this review session is not bound to a reviewed session")
	}
	impl, err := o.st.GetSession(implID)
	if err != nil {
		return "", err
	}
	implWS, _ := o.st.GetWorkspace(impl.WorkspaceID)
	// Which of the implementer's branches this review is bound to. Reviewers
	// spawned before review_branch existed carry none; they can only ever have
	// reviewed the workspace's own branch.
	branch, _ := reviewer.Metadata["review_branch"].(string)
	if branch == "" && implWS != nil {
		branch = implWS.BranchName
	}
	st := readPublishState(impl, branch)
	// The reviewer shares the implementer's checkout and MAY have committed a fix
	// onto the branch. That changes the diff, which would move the fingerprint and
	// make PublishPR reject this very approval as "stale" — spawning an endless
	// re-review. So pin the verdict to the diff AS IT STANDS NOW (post-fix), which
	// is exactly what the publish will ship. It must be measured the same way
	// PublishPR will measure it, so mirror the held spec's branch/base. Falls back
	// to the spawn-time fingerprint if the checkout can't be read.
	if implWS != nil && implWS.Path != "" {
		specBranch, base := "", ""
		if st.Pending != nil {
			specBranch, base = st.Pending.Branch, st.Pending.BaseBranch
		}
		if base == "" {
			base = implWS.BaseRef
		}
		if base == "" {
			base = "main"
		}
		if got, derr := o.publishFingerprint(ctx, o.forgeForWorkspace(implWS), implWS, base, specBranch); derr == nil {
			fp = got
		}
	}

	findingsText := summary
	if len(findings) > 0 {
		var b strings.Builder
		b.WriteString(summary)
		b.WriteString("\n\nFindings:\n")
		for _, f := range findings {
			fmt.Fprintf(&b, "- %s\n", strings.TrimSpace(f))
		}
		findingsText = strings.TrimSpace(b.String())
	}

	// Record the verdict against the reviewed branch so the publish gate can read
	// it. Other branches' held publishes and verdicts are left untouched.
	if err := o.updatePublishState(implID, branch, func(ps *publishState) {
		ps.Verdict = verdict
		ps.Fingerprint = fp
		ps.Findings = findingsText
		ps.ReviewedBy = reviewer.ID
	}); err != nil {
		return "", err
	}
	_ = o.st.CreateArtifact(&model.Artifact{
		ObjectiveID: reviewer.ObjectiveID,
		SessionID:   reviewer.ID,
		Kind:        model.ArtifactReport,
		Title:       fmt.Sprintf("Review (%s): %s", verdict, impl.Title),
		Summary:     findingsText,
		Visibility:  model.VisibilitySecondary,
	})
	// Make the verdict the reviewer's handoff so it shows in the UI / any
	// completion relay. review_submitted also releases the implementer's checkout:
	// the review is decided, so the next branch need not wait for this session to
	// go terminal.
	_, _ = o.st.UpdateSessionRuntime(reviewer.ID, func(s *model.Session) {
		s.HandoffSummary = strings.ToUpper(verdict) + ": " + findingsText
		if s.Metadata == nil {
			s.Metadata = model.JSONMap{}
		}
		s.Metadata["review_submitted"] = true
	})
	o.audit(reviewer.ObjectiveID, reviewer.ID, "review_submitted", verdict,
		model.JSONMap{"reviews_session": implID})

	if verdict == reviewRequestChanges {
		o.steerManagerOf(impl, fmt.Sprintf(
			"Adversarial review REQUESTED CHANGES on session %s (%q). The PR was NOT opened.\n\n%s\n\n"+
				"Address these (steer the implementer with message_session, or spawn a fix), then call publish_pr again.",
			impl.ID, impl.Title, findingsText))
		return "changes requested; the manager has your findings and the PR is held.", nil
	}

	// Approved: replay the held publish so the PR opens now. st was read before the
	// verdict write, which preserves the held intent.
	if st.Pending == nil {
		o.steerManagerOf(impl, fmt.Sprintf(
			"Adversarial review APPROVED session %s (%q). Call publish_pr to ship it.", impl.ID, impl.Title))
		return "approved; the manager has been told it is clear to publish.", nil
	}
	pr, err := o.PublishPR(ctx, impl.ID, *st.Pending)
	if err != nil {
		o.steerManagerOf(impl, fmt.Sprintf(
			"Adversarial review APPROVED session %s (%q), but auto-publish failed: %v. Call publish_pr to retry.",
			impl.ID, impl.Title, err))
		return "approved, but auto-publish failed: " + err.Error(), nil
	}
	o.steerManagerOf(impl, fmt.Sprintf(
		"Adversarial review APPROVED session %s and opened PR #%d: %s", impl.ID, pr.Number, pr.URL))
	return fmt.Sprintf("approved; opened PR #%d.", pr.Number), nil
}

// steerManagerOf delivers a message to the live manager that owns impl.
func (o *Orchestrator) steerManagerOf(impl *model.Session, msg string) {
	if impl == nil || impl.ParentSessionID == "" {
		return
	}
	mgr, err := o.st.GetSession(impl.ParentSessionID)
	if err != nil || mgr.Role != model.RoleManager || mgr.Status.IsTerminal() {
		return
	}
	_ = o.Steer(context.Background(), mgr.ID, msg)
}

// notifyManagerOfReview handles a finished reviewer session. On the happy path
// submit_review already steered the manager, so this only fires when the reviewer
// ended WITHOUT recording a verdict for this run (it crashed or finished without
// submitting) — the manager needs to know the review didn't land so it can retry.
func (o *Orchestrator) notifyManagerOfReview(reviewer, mgr *model.Session, success bool) {
	implID, _ := reviewer.Metadata["reviews_session"].(string)
	impl, _ := o.st.GetSession(implID)
	if success && impl != nil {
		if rb, _ := impl.Metadata["reviewed_by"].(string); rb == reviewer.ID {
			return // submit_review already handled the notification
		}
	}
	title := ""
	if impl != nil {
		title = impl.Title
	}
	o.audit(reviewer.ObjectiveID, mgr.ID, "review_incomplete",
		"reviewer ended without a verdict", model.JSONMap{"reviewer": reviewer.ID, "reviews_session": implID})
	_ = o.Steer(context.Background(), mgr.ID, fmt.Sprintf(
		"The adversarial review of session %s (%q) ended without a verdict. Call publish_pr again to start a fresh review.",
		implID, title))
}
