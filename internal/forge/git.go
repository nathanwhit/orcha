package forge

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/nathanwhit/orcha/internal/exec"
)

// GitForge is a real Forge backed by the `git` and `gh` CLIs. Git handles branch
// pushes and diff detection in a workspace checkout; gh handles repo/PR/comment
// operations against GitHub. Every method shells out — these are the external
// calls the orchestrator deliberately keeps outside DB transactions.
//
// Commands run through Exec, which is the crux for remote targets: a worker's
// checkout lives on its target, and gh is authenticated there, so the forge must
// run git/gh ON THAT TARGET — not on the orchestrator host, where the checkout
// path does not exist. Exec defaults to the local host; OnExecutor rebinds it to
// a workspace's target.
type GitForge struct {
	// GitBin / GHBin allow overriding the executables (default "git"/"gh").
	GitBin string
	GHBin  string
	// Exec runs the commands; nil means the local host.
	Exec exec.Executor
}

// NewGit returns a GitForge using the default git/gh executables on the local
// host.
func NewGit() *GitForge { return &GitForge{GitBin: "git", GHBin: "gh"} }

// OnExecutor returns a copy of the forge that runs its commands on ex (e.g. a
// worker's SSH target). Implements the orchestrator's retargetable forge.
func (g *GitForge) OnExecutor(ex exec.Executor) Forge {
	cp := *g
	cp.Exec = ex
	return &cp
}

func (g *GitForge) executor() exec.Executor {
	if g.Exec != nil {
		return g.Exec
	}
	return exec.NewLocal()
}

func (g *GitForge) gitBin() string {
	if g.GitBin == "" {
		return "git"
	}
	return g.GitBin
}

func (g *GitForge) ghBin() string {
	if g.GHBin == "" {
		return "gh"
	}
	return g.GHBin
}

func (g *GitForge) git(ctx context.Context, dir string, args ...string) (string, error) {
	return exec.Capture(ctx, g.executor(), exec.Command{Name: g.gitBin(), Args: args, Dir: dir})
}

func (g *GitForge) gh(ctx context.Context, args ...string) (string, error) {
	return exec.Capture(ctx, g.executor(), exec.Command{Name: g.ghBin(), Args: args})
}

// RepoExists checks reachability via `gh repo view`.
func (g *GitForge) RepoExists(ctx context.Context, repo string) (bool, error) {
	_, err := g.gh(ctx, "repo", "view", repo, "--json", "name")
	if err != nil {
		// gh exits non-zero for a missing/unauthorized repo; treat as "absent"
		// rather than a hard error so the publish check can report it cleanly.
		if strings.Contains(err.Error(), "Could not resolve") ||
			strings.Contains(err.Error(), "not found") ||
			strings.Contains(err.Error(), "404") {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// HasDiff reports whether the workspace has anything worth publishing: either
// uncommitted working-tree changes, or commits on the current branch that are
// ahead of its base (the remote-tracking upstream, falling back to the remote's
// default branch).
func (g *GitForge) HasDiff(ctx context.Context, workspacePath string) (bool, error) {
	status, err := g.git(ctx, workspacePath, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	if status != "" {
		return true, nil // dirty working tree
	}
	base, err := g.resolveBase(ctx, workspacePath)
	if err != nil || base == "" {
		// No base to compare against (e.g. a brand-new repo): nothing provably
		// publishable beyond a clean tree.
		return false, nil
	}
	count, err := g.git(ctx, workspacePath, "rev-list", "--count", base+"..HEAD")
	if err != nil {
		return false, err
	}
	n, _ := strconv.Atoi(strings.TrimSpace(count))
	return n > 0, nil
}

// Diff returns the workspace's change relative to its base, led by a `--stat`
// summary followed by the full unified patch. Comparing the working tree to the
// base (a two-dot `git diff <base>`) captures both committed and still-uncommitted
// changes, so it reflects everything the worker did. When no base can be resolved
// (e.g. a brand-new repo), it falls back to the uncommitted working-tree diff.
func (g *GitForge) Diff(ctx context.Context, workspacePath string) (string, error) {
	base, err := g.resolveBase(ctx, workspacePath)
	if err != nil {
		base = ""
	}
	target := base
	if target == "" {
		target = "HEAD" // no base: show only what is not yet committed
	}
	stat, err := g.git(ctx, workspacePath, "diff", "--stat", target)
	if err != nil {
		return "", err
	}
	patch, err := g.git(ctx, workspacePath, "diff", target)
	if err != nil {
		return "", err
	}
	out := strings.TrimSpace(stat)
	if p := strings.TrimSpace(patch); p != "" {
		if out != "" {
			out += "\n\n"
		}
		out += p
	}
	return out, nil
}

// DiffRef returns ref's change relative to base, ignoring the working tree.
//
// It resolves base explicitly rather than through resolveBase: that helper
// prefers the *checked-out* branch's upstream, which is the wrong comparison
// point when the caller is publishing some other branch out of this checkout
// (and once a branch has been pushed, its upstream exists — so resolveBase would
// silently diff the branch against itself). The three-dot spec compares ref to
// its merge-base with base, so commits that landed on base afterwards don't show
// up as spurious reversals.
func (g *GitForge) DiffRef(ctx context.Context, workspacePath, base, ref string) (string, error) {
	baseRef := g.baseRefFor(ctx, workspacePath, base)
	if baseRef == "" {
		return "", nil // no base to compare against
	}
	spec := baseRef + "..." + ref
	stat, err := g.git(ctx, workspacePath, "diff", "--stat", spec)
	if err != nil {
		return "", err
	}
	patch, err := g.git(ctx, workspacePath, "diff", spec)
	if err != nil {
		return "", err
	}
	out := strings.TrimSpace(stat)
	if p := strings.TrimSpace(patch); p != "" {
		if out != "" {
			out += "\n\n"
		}
		out += p
	}
	return out, nil
}

// baseRefFor resolves base to a ref that exists in the checkout, preferring the
// remote-tracking copy (origin/main) — what a fresh branch actually forked from
// — over a local branch of the same name, which may be stale or absent.
func (g *GitForge) baseRefFor(ctx context.Context, dir, base string) string {
	if base == "" {
		return ""
	}
	for _, cand := range []string{"origin/" + base, base} {
		if ok, _ := g.RefExists(ctx, dir, cand); ok {
			return cand
		}
	}
	return ""
}

// IsDirty reports whether the working tree has uncommitted changes.
func (g *GitForge) IsDirty(ctx context.Context, workspacePath string) (bool, error) {
	status, err := g.git(ctx, workspacePath, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return status != "", nil
}

// RefExists reports whether ref names a commit in the checkout.
func (g *GitForge) RefExists(ctx context.Context, workspacePath, ref string) (bool, error) {
	if ref == "" {
		return false, nil
	}
	if _, err := g.git(ctx, workspacePath, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
		return false, nil // a non-resolving ref exits non-zero; that's an answer, not a failure
	}
	return true, nil
}

// CheckoutRef switches the workspace to ref.
func (g *GitForge) CheckoutRef(ctx context.Context, workspacePath, ref string) error {
	_, err := g.git(ctx, workspacePath, "checkout", ref)
	return err
}

// CurrentBranch returns the checked-out branch, or "" when HEAD is detached.
func (g *GitForge) CurrentBranch(ctx context.Context, workspacePath string) (string, error) {
	out, err := g.git(ctx, workspacePath, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	out = strings.TrimSpace(out)
	if out == "HEAD" {
		return "", nil // detached
	}
	return out, nil
}

// resolveBase finds a ref to diff the branch against: the current branch's
// upstream if set, else the remote's default branch (origin/HEAD).
func (g *GitForge) resolveBase(ctx context.Context, dir string) (string, error) {
	if up, err := g.git(ctx, dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"); err == nil && up != "" {
		return up, nil
	}
	if head, err := g.git(ctx, dir, "symbolic-ref", "refs/remotes/origin/HEAD"); err == nil && head != "" {
		// e.g. "refs/remotes/origin/main" -> "origin/main"
		return strings.TrimPrefix(head, "refs/remotes/"), nil
	}
	return "", nil
}

// CommitAll is a fallback that stages and commits any changes the agent left
// uncommitted. It uses the checkout's inherited git identity (the user's normal
// author), not a synthetic one. Agents are expected to commit their own work
// with their own message; this only catches leftovers.
func (g *GitForge) CommitAll(ctx context.Context, workspacePath, message string) (bool, error) {
	// Last gate before a pointer reaches a PR: undo any submodule that drifted
	// from its recorded pin so the catch-all `git add -A` below can't sweep an
	// accidental bump into the commit.
	g.restoreSubmodulePins(ctx, workspacePath)
	if _, err := g.git(ctx, workspacePath, "add", "-A"); err != nil {
		return false, err
	}
	// `diff --cached --quiet` exits non-zero when there is something staged.
	if _, err := g.git(ctx, workspacePath, "diff", "--cached", "--quiet"); err == nil {
		return false, nil // nothing to commit (the agent already committed)
	}
	if message == "" {
		message = "Apply changes"
	}
	if _, err := g.git(ctx, workspacePath, "commit", "-m", message); err != nil {
		return false, err
	}
	return true, nil
}

// restoreSubmodulePins resets any submodule whose working checkout has drifted
// from the commit the superproject records back to that commit, so CommitAll's
// `git add -A` cannot sweep an accidental pointer bump into a PR. Workers fixing
// application code never legitimately re-pin a vendored submodule, and a shallow
// `submodule update` can leave one ahead of its pin
// (see workspace.(*Preparer).reconcileSubmodulePins). Best-effort: any failure
// leaves that submodule untouched. An intentional, already-committed submodule
// change is preserved — its commit is the recorded pin, so the checkout matches
// and nothing is reset.
func (g *GitForge) restoreSubmodulePins(ctx context.Context, workspacePath string) {
	out, err := g.git(ctx, workspacePath, "config", "--file", ".gitmodules", "--get-regexp", `^submodule\..*\.path$`)
	if err != nil {
		return // no .gitmodules / no submodules
	}
	for _, line := range strings.Split(out, "\n") {
		key, path, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || path == "" || !strings.HasPrefix(key, "submodule.") {
			continue
		}
		rec, err := g.git(ctx, workspacePath, "rev-parse", "HEAD:"+path)
		if err != nil || rec == "" {
			continue // path isn't a gitlink here
		}
		sub := workspacePath + "/" + path
		cur, err := g.git(ctx, sub, "rev-parse", "HEAD")
		if err != nil || cur == rec {
			continue // not initialized, or already at the pin
		}
		_, _ = g.git(ctx, sub, "checkout", "--detach", "--force", rec)
	}
}

// PushBranch pushes the workspace's branch to origin. force is only set when the
// caller has explicitly chosen and recorded a force push.
func (g *GitForge) PushBranch(ctx context.Context, repo, workspacePath, branch string, force bool) (string, error) {
	args := []string{"push", "origin", branch}
	if force {
		// --force-with-lease is safer than --force: it refuses to clobber
		// unexpected remote updates.
		args = []string{"push", "--force-with-lease", "origin", branch}
	}
	if _, err := g.git(ctx, workspacePath, args...); err != nil {
		return "", err
	}
	// Resolve the pushed head SHA.
	sha, err := g.git(ctx, workspacePath, "rev-parse", branch)
	if err != nil {
		return "", err
	}
	return sha, nil
}

// OpenPR opens a pull request via gh and returns its number/url/head.
func (g *GitForge) OpenPR(ctx context.Context, repo, branch, base, title, body string) (OpenResult, error) {
	out, err := g.gh(ctx, "pr", "create",
		"--repo", repo, "--head", branch, "--base", base,
		"--title", title, "--body", body)
	if err != nil {
		return OpenResult{}, err
	}
	url := lastURL(out)
	num := prNumberFromURL(url)
	res := OpenResult{Number: num, URL: url}
	// Best-effort head SHA from the freshly-created PR.
	if num > 0 {
		if st, err := g.GetPRState(ctx, repo, num); err == nil {
			res.HeadSHA = st.HeadSHA
		}
	}
	return res, nil
}

// EditPR updates an existing PR's title and/or body via gh. Empty fields are
// left untouched; if both are empty it does nothing (no gh call).
func (g *GitForge) EditPR(ctx context.Context, repo string, number int, title, body string) error {
	args := []string{"pr", "edit", strconv.Itoa(number), "--repo", repo}
	if title != "" {
		args = append(args, "--title", title)
	}
	if body != "" {
		args = append(args, "--body", body)
	}
	if len(args) == 4 { // nothing to change beyond the target
		return nil
	}
	_, err := g.gh(ctx, args...)
	return err
}

// GetPRState fetches the PR's status and aggregate checks from gh.
func (g *GitForge) GetPRState(ctx context.Context, repo string, number int) (PRState, error) {
	out, err := g.gh(ctx, "pr", "view", strconv.Itoa(number), "--repo", repo,
		"--json", "number,url,state,isDraft,headRefOid,mergeable,statusCheckRollup")
	if err != nil {
		return PRState{}, err
	}
	var raw struct {
		Number            int    `json:"number"`
		URL               string `json:"url"`
		State             string `json:"state"` // OPEN | CLOSED | MERGED
		IsDraft           bool   `json:"isDraft"`
		HeadRefOid        string `json:"headRefOid"`
		Mergeable         string `json:"mergeable"` // MERGEABLE | CONFLICTING | UNKNOWN
		StatusCheckRollup []struct {
			Status     string `json:"status"`     // QUEUED|IN_PROGRESS|COMPLETED
			Conclusion string `json:"conclusion"` // SUCCESS|FAILURE|...
			State      string `json:"state"`      // SUCCESS|FAILURE|PENDING (statuses)
		} `json:"statusCheckRollup"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return PRState{}, err
	}
	return PRState{
		Number:      raw.Number,
		URL:         raw.URL,
		Status:      ghStatus(raw.State, raw.IsDraft),
		ChecksState: ghChecks(raw.StatusCheckRollup),
		HeadSHA:     raw.HeadRefOid,
		Mergeable:   raw.Mergeable,
	}, nil
}

// FindOpenPR returns the open PR whose head ref is `branch` on `repo`, or nil if
// none. gh pr list matches headRefName, so it finds PRs opened from a fork too.
func (g *GitForge) FindOpenPR(ctx context.Context, repo, branch string) (*PRState, error) {
	out, err := g.gh(ctx, "pr", "list", "--repo", repo, "--head", branch, "--state", "open",
		"--limit", "1", "--json", "number,url,state,isDraft,headRefOid,title,statusCheckRollup")
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Number            int    `json:"number"`
		URL               string `json:"url"`
		State             string `json:"state"`
		IsDraft           bool   `json:"isDraft"`
		HeadRefOid        string `json:"headRefOid"`
		Title             string `json:"title"`
		StatusCheckRollup []struct {
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			State      string `json:"state"`
		} `json:"statusCheckRollup"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	r := raw[0]
	return &PRState{
		Number:      r.Number,
		URL:         r.URL,
		Status:      ghStatus(r.State, r.IsDraft),
		ChecksState: ghChecks(r.StatusCheckRollup),
		HeadSHA:     r.HeadRefOid,
		Title:       r.Title,
	}, nil
}

// Comment posts a PR comment via gh.
func (g *GitForge) Comment(ctx context.Context, repo string, number int, body string) error {
	_, err := g.gh(ctx, "pr", "comment", strconv.Itoa(number), "--repo", repo, "--body", body)
	return err
}

// ListComments returns the PR's issue comments and review bodies via gh.
func (g *GitForge) ListComments(ctx context.Context, repo string, number int) ([]Comment, error) {
	out, err := g.gh(ctx, "pr", "view", strconv.Itoa(number), "--repo", repo, "--json", "comments,reviews")
	if err != nil {
		return nil, err
	}
	var raw struct {
		Comments []struct {
			Author struct {
				Login string `json:"login"`
			} `json:"author"`
			Body string `json:"body"`
			URL  string `json:"url"`
		} `json:"comments"`
		Reviews []struct {
			Author struct {
				Login string `json:"login"`
			} `json:"author"`
			Body        string `json:"body"`
			State       string `json:"state"`
			SubmittedAt string `json:"submittedAt"`
		} `json:"reviews"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return nil, err
	}
	var cs []Comment
	for _, c := range raw.Comments {
		cs = append(cs, Comment{ExternalID: c.URL, Author: c.Author.Login, Body: c.Body, Kind: "issue_comment"})
	}
	for _, r := range raw.Reviews {
		if strings.TrimSpace(r.Body) == "" {
			continue // approvals/empty reviews carry no actionable text
		}
		cs = append(cs, Comment{
			ExternalID: "review:" + r.Author.Login + ":" + r.SubmittedAt,
			Author:     r.Author.Login, Body: r.Body, Kind: "review",
		})
	}
	// Inline review-thread comments (left on specific diff lines) are NOT included
	// in `pr view`'s comments/reviews — they live on the REST pulls/comments
	// endpoint. Fetch them too so line-level code feedback also drives follow-ups.
	// Best-effort: a failure here must not drop the issue/review comments above.
	cs = append(cs, g.listReviewThreadComments(ctx, repo, number)...)
	return cs, nil
}

// listReviewThreadComments returns inline (diff-line) review comments via the
// REST API. Each carries its file:line so the follow-up knows where the request
// applies. Returns nil on any error — the caller treats inline comments as a
// best-effort enrichment over the top-level comments.
func (g *GitForge) listReviewThreadComments(ctx context.Context, repo string, number int) []Comment {
	out, err := g.gh(ctx, "api",
		"repos/"+repo+"/pulls/"+strconv.Itoa(number)+"/comments?per_page=100",
		"-H", "Accept: application/vnd.github+json")
	if err != nil {
		return nil
	}
	var raw []struct {
		User struct {
			Login string `json:"login"`
		} `json:"user"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		Path    string `json:"path"`
		Line    int    `json:"line"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return nil
	}
	var cs []Comment
	for _, c := range raw {
		if strings.TrimSpace(c.Body) == "" {
			continue
		}
		body := c.Body
		if c.Path != "" {
			loc := c.Path
			if c.Line > 0 {
				loc += ":" + strconv.Itoa(c.Line)
			}
			body = "On " + loc + ":\n" + body
		}
		cs = append(cs, Comment{
			ExternalID: c.HTMLURL, Author: c.User.Login, Body: body, Kind: "review_comment",
		})
	}
	return cs
}

// ---- helpers ----

func ghStatus(state string, isDraft bool) string {
	switch strings.ToUpper(state) {
	case "MERGED":
		return "merged"
	case "CLOSED":
		return "closed"
	default:
		if isDraft {
			return "draft"
		}
		return "open"
	}
}

func ghChecks(rollup []struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	State      string `json:"state"`
}) string {
	if len(rollup) == 0 {
		return "unknown"
	}
	anyPending, anyFailing := false, false
	for _, c := range rollup {
		// Check runs use Status/Conclusion; commit statuses use State.
		concl := strings.ToUpper(c.Conclusion)
		st := strings.ToUpper(c.Status)
		state := strings.ToUpper(c.State)
		switch {
		case concl == "FAILURE" || concl == "TIMED_OUT" || concl == "CANCELLED" || state == "FAILURE" || state == "ERROR":
			anyFailing = true
		case st != "" && st != "COMPLETED":
			anyPending = true
		case state == "PENDING":
			anyPending = true
		}
	}
	switch {
	case anyFailing:
		return "failing"
	case anyPending:
		return "pending"
	default:
		return "passing"
	}
}

// lastURL returns the last whitespace-separated token that looks like a URL.
func lastURL(out string) string {
	fields := strings.Fields(out)
	for i := len(fields) - 1; i >= 0; i-- {
		if strings.HasPrefix(fields[i], "http://") || strings.HasPrefix(fields[i], "https://") {
			return fields[i]
		}
	}
	return strings.TrimSpace(out)
}

// prNumberFromURL extracts the trailing number from a .../pull/<n> URL.
func prNumberFromURL(url string) int {
	url = strings.TrimRight(url, "/")
	i := strings.LastIndex(url, "/")
	if i < 0 {
		return 0
	}
	n, _ := strconv.Atoi(url[i+1:])
	return n
}

// Ensure GitForge satisfies the Forge interface.
var _ Forge = (*GitForge)(nil)
