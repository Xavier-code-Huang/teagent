package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"teagent/internal/git"
	"teagent/internal/gitea"
	"teagent/internal/llm"
	tlog "teagent/internal/log"
)

// DevAgent: picks ready-dev issues, implements changes, opens PRs.
type DevAgent struct{ *Deps }

func (a *DevAgent) Name() string { return a.Self.Name }
func (a *DevAgent) Role() string { return "dev" }

func (a *DevAgent) Tick(ctx context.Context) error {
	for _, repo := range a.ActiveRepos() {
		if a.IsMetaRepo(repo) {
			continue
		}
		if _, err := a.Gitea.EnsureLabels(repo); err != nil {
			tlog.Warnf(a.Name(), "labels %s: %v", repo, err)
			continue
		}
		if err := a.tickRepo(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "repo %s: %v", repo, err)
		}
		if err := a.tickReworkPRs(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "rework %s: %v", repo, err)
		}
	}
	return nil
}

// tickReworkPRs scans open PRs flagged `review-failed` and reworks them: read
// SA's latest review feedback for the current PR head, feed it into the dev
// implement prompt, force-push to the same branch, then drop `review-failed`
// so the PR re-enters SA's queue. Linked issue keeps `in-dev` throughout —
// the `review-failed` PR label is the only routing signal.
func (a *DevAgent) tickReworkPRs(ctx context.Context, repo string) error {
	prs, err := a.Gitea.ListOpenPRs(repo)
	if err != nil {
		return err
	}
	flagged := 0
	mine := 0
	for _, pr := range prs {
		if !hasLabelInPR(pr, "review-failed") {
			continue
		}
		flagged++
		if pr.User.Login != a.Gitea.User() {
			tlog.Infof(a.Name(), "rework: skip %s#%d (author=%s, not me=%s)",
				repo, pr.Number, pr.User.Login, a.Gitea.User())
			continue
		}
		mine++
		if err := a.reworkOne(ctx, repo, pr); err != nil {
			tlog.Warnf(a.Name(), "rework %s#%d: %v", repo, pr.Number, err)
		}
	}
	if flagged > 0 || mine > 0 {
		tlog.Infof(a.Name(), "rework scan %s: %d open PRs, %d review-failed, %d mine",
			repo, len(prs), flagged, mine)
	}
	return nil
}

func (a *DevAgent) reworkOne(ctx context.Context, repo string, pr gitea.PullRequest) error {
	// Find the linked issue from "Implements <repo>#<num>" in PR body.
	m := implementsRefRe.FindStringSubmatch(pr.Body)
	if len(m) != 3 {
		return fmt.Errorf("no Implements ref in PR body")
	}
	issueRepo := m[1]
	issueNum, _ := strconvAtoi(m[2])
	is, err := a.Gitea.GetIssue(issueRepo, int64(issueNum))
	if err != nil {
		return fmt.Errorf("get issue: %w", err)
	}

	// Escalation gate: count how many times we've successfully reworked this
	// PR before. After 3 prior attempts that still came back review-failed,
	// the loop is unlikely to converge on its own — common root causes are
	// flaky/broken CI infra (e.g. runner network conflict), SA feedback
	// drifting from the actual diff, or a task definition that is wrong.
	// Hand off to a human instead of burning more LLM cycles.
	prCmts, err := a.Gitea.ListComments(repo, pr.Number)
	if err != nil {
		return fmt.Errorf("list pr comments: %w", err)
	}
	reworks := 0
	for _, c := range prCmts {
		if strings.Contains(c.Body, reworkAttemptMarkerKind) {
			reworks++
		}
	}
	if reworks >= 3 {
		a.escalateRework(repo, pr, issueRepo, is, reworks)
		return nil
	}

	// Pull SA's latest review for the current PR head SHA.
	feedback, err := a.collectReviewFeedback(repo, pr)
	if err != nil {
		return err
	}
	if strings.TrimSpace(feedback) == "" {
		// No SA feedback for current SHA yet (race: label set but comment not
		// posted yet). Wait for the next tick.
		return nil
	}

	// Content-hash gate: if we already ran the rework LLM on this exact head
	// SHA + feedback in a prior tick (and the call produced no diff, so
	// `review-failed` is still set), don't re-run — same inputs would yield
	// the same "no diff" outcome. The marker is invalidated automatically
	// when SA posts a new feedback comment for this SHA, or when a fresh
	// commit shifts head_sha. Only the no-diff branch writes this marker;
	// successful reworks rely on the SHA changing to invalidate.
	reworkSha := ContentHash("dev-rework", pr.Head.Sha, feedback)
	if gitea.HasProcessedMarker(prCmts, "dev-rework-noop", reworkSha, a.Self.Name) {
		tlog.Infof(a.Name(), "rework %s#%d: skip — already ran LLM on head=%s+feedback (no diff last time)",
			repo, pr.Number, pr.Head.Sha)
		return nil
	}
	// If CI failed for this SHA, append a structured summary to the feedback.
	// SA's review may say "CI failed" but hides specifics; without concrete
	// failed-step names the LLM tends to rewrite app code blindly when the
	// real bug is in `.gitea/workflows/ci.yml`.
	if cs, err := a.Gitea.CombinedCommitStatus(repo, pr.Head.Sha); err == nil && cs != nil {
		switch cs.State {
		case "failure", "error":
			var b strings.Builder
			b.WriteString("\n\n## CI 当前 SHA 的失败摘要\n\n")
			b.WriteString(fmt.Sprintf("`combined_status.state = %s`\n", cs.State))
			fails := 0
			for _, s := range cs.Statuses {
				if s.State == "failure" || s.State == "error" {
					b.WriteString(fmt.Sprintf("- ❌ `%s` (state=%s)\n", s.Context, s.State))
					fails++
				}
			}
			if fails == 0 {
				b.WriteString("（无具体 statuses 子项；汇总状态本身已 failure）\n")
			}
			b.WriteString("\n**强烈提示**：先 Read `.gitea/workflows/ci.yml`，对照失败的 step 名字检查 workflow 配置（checkout / env / 依赖安装 / 缺失变量），再用 `tea actions runs list --repo " + repo + " --output json` + `tea actions runs logs --repo " + repo + " <id>` 读真实日志。**不要看到 CI 失败就重写业务代码——大概率是 ci.yml 的问题。**\n")
			feedback += b.String()
		}
	}

	codeRepo := repo
	base := pr.Base.Ref
	branch := pr.Head.Ref

	ws := git.New(a.Cfg.ReposDir, a.Self.Name, a.Self.GitSSHKey, a.Self.GitAuthor, a.Cfg.Gitea.SSHHost)
	dir, err := ws.EnsureClone(ctx, codeRepo, base)
	if err != nil {
		return err
	}
	// Recreate the PR branch from base (idempotent: matches first-pass behavior).
	if err := ws.CreateBranch(ctx, dir, branch, base); err != nil {
		return err
	}

	prompt, err := a.LLM.LoadPrompt("dev_implement", map[string]string{
		"ISSUE_NUM":       fmt.Sprint(is.Number),
		"ISSUE_REPO":      issueRepo,
		"CODE_REPO":       codeRepo,
		"BRANCH":          branch,
		"BASE":            base,
		"TITLE":           is.Title,
		"BODY":            is.Body,
		"WORKDIR":         dir,
		"REVIEW_FEEDBACK": feedback,
		"TEST_FAILURE":    "",
	})
	if err != nil {
		return err
	}
	if _, _, err := a.LLM.Call(ctx, a.CallOptsExt(llm.CallOpts{
		WorkDir:        dir,
		PermissionMode: "bypassPermissions",
		Stdin:          prompt,
		OutputFormat:   "json",
	})); err != nil {
		return err
	}
	// Defensive: Claude may have done `git checkout -b` despite the prompt
	// forbidding it, leaving HEAD on a renegade branch. Re-pin to `branch`
	// preserving working-tree edits before commit/push.
	if prev, err := ws.PinBranch(ctx, dir, branch, base); err != nil {
		return fmt.Errorf("pin branch: %w", err)
	} else if prev != "" {
		tlog.Warnf(a.Name(), "rework %s#%d: LLM left HEAD on %q; re-pinned to %q",
			repo, pr.Number, prev, branch)
	}
	msg := fmt.Sprintf("rework: %s\n\nAddresses SA review feedback on PR #%d.\nRefs: %s#%d\nAgent: %s",
		is.Title, pr.Number, issueRepo, is.Number, a.Self.Name)
	committed, err := ws.CommitAll(ctx, dir, msg)
	if err != nil {
		return err
	}
	if !committed {
		tlog.Infof(a.Name(), "rework %s#%d: LLM produced no diff", repo, pr.Number)
		// Mark this (head SHA, feedback) input as "already tried, no progress"
		// so the next Dev tick (5min cadence) skips re-running the same prompt
		// instead of burning tokens for an identical no-diff outcome.
		_, _ = a.Gitea.Comment(repo, pr.Number,
			gitea.MakeProcessedMarker("dev-rework-noop", reworkSha, a.Self.Name))
		return nil
	}
	if err := ws.Push(ctx, dir, branch); err != nil {
		return err
	}
	// Drop review-failed so SA picks the new SHA up cleanly. Don't touch
	// need-review — SA will add it back on approve.
	labels, _ := a.Gitea.EnsureLabels(repo)
	if id, ok := labels["review-failed"]; ok {
		_ = a.Gitea.RemoveLabel(repo, pr.Number, id)
	}
	// Record this rework so a future tick can count attempts and escalate
	// once the count crosses the threshold above.
	marker := fmt.Sprintf("%s pr=%d agent=%s attempt=%d -->",
		reworkAttemptMarkerOpen, pr.Number, a.Self.Name, reworks+1)
	_, _ = a.Gitea.Comment(repo, pr.Number, marker)
	tlog.Infof(a.Name(), "reworked %s#%d (issue %s#%d, attempt=%d)", repo, pr.Number, issueRepo, issueNum, reworks+1)
	return nil
}

// reworkAttemptMarker* — see reworkOne's escalation gate. The "kind=" string
// is what we count; the "open" form is what we write so future grep'ing for
// the kind keeps finding it.
const (
	reworkAttemptMarkerKind = "kind=rework-attempt"
	reworkAttemptMarkerOpen = "<!-- teagent-event kind=rework-attempt"
)

// escalateRework moves a PR + its linked issue to need-human after too many
// failed rework cycles. Drops review-failed from the PR (so SA stops
// re-triggering this path), labels both PR and issue need-human, and posts
// an explanatory marker comment.
func (a *DevAgent) escalateRework(repo string, pr gitea.PullRequest, issueRepo string, is *gitea.Issue, attempts int) {
	prLabels, _ := a.Gitea.EnsureLabels(repo)
	if id, ok := prLabels["review-failed"]; ok {
		_ = a.Gitea.RemoveLabel(repo, pr.Number, id)
	}
	if id, ok := prLabels["need-human"]; ok {
		_ = a.Gitea.AddLabels(repo, pr.Number, []int64{id})
	}
	if is != nil {
		issueLabels := prLabels
		if issueRepo != repo {
			issueLabels, _ = a.Gitea.EnsureLabels(issueRepo)
		}
		if id, ok := issueLabels["need-human"]; ok {
			_ = a.Gitea.AddLabels(issueRepo, is.Number, []int64{id})
		}
	}
	marker := fmt.Sprintf("<!-- teagent-event kind=rework-escalate pr=%d agent=%s attempts=%d -->", pr.Number, a.Self.Name, attempts)
	body := fmt.Sprintf("%s\n\n本 PR 已 rework %d 次仍未通过 SA review，转交人工。\n\n常见根因（人工 review 时优先排查）：\n- CI 基础设施故障（runner 网络/磁盘/镜像源不可达，反复同位置失败）\n- SA review 反馈和代码实际问题脱节（LLM 在两个错误描述之间来回改）\n- 任务定义本身有误，需要重新切分", marker, attempts)
	_, _ = a.Gitea.Comment(repo, pr.Number, body)
	tlog.Warnf(a.Name(), "rework escalate %s#%d after %d attempts", repo, pr.Number, attempts)
}

// collectReviewFeedback returns SA's overall_comment + per-file comments from
// the latest review marker that matches the PR's current head SHA.
//
// SA posts via either CreatePRReview (→ /pulls/N/reviews) or, on fallback,
// Comment (→ /issues/N/comments). Check both surfaces; either may carry the
// marker text.
func (a *DevAgent) collectReviewFeedback(repo string, pr gitea.PullRequest) (string, error) {
	check := func(body string) (string, bool) {
		if !strings.HasPrefix(body, gitea.MarkerPrefix) {
			return "", false
		}
		if !strings.Contains(body, "sha="+pr.Head.Sha) {
			return "", false
		}
		nl := strings.Index(body, "\n")
		if nl < 0 {
			return "", true
		}
		return strings.TrimSpace(body[nl:]), true
	}
	// PR reviews (primary surface).
	if revs, err := a.Gitea.ListPRReviews(repo, pr.Number); err == nil {
		for i := len(revs) - 1; i >= 0; i-- {
			if fb, ok := check(revs[i].Body); ok {
				return fb, nil
			}
		}
	}
	// Issue comments (fallback path used when CreatePRReview failed).
	cms, err := a.Gitea.ListComments(repo, pr.Number)
	if err != nil {
		return "", err
	}
	for i := len(cms) - 1; i >= 0; i-- {
		if fb, ok := check(cms[i].Body); ok {
			return fb, nil
		}
	}
	return "", nil
}

// implementsRefRe matches "Implements <owner>/<name>#<num>" in PR bodies.
var implementsRefRe = regexp.MustCompile(`Implements\s+([\w.\-]+/[\w.\-]+)#(\d+)`)

func (a *DevAgent) tickRepo(ctx context.Context, repo string) error {
	candidates, err := a.Gitea.SearchIssuesByLabel(repo, []string{"ready-dev"}, false)
	if err != nil {
		return err
	}
	yields := map[string]string{} // issue ref -> winner agent
	claimed := 0
	for _, is := range candidates {
		if is.PullRequest != nil {
			continue
		}
		// Belt-and-suspenders: SearchIssuesByLabel has historically returned
		// the wrong set when label name→ID resolution fails (Gitea ignores
		// an unrecognized labels= filter and dumps every open issue). That
		// once put the `pm-status` sticky into Dev's candidate list.
		// Re-check the label is actually present on the issue body we got
		// before sinking an LLM call into it.
		if !is.HasLabel("ready-dev") {
			continue
		}
		// Skip issues Dev escalated to SA for spec rewrite. The label means
		// "DESIGN.md is wrong, don't try to implement until SA respecs" —
		// SA's handleRedesigns drops the label once it decides.
		if is.HasLabel("need-redesign") {
			continue
		}
		// Sticky / role-internal issues never become Dev work, regardless
		// of any other label they accidentally carry.
		if is.HasLabel("pm-status") || is.HasLabel("liveness-alert") {
			continue
		}
		// We don't pre-filter on is.Assignee — it's not authoritative under
		// concurrent claims (Gitea PATCH /issues is not strict first-writer-
		// wins on the assignees array). claim() arbitrates by marker.
		ok, winner := a.tryClaim(repo, is)
		if !ok {
			if winner != "" && winner != a.Self.Name {
				yields[fmt.Sprintf("%s#%d", repo, is.Number)] = winner
			}
			continue
		}
		claimed++
		if err := a.implement(ctx, repo, is); err != nil {
			tlog.Errorf(a.Name(), "implement %s#%d: %v", repo, is.Number, err)
			a.bumpAttempts(repo, is, err.Error())
			if errors.Is(err, llm.ErrCooldown) {
				return err // bubble up; Loop classifies & sets cooldown duration
			}
		}
	}
	// Summary: always emitted so dev2-style silent ticks are visible. The
	// per-issue yield list is the diagnostic key — without it, "dev silent"
	// is indistinguishable from "dev not running".
	if len(candidates) > 0 || claimed > 0 {
		yieldStr := ""
		if len(yields) > 0 {
			parts := make([]string, 0, len(yields))
			for ref, w := range yields {
				parts = append(parts, fmt.Sprintf("%s→%s", ref, w))
			}
			yieldStr = " yielded=[" + strings.Join(parts, " ") + "]"
		}
		tlog.Infof(a.Name(), "tickRepo %s: candidates=%d claimed=%d%s", repo, len(candidates), claimed, yieldStr)
	}
	return nil
}

// claim asserts ownership of an issue. Gitea's PATCH /issues is not strict
// first-write-wins on `assignees`, so two devs ticking concurrently can both
// "succeed" — and then both burn LLM cycles before fighting on git push.
// To arbitrate, every claim posts a `claim-<N>` marker comment and then
// re-reads comments: the earliest marker (lowest comment ID) wins, the
// rest yield. This runs even when we already appear assigned, so a late
// entrant can't displace an in-progress claim and the converged outcome
// is deterministic across ticks.
func (a *DevAgent) claim(repo string, is gitea.Issue) bool {
	ok, _ := a.tryClaim(repo, is)
	return ok
}

// tryClaim is claim() that also returns the winning agent name when we
// yield. Caller (tickRepo) aggregates yields into a tick summary so silent
// skips are still observable without per-issue log spam.
func (a *DevAgent) tryClaim(repo string, is gitea.Issue) (bool, string) {
	cmts, err := a.Gitea.ListComments(repo, is.Number)
	if err != nil {
		tlog.Warnf(a.Name(), "claim list %s#%d: %v", repo, is.Number, err)
		return false, ""
	}
	if winner := earliestClaimAgent(cmts, is.Number); winner != "" {
		if winner == a.Self.Name {
			return true, winner
		}
		return false, winner
	}
	// No marker yet — race in. EditIssue is best-effort (decorative);
	// the comment marker is the real ballot.
	assignees := []string{a.Gitea.User()}
	if err := a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{Assignees: &assignees}); err != nil {
		tlog.Warnf(a.Name(), "claim %s#%d: %v", repo, is.Number, err)
		return false, ""
	}
	marker := gitea.MakeMarker(fmt.Sprintf("claim-%d", is.Number), a.Self.Name)
	if _, err := a.Gitea.Comment(repo, is.Number, fmt.Sprintf("%s\n\n_claimed by `%s`_", marker, a.Self.Name)); err != nil {
		tlog.Warnf(a.Name(), "claim comment %s#%d: %v", repo, is.Number, err)
		return false, ""
	}
	// Re-read to detect a concurrent claim that beat ours by ID.
	cmts2, err := a.Gitea.ListComments(repo, is.Number)
	if err != nil {
		tlog.Warnf(a.Name(), "claim re-arbitrate %s#%d: %v", repo, is.Number, err)
		return false, ""
	}
	if w := earliestClaimAgent(cmts2, is.Number); w != "" && w != a.Self.Name {
		tlog.Infof(a.Name(), "claim %s#%d: yielding to %s (concurrent claim won)", repo, is.Number, w)
		return false, w
	}
	return true, a.Self.Name
}

// earliestClaimAgent returns the agent name from the lowest-ID claim-<N>
// marker in cmts, or "" if no marker is present. Comment IDs are assigned
// monotonically by Gitea, so lowest ID = first writer.
func earliestClaimAgent(cmts []gitea.Comment, num int64) string {
	needle := fmt.Sprintf("sha=claim-%d", num)
	var bestID int64
	var bestAgent string
	for _, c := range cmts {
		if !strings.HasPrefix(c.Body, gitea.MarkerPrefix) {
			continue
		}
		if !strings.Contains(c.Body, needle) {
			continue
		}
		agent := gitea.ParseMarkerField(c.Body, "agent=")
		if agent == "" {
			continue
		}
		if bestID == 0 || c.ID < bestID {
			bestID = c.ID
			bestAgent = agent
		}
	}
	return bestAgent
}

func (a *DevAgent) bumpAttempts(repo string, is gitea.Issue, reason string) {
	f := gitea.ParseIssueFields(is.Body)
	f.Attempts++
	body := f.Render()
	_ = a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{Body: &body})
	if f.Attempts >= 3 {
		labels, _ := a.Gitea.EnsureLabels(repo)
		ids := []int64{}
		if id := labels["need-human"]; id != 0 {
			ids = append(ids, id)
		}
		_ = a.Gitea.ReplaceLabels(repo, is.Number, ids)
		marker := fmt.Sprintf("<!-- teagent-event kind=escalate issue=%d agent=%s attempts=%d -->", is.Number, a.Self.Name, f.Attempts)
		_, _ = a.Gitea.Comment(repo, is.Number, fmt.Sprintf("%s\n\n自动尝试 %d 次仍未完成，转交人工，PM 将据此调整记忆。最近原因：\n```\n%s\n```", marker, f.Attempts, truncate(reason, 1500)))
	}
}

func (a *DevAgent) implement(ctx context.Context, repo string, is gitea.Issue) error {
	f := gitea.ParseIssueFields(is.Body)
	if f.Repo == "" {
		f.Repo = repo
	}
	codeRepo := f.Repo
	base := f.Branch
	if base == "" {
		base = "main"
	}
	ws := git.New(a.Cfg.ReposDir, a.Self.Name, a.Self.GitSSHKey, a.Self.GitAuthor, a.Cfg.Gitea.SSHHost)
	dir, err := ws.EnsureClone(ctx, codeRepo, base)
	if err != nil {
		return err
	}
	branch := devBranchName(is.Number, is.Title, is.Body)
	if err := ws.CreateBranch(ctx, dir, branch, base); err != nil {
		return err
	}
	prompt, err := a.LLM.LoadPrompt("dev_implement", map[string]string{
		"ISSUE_NUM":       fmt.Sprint(is.Number),
		"ISSUE_REPO":      repo,
		"CODE_REPO":       codeRepo,
		"BRANCH":          branch,
		"BASE":            base,
		"TITLE":           is.Title,
		"BODY":            is.Body,
		"WORKDIR":         dir,
		"REVIEW_FEEDBACK": "",
		"TEST_FAILURE":    "",
	})
	if err != nil {
		return err
	}
	// Let claude operate in the workspace with bypass permissions, JSON envelope at end.
	_, _, err = a.LLM.Call(ctx, a.CallOptsExt(llm.CallOpts{
		WorkDir:        dir,
		PermissionMode: "bypassPermissions",
		Stdin:          prompt,
		OutputFormat:   "json",
	}))
	if err != nil {
		return err
	}
	// Defensive: see reworkOne — LLM can do unauthorized branch ops with
	// bypassPermissions; re-pin to `branch` preserving working-tree edits.
	if prev, err := ws.PinBranch(ctx, dir, branch, base); err != nil {
		return fmt.Errorf("pin branch: %w", err)
	} else if prev != "" {
		tlog.Warnf(a.Name(), "implement %s#%d: LLM left HEAD on %q; re-pinned to %q",
			repo, is.Number, prev, branch)
	}
	// Commit & push
	msg := fmt.Sprintf("feat: %s\n\nRefs: %s#%d\nAgent: %s", is.Title, repo, is.Number, a.Self.Name)
	committed, err := ws.CommitAll(ctx, dir, msg)
	if err != nil {
		return err
	}
	if !committed {
		return fmt.Errorf("LLM made no changes")
	}
	if err := ws.Push(ctx, dir, branch); err != nil {
		return err
	}
	prBody := fmt.Sprintf("Implements %s#%d\n\nAgent: `%s`\n", repo, is.Number, a.Self.Name)
	pr, err := a.Gitea.CreatePR(codeRepo, gitea.CreatePRReq{
		Title: is.Title,
		Body:  prBody,
		Head:  branch,
		Base:  base,
	})
	if err != nil {
		return err
	}
	// Label PR for review
	labels, _ := a.Gitea.EnsureLabels(codeRepo)
	prLabels := []int64{}
	if id := labels["need-review"]; id != 0 {
		prLabels = append(prLabels, id)
	}
	if id := labels["teagent-managed"]; id != 0 {
		prLabels = append(prLabels, id)
	}
	if len(prLabels) > 0 {
		_ = a.Gitea.AddLabels(codeRepo, pr.Number, prLabels)
	}
	// Update issue: in-dev label, link PR
	issueLabels := []int64{}
	if id := labels["in-dev"]; id != 0 {
		issueLabels = append(issueLabels, id)
	}
	if id := labels["teagent-managed"]; id != 0 {
		issueLabels = append(issueLabels, id)
	}
	_ = a.Gitea.ReplaceLabels(repo, is.Number, issueLabels)
	_, _ = a.Gitea.Comment(repo, is.Number, fmt.Sprintf("%s\n\nPR: %s\n", gitea.MakeMarker(fmt.Sprintf("pr-%d", is.Number), a.Self.Name), pr.HTMLURL))
	tlog.Infof(a.Name(), "implemented %s#%d -> %s", repo, is.Number, pr.HTMLURL)
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(+" + fmt.Sprint(len(s)-n) + " bytes)"
}

var _ = strings.TrimSpace

// devBranchName picks the PR branch name for an issue. Priority chain:
//
//  1. SA-supplied `Branch-slug:` from the issue body (preferred — SA writes a
//     meaningful 2-4 word ASCII topic at split time even when the title is
//     CJK; see sa.go's splitOutput.BranchSlug).
//  2. Lowercase ASCII slug derived from the issue title
//     ("Hello Pascal in Docker" → "hello-pascal-in-docker").
//  3. Same slug derivation across the issue body's Acceptance bullets — those
//     usually contain English identifiers (`Hello()`, `addition`, ...).
//  4. Stable `feat/issue-<num>` (no datestamp). The previous code appended a
//     date here, but `feat/issue-N-<datestamp>` is the same shape as the
//     "auto-generated placeholder" SA review explicitly forbids — caused an
//     infinite rework loop on PR #9.
func devBranchName(issueNum int64, title, body string) string {
	if body != "" {
		f := gitea.ParseIssueFields(body)
		if s := sanitizeBranchSlug(f.BranchSlug); s != "" {
			return fmt.Sprintf("feat/%d-%s", issueNum, s)
		}
		if slug := sluggify(title); slug != "" {
			return fmt.Sprintf("feat/%d-%s", issueNum, slug)
		}
		for _, a := range f.Acceptance {
			if slug := sluggify(a); slug != "" {
				return fmt.Sprintf("feat/%d-%s", issueNum, slug)
			}
		}
	} else if slug := sluggify(title); slug != "" {
		return fmt.Sprintf("feat/%d-%s", issueNum, slug)
	}
	return fmt.Sprintf("feat/issue-%d", issueNum)
}

// sluggify lowercases s and collapses non-alphanumeric runs to single dashes,
// trimmed and capped at 40 chars. Returns "" if no letters/digits survived.
func sluggify(s string) string {
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		case !prevDash:
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 40 {
		slug = strings.TrimRight(slug[:40], "-")
	}
	return slug
}
