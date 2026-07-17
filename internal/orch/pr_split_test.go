package orch

import (
	"context"
	"strings"
	"testing"

	"github.com/nathanwhit/orcha/internal/mcp"
	"github.com/nathanwhit/orcha/internal/model"
)

// implWS returns a session's workspace.
func implWS(t *testing.T, o *Orchestrator, implID string) *model.Workspace {
	t.Helper()
	s, err := o.st.GetSession(implID)
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	ws, err := o.st.GetWorkspace(s.WorkspaceID)
	if err != nil {
		t.Fatalf("workspace: %v", err)
	}
	return ws
}

// The point of the whole feature: one session's checkout ships two focused PRs.
// Before this, a second PR meant a second session, which meant a second checkout
// — and on a repo like deno that is a multi-hour cold build for what is really
// two `git branch` calls in a tree that already has the commits.
func TestPublishPR_NamedBranchesShipSeparatePRsFromOneCheckout(t *testing.T) {
	o, obj, _, impl, f := reviewGateFixture(t, false)
	ws := implWS(t, o, impl.ID)
	f.SetRefDiff(ws.Path, "split-a", "DIFF-A")
	f.SetRefDiff(ws.Path, "split-b", "DIFF-B")

	prA, err := o.PublishPR(context.Background(), impl.ID, PublishSpec{Title: "a", Body: "ba", Branch: "split-a"})
	if err != nil {
		t.Fatalf("publish split-a: %v", err)
	}
	prB, err := o.PublishPR(context.Background(), impl.ID, PublishSpec{Title: "b", Body: "bb", Branch: "split-b"})
	if err != nil {
		t.Fatalf("publish split-b: %v", err)
	}

	if prA.Branch != "split-a" || prB.Branch != "split-b" {
		t.Fatalf("PR branches = %q/%q, want split-a/split-b", prA.Branch, prB.Branch)
	}
	if prA.Number == prB.Number {
		t.Fatal("the two branches must open distinct PRs")
	}
	// Both pushes come out of the one checkout.
	if len(f.Pushes) != 2 {
		t.Fatalf("pushes = %d, want 2", len(f.Pushes))
	}
	for _, p := range f.Pushes {
		if p.WorkspacePath != ws.Path {
			t.Fatalf("push from %q, want the session's own checkout %q", p.WorkspacePath, ws.Path)
		}
	}
	if f.Pushes[0].Branch != "split-a" || f.Pushes[1].Branch != "split-b" {
		t.Fatalf("pushed branches = %q/%q, want split-a/split-b", f.Pushes[0].Branch, f.Pushes[1].Branch)
	}
	// No extra checkout was provisioned — that is the cost this exists to avoid.
	all, _ := o.st.ListWorkspacesByObjective(obj.ID)
	if len(all) != 1 {
		t.Fatalf("workspaces = %d, want 1: a named-branch publish must not provision a checkout", len(all))
	}
}

// A named branch ships what is committed on it. Sweeping the working tree in with
// CommitAll would attach it to whatever is checked out — which for a named branch
// is very likely not that branch.
func TestPublishPR_NamedBranchDoesNotCommitTheWorkingTree(t *testing.T) {
	o, _, _, impl, f := reviewGateFixture(t, false)
	ws := implWS(t, o, impl.ID)
	f.SetRefDiff(ws.Path, "split-a", "DIFF-A")

	if _, err := o.PublishPR(context.Background(), impl.ID, PublishSpec{
		Title: "a", Body: "b", CommitMessage: "should not be used", Branch: "split-a"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if len(f.Commits) != 0 {
		t.Fatalf("named-branch publish must not commit the working tree, got %v", f.Commits)
	}
}

// Uncommitted work is the manager's signal that it has not finished splitting.
// Publishing anyway would silently drop it from every PR.
func TestPublishPR_NamedBranchRejectsDirtyCheckout(t *testing.T) {
	o, _, _, impl, f := reviewGateFixture(t, false)
	ws := implWS(t, o, impl.ID)
	f.SetRefDiff(ws.Path, "split-a", "DIFF-A")
	f.SetDirty(ws.Path, true)

	_, err := o.PublishPR(context.Background(), impl.ID, PublishSpec{Title: "a", Body: "b", Branch: "split-a"})
	if err == nil {
		t.Fatal("publishing a named branch from a dirty checkout must fail")
	}
	if !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("error should name the dirty tree, got: %v", err)
	}
	if len(f.Pushes) != 0 {
		t.Fatal("nothing may be pushed when the tree is dirty")
	}
}

func TestPublishPR_NamedBranchMustExist(t *testing.T) {
	o, _, _, impl, f := reviewGateFixture(t, false)
	ws := implWS(t, o, impl.ID)
	f.SetRefExists(ws.Path, "typo-branch", false)

	_, err := o.PublishPR(context.Background(), impl.ID, PublishSpec{Title: "a", Body: "b", Branch: "typo-branch"})
	if err == nil {
		t.Fatal("publishing a branch that does not exist must fail")
	}
	if !strings.Contains(err.Error(), "typo-branch") {
		t.Fatalf("error should name the missing branch, got: %v", err)
	}
	if len(f.Pushes) != 0 {
		t.Fatal("nothing may be pushed for a missing branch")
	}
}

// An empty branch would open a PR with no changes.
func TestPublishPR_NamedBranchWithNoChangesIsRejected(t *testing.T) {
	o, _, _, impl, f := reviewGateFixture(t, false)
	ws := implWS(t, o, impl.ID)
	f.SetRefDiff(ws.Path, "empty", "")

	_, err := o.PublishPR(context.Background(), impl.ID, PublishSpec{Title: "a", Body: "b", Branch: "empty"})
	if err == nil {
		t.Fatal("publishing a branch with no changes against base must fail")
	}
	if len(f.Pushes) != 0 {
		t.Fatal("nothing may be pushed for an empty branch")
	}
}

// The bug a single flat publish slot would cause: two branches under review, and
// the first approval replays the SECOND branch's held spec — opening the wrong
// PR. Each branch must carry its own verdict, fingerprint and intent.
func TestReviewGate_PerBranchVerdictsDoNotCrossTalk(t *testing.T) {
	o, obj, _, impl, f := reviewGateFixture(t, true)
	ws := implWS(t, o, impl.ID)
	f.SetRefDiff(ws.Path, "split-a", "DIFF-A")
	f.SetRefDiff(ws.Path, "split-b", "DIFF-B")

	// Publishing split-a opens a review and holds the PR.
	if _, err := o.PublishPR(context.Background(), impl.ID, PublishSpec{
		Title: "PR A", Body: "body A", Branch: "split-a"}); err == nil {
		t.Fatal("first publish should be held for review")
	}
	rvs := reviewersFor(o, obj.ID)
	if len(rvs) != 1 {
		t.Fatalf("reviewers = %d, want 1", len(rvs))
	}
	rvA := rvs[0]
	if b, _ := rvA.Metadata["review_branch"].(string); b != "split-a" {
		t.Fatalf("reviewer bound to branch %q, want split-a", b)
	}
	// The reviewer inherits this checkout, so it must be put ON the branch it is
	// reviewing — otherwise it reviews the wrong tree and any fix it commits is
	// stranded on a branch nothing publishes.
	if len(f.Checkouts) != 1 || f.Checkouts[0].Ref != "split-a" || f.Checkouts[0].WorkspacePath != ws.Path {
		t.Fatalf("reviewer should be checked out onto split-a in %q, got %v", ws.Path, f.Checkouts)
	}

	// split-b cannot start while split-a's reviewer holds the checkout.
	_, err := o.PublishPR(context.Background(), impl.ID, PublishSpec{
		Title: "PR B", Body: "body B", Branch: "split-b"})
	if err == nil {
		t.Fatal("a second named-branch publish must be held while a review holds the checkout")
	}
	if rs := reviewersFor(o, obj.ID); len(rs) != 1 {
		t.Fatalf("no second reviewer may spawn while one holds the checkout, got %d", len(rs))
	}

	// split-a's approval must open split-a's PR, with split-a's title/body.
	ctx := mcp.WithSession(context.Background(), rvA.ID)
	if _, err := o.mcpSubmitReview(ctx, map[string]any{
		"verdict": reviewApprove, "summary": "lgtm"}); err != nil {
		t.Fatalf("submit_review: %v", err)
	}
	prs, _ := o.st.ListPRsByObjective(obj.ID)
	if len(prs) != 1 {
		t.Fatalf("PRs = %d, want 1", len(prs))
	}
	if prs[0].Branch != "split-a" || prs[0].Title != "PR A" {
		t.Fatalf("approval of split-a opened %q/%q, want split-a/\"PR A\"", prs[0].Branch, prs[0].Title)
	}

	// split-b is untouched by split-a's verdict: it still needs its own review.
	gotImpl, _ := o.st.GetSession(impl.ID)
	if v := readPublishState(gotImpl, "split-b").Verdict; v != "" {
		t.Fatalf("split-b picked up a verdict from split-a's review: %q", v)
	}
	if v := readPublishState(gotImpl, "split-a").Verdict; v != reviewApprove {
		t.Fatalf("split-a verdict = %q, want %q", v, reviewApprove)
	}
	// With split-a's reviewer terminal, split-b can now get its own review.
	if _, err := o.PublishPR(context.Background(), impl.ID, PublishSpec{
		Title: "PR B", Body: "body B", Branch: "split-b"}); err == nil {
		t.Fatal("split-b should be held for its own review")
	}
	if rs := reviewersFor(o, obj.ID); len(rs) != 2 {
		t.Fatalf("split-b should get its own reviewer, got %d reviewers", len(rs))
	}
}

// The default path must keep fingerprinting the working tree: CommitAll has not
// run at gate time, so uncommitted work still has to count.
func TestReviewGate_DefaultPathStillFingerprintsWorkingTree(t *testing.T) {
	o, obj, _, impl, f := reviewGateFixture(t, true)
	ws := implWS(t, o, impl.ID)

	if _, err := o.PublishPR(context.Background(), impl.ID, PublishSpec{Title: "t", Body: "b"}); err == nil {
		t.Fatal("first publish should be held")
	}
	rvs := reviewersFor(o, obj.ID)
	if len(rvs) != 1 {
		t.Fatalf("reviewers = %d, want 1", len(rvs))
	}
	if fp, _ := rvs[0].Metadata["review_fingerprint"].(string); fp != diffFingerprint("DIFF-V1") {
		t.Fatalf("default path must fingerprint the working-tree diff, got %q", fp)
	}
	// Its state is held under the workspace's own branch.
	gotImpl, _ := o.st.GetSession(impl.ID)
	if ps := readPublishState(gotImpl, ws.BranchName); ps.Pending == nil {
		t.Fatal("default publish intent should be held under the workspace branch")
	}
	// No branch switching happens on the default path.
	if len(f.Checkouts) != 0 {
		t.Fatalf("default path must not switch branches, got %v", f.Checkouts)
	}
	_ = obj
}

// Publishing a named branch moves the checkout's HEAD (the reviewer has to be on
// the branch it reviews). A later default publish would then commit the working
// tree onto that branch while pushing the session's own — silently shipping a PR
// without the work. It must refuse instead.
func TestPublishPR_DefaultPathRefusesWhenHeadMovedOff(t *testing.T) {
	o, _, _, impl, f := reviewGateFixture(t, false)
	ws := implWS(t, o, impl.ID)
	f.SetCurrentBranch(ws.Path, "split-a") // a named-branch review left HEAD here

	_, err := o.PublishPR(context.Background(), impl.ID, PublishSpec{Title: "t", Body: "b"})
	if err == nil {
		t.Fatal("default publish must refuse when HEAD is not the session's branch")
	}
	if !strings.Contains(err.Error(), "split-a") || !strings.Contains(err.Error(), ws.BranchName) {
		t.Fatalf("error should name both branches, got: %v", err)
	}
	if len(f.Commits) != 0 || len(f.Pushes) != 0 {
		t.Fatal("nothing may be committed or pushed when HEAD disagrees")
	}
}
