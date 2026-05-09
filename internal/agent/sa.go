package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"teagent/internal/git"
	"teagent/internal/gitea"
	"teagent/internal/llm"
	tlog "teagent/internal/log"
)

// SAAgent: splits need-analysis epics into ready-dev sub-issues, and reviews need-review PRs.
type SAAgent struct{ *Deps }

func (a *SAAgent) Name() string { return a.Self.Name }
func (a *SAAgent) Role() string { return "sa" }

func (a *SAAgent) Tick(ctx context.Context) error {
	for _, repo := range a.ActiveRepos() {
		if a.IsMetaRepo(repo) {
			continue
		}
		if _, err := a.Gitea.EnsureLabels(repo); err != nil {
			tlog.Warnf(a.Name(), "labels %s: %v", repo, err)
			continue
		}
		if err := a.handleSplits(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "split %s: %v", repo, err)
		}
		if err := a.handleRedesigns(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "redesign %s: %v", repo, err)
		}
		if err := a.handleReviews(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "review %s: %v", repo, err)
		}
		if err := a.promoteMergedPRs(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "promote %s: %v", repo, err)
		}
		// Rewire deps before unblock: if a closed sub-issue X was re-split
		// (post-closure children exist), open dependents pointing to #X get
		// their `Depends:` rewritten to the new children, and re-blocked if
		// any child is still open. Without this, a dependent unblocks the
		// moment the (incomplete) original closes and starts running on the
		// not-yet-finished base. See test/sentinel-pulse#13 for the canonical
		// case: #3 closed → #4/#5/#7 unblocked → #13 (#3's amendment) sat
		// idle while broken work proceeded.
		if err := a.rewireSupersededDeps(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "rewire-deps %s: %v", repo, err)
		}
		// Recover any sub-issue stuck in `blocked label + body without
		// Depends:` — caused by silent EditIssue failure in runSplit's
		// second pass (test/android-tri-player#61). Run BEFORE unblockReady
		// so reconstructed deps get a chance to be evaluated this same
		// tick.
		if err := a.recoverStuckBlocked(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "recover-stuck %s: %v", repo, err)
		}
		if err := a.unblockReady(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "unblock %s: %v", repo, err)
		}
		if err := a.closeFinished(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "close-finished %s: %v", repo, err)
		}
	}
	return nil
}

// closeFinished sweeps any open (state != closed) issue still labeled
// `done` and closes it. Self-healing safety net for code paths that flip
// labels without immediately calling EditIssue.
func (a *SAAgent) closeFinished(ctx context.Context, repo string) error {
	stale, err := a.Gitea.SearchIssuesByLabel(repo, []string{"done"}, false)
	if err != nil {
		return err
	}
	closed := "closed"
	for _, is := range stale {
		if is.State == "closed" {
			continue
		}
		if err := a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{State: &closed}); err != nil {
			tlog.Warnf(a.Name(), "close %s#%d: %v", repo, is.Number, err)
			continue
		}
		tlog.Infof(a.Name(), "closed finished %s#%d (labels=%v)", repo, is.Number, is.LabelNames())
	}
	return nil
}

// dependsRe captures the issue numbers in `Depends: #1, #2` (case-insensitive,
// any whitespace).
var dependsRe = regexp.MustCompile(`(?i)Depends:\s*((?:#\d+(?:\s*,\s*)?)+)`)

// unblockReady scans `blocked` issues, parses `Depends: #N, #M` from body,
// and flips them to `ready-dev` once every referenced issue is closed.
func (a *SAAgent) unblockReady(ctx context.Context, repo string) error {
	blocked, err := a.Gitea.SearchIssuesByLabel(repo, []string{"blocked"}, false)
	if err != nil {
		return err
	}
	if len(blocked) == 0 {
		return nil
	}
	labels, _ := a.Gitea.EnsureLabels(repo)
	for _, is := range blocked {
		if is.PullRequest != nil {
			continue
		}
		m := dependsRe.FindStringSubmatch(is.Body)
		if len(m) < 2 {
			continue
		}
		var deps []int64
		for _, tok := range strings.Split(m[1], ",") {
			tok = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(tok), "#"))
			n, err := strconvAtoi(tok)
			if err == nil && n > 0 {
				deps = append(deps, int64(n))
			}
		}
		if len(deps) == 0 {
			continue
		}
		allDone := true
		for _, n := range deps {
			d, err := a.Gitea.GetIssue(repo, n)
			if err != nil {
				allDone = false
				break
			}
			if d.State != "closed" && !d.HasLabel("done") {
				allDone = false
				break
			}
		}
		if !allDone {
			continue
		}
		newIDs := []int64{}
		for _, l := range is.Labels {
			if l.Name == "blocked" {
				continue
			}
			newIDs = append(newIDs, l.ID)
		}
		if id, ok := labels["ready-dev"]; ok {
			newIDs = append(newIDs, id)
		}
		if err := a.Gitea.ReplaceLabels(repo, is.Number, newIDs); err != nil {
			tlog.Warnf(a.Name(), "unblock #%d: %v", is.Number, err)
			continue
		}
		_, _ = a.Gitea.Comment(repo, is.Number, fmt.Sprintf("<!-- teagent-event kind=unblock -->\n\n依赖 (`%s`) 已完成，本任务进入 `ready-dev`。", m[1]))
		tlog.Infof(a.Name(), "unblocked #%d (deps: %s)", is.Number, m[1])
	}
	return nil
}

// rewireSupersededDeps detects "supersede" relationships caused by re-splitting
// a closed sub-issue, and rewires open dependents accordingly.
//
// Trigger pattern: SA's split flow closes the source issue and creates
// children carrying `Split from #<src>` markers. When `<src>` is itself a
// previously-closed sub-issue (not the original epic) — e.g. a human re-applied
// `need-analysis` to it because QA found it incomplete — the children are
// effectively an *amendment* of the original work. But other open sub-issues
// in the same repo still carry `Depends: #<src>`, see #<src> as closed, and
// unblock prematurely (running on the broken base while the amendment sits
// idle).
//
// Sweep:
//  1. Find all open managed issues with a `Split from #<src>` marker whose
//     `<src>` is closed/done — these `<src>` numbers are "superseded parents".
//  2. For each open managed issue D whose `Depends:` references any superseded
//     parent, rewrite the line to substitute the parent's children, dedup,
//     drop the parent itself.
//  3. If any new dep is still open AND D currently carries `ready-dev`, flip
//     it back to `blocked` and post an event marker. `in-dev` / `need-review`
//     are left alone (Dev / SA may already have running work; disrupting
//     them is worse than letting them fail late).
func (a *SAAgent) rewireSupersededDeps(ctx context.Context, repo string) error {
	open, err := a.Gitea.SearchIssuesByLabel(repo, []string{"teagent-managed"}, false)
	if err != nil {
		return err
	}
	if len(open) == 0 {
		return nil
	}
	// parent (closed) -> children (open, "Split from #parent")
	supersedes := map[int64][]int64{}
	for _, sub := range open {
		if sub.PullRequest != nil {
			continue
		}
		m := splitFromRe.FindStringSubmatch(sub.Body)
		if len(m) < 2 {
			continue
		}
		pn, err := strconvAtoi(m[1])
		if err != nil || pn <= 0 {
			continue
		}
		parent, err := a.Gitea.GetIssue(repo, int64(pn))
		if err != nil {
			continue
		}
		// Only consider parents that are closed/done — an open parent means
		// the split hasn't been "accepted" yet (rare); leave it alone.
		if parent.State != "closed" && !parent.HasLabel("done") {
			continue
		}
		supersedes[int64(pn)] = append(supersedes[int64(pn)], sub.Number)
	}
	if len(supersedes) == 0 {
		return nil
	}
	labels, _ := a.Gitea.EnsureLabels(repo)
	for _, dep := range open {
		if dep.PullRequest != nil {
			continue
		}
		m := dependsRe.FindStringSubmatch(dep.Body)
		if len(m) < 2 {
			continue
		}
		oldDeps := []int64{}
		for _, tok := range strings.Split(m[1], ",") {
			tok = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(tok), "#"))
			if n, err := strconvAtoi(tok); err == nil && n > 0 {
				oldDeps = append(oldDeps, int64(n))
			}
		}
		if len(oldDeps) == 0 {
			continue
		}
		newDeps := []int64{}
		seen := map[int64]bool{}
		changed := false
		for _, d := range oldDeps {
			if children, ok := supersedes[d]; ok {
				changed = true
				for _, ch := range children {
					if ch == dep.Number || seen[ch] {
						continue
					}
					seen[ch] = true
					newDeps = append(newDeps, ch)
				}
				continue
			}
			if !seen[d] {
				seen[d] = true
				newDeps = append(newDeps, d)
			}
		}
		if !changed {
			continue
		}
		refs := make([]string, 0, len(newDeps))
		for _, n := range newDeps {
			refs = append(refs, fmt.Sprintf("#%d", n))
		}
		newDepLine := "Depends: " + strings.Join(refs, ", ")
		newBody := dependsRe.ReplaceAllString(dep.Body, newDepLine)
		if newBody == dep.Body {
			continue
		}
		if err := a.Gitea.EditIssue(repo, dep.Number, gitea.EditIssueReq{Body: &newBody}); err != nil {
			tlog.Warnf(a.Name(), "rewire-deps edit #%d: %v", dep.Number, err)
			continue
		}
		// Should we re-block? Only if dep is currently ready-dev (Dev hasn't
		// claimed yet) and at least one new dep is still open. Touching
		// in-dev / need-review mid-flight is more disruptive than letting
		// that PR fail late on the still-broken base.
		anyOpen := false
		for _, n := range newDeps {
			d2, err := a.Gitea.GetIssue(repo, n)
			if err == nil && d2.State != "closed" && !d2.HasLabel("done") {
				anyOpen = true
				break
			}
		}
		isReadyDev := dep.HasLabel("ready-dev") && !dep.HasLabel("in-dev") && !dep.HasLabel("need-review")
		if anyOpen && isReadyDev {
			newIDs := []int64{}
			for _, l := range dep.Labels {
				if l.Name == "ready-dev" {
					continue
				}
				newIDs = append(newIDs, l.ID)
			}
			if id, ok := labels["blocked"]; ok {
				newIDs = append(newIDs, id)
			}
			if err := a.Gitea.ReplaceLabels(repo, dep.Number, newIDs); err != nil {
				tlog.Warnf(a.Name(), "rewire-deps re-block #%d: %v", dep.Number, err)
			}
		}
		_, _ = a.Gitea.Comment(repo, dep.Number, fmt.Sprintf(
			"<!-- teagent-event kind=deps-rewired -->\n\n依赖被重新切分：原 `Depends:` 含的某项已闭合后又拆出新子任务。`Depends:` 已自动改写为 `%s`。%s",
			strings.Join(refs, ", "),
			func() string {
				if anyOpen && isReadyDev {
					return "本任务已重新进入 `blocked`，等新依赖完成后再放行。"
				}
				return ""
			}()))
		tlog.Infof(a.Name(), "rewired deps for #%d: %s (re-block=%v)", dep.Number, newDepLine, anyOpen && isReadyDev)
	}
	return nil
}

// recoverDepsKind tags marker comments posted by recoverStuckBlocked so
// repeat ticks can dedup (don't burn LLM tokens reconstructing the same
// stuck issue every minute when the LLM itself returned deps=[]).
const recoverDepsKind = "recover-deps"

type recoverDepsOutput struct {
	Deps   []int64 `json:"deps"`
	Reason string  `json:"reason"`
}

// recoverStuckBlocked finds issues in the `blocked label + body without
// Depends:` permanent-stuck state (caused by runSplit's second-pass
// EditIssue silently failing; see test/android-tri-player#61). For each,
// runs sa_recover_deps to reconstruct the actual prerequisite list, then
// writes `Depends: #N, ...` back to body. unblockReady will then evaluate
// those deps normally on the next pass.
//
// If the LLM cannot reconstruct (deps=[]), the issue gets `need-human`
// added and a marker comment so subsequent ticks skip the LLM call.
func (a *SAAgent) recoverStuckBlocked(ctx context.Context, repo string) error {
	blocked, err := a.Gitea.SearchIssuesByLabel(repo, []string{"blocked"}, false)
	if err != nil {
		return err
	}
	if len(blocked) == 0 {
		return nil
	}
	labels, _ := a.Gitea.EnsureLabels(repo)
	for _, is := range blocked {
		if is.PullRequest != nil {
			continue
		}
		if dependsRe.MatchString(is.Body) {
			continue // healthy: body has Depends, unblockReady handles it
		}
		// Skip if we already gave up on this one (LLM returned deps=[]
		// in a prior tick and we labeled need-human).
		cmts, err := a.Gitea.ListComments(repo, is.Number)
		if err != nil {
			tlog.Warnf(a.Name(), "recover list %s#%d: %v", repo, is.Number, err)
			continue
		}
		gaveUp := false
		for _, c := range cmts {
			if !strings.HasPrefix(c.Body, gitea.MarkerPrefix) {
				continue
			}
			if gitea.ParseMarkerField(c.Body, "kind=") == recoverDepsKind &&
				gitea.ParseMarkerField(c.Body, "verdict=") == "gave-up" {
				gaveUp = true
				break
			}
		}
		if gaveUp {
			continue
		}
		// Identify the parent epic via "Split from #X". Without it we
		// can't list siblings, so we can't reconstruct.
		m := splitFromRe.FindStringSubmatch(is.Body)
		if len(m) < 2 {
			tlog.Warnf(a.Name(), "recover %s#%d: no Split-from marker; skipping", repo, is.Number)
			continue
		}
		epicNum, err := strconvAtoi(m[1])
		if err != nil || epicNum <= 0 {
			continue
		}
		epic, err := a.Gitea.GetIssue(repo, int64(epicNum))
		if err != nil {
			tlog.Warnf(a.Name(), "recover %s#%d: get epic #%d: %v", repo, is.Number, epicNum, err)
			continue
		}
		// Find siblings: any open or closed managed issue with same
		// "Split from #<epicNum>" marker (excluding self). Closed
		// siblings count too — they're prerequisites that have already
		// shipped, and unblockReady accepts state=closed as "done".
		all, err := a.Gitea.SearchIssuesAllStates(repo, []string{"teagent-managed"}, false)
		if err != nil {
			tlog.Warnf(a.Name(), "recover %s#%d: list managed: %v", repo, is.Number, err)
			continue
		}
		var sibLines []string
		for _, sib := range all {
			if sib.Number == is.Number || sib.PullRequest != nil {
				continue
			}
			sm := splitFromRe.FindStringSubmatch(sib.Body)
			if len(sm) < 2 {
				continue
			}
			sn, _ := strconvAtoi(sm[1])
			if sn != epicNum {
				continue
			}
			covers := ""
			if f := gitea.ParseIssueFields(sib.Body); f.Extra != nil {
				covers = f.Extra["covers"]
			}
			state := sib.State
			if state == "" {
				state = "open"
			}
			sibLines = append(sibLines, fmt.Sprintf("#%d %s covers=%s state=%s",
				sib.Number, strings.TrimSpace(sib.Title), covers, state))
		}
		// Sort siblings by issue number for determinism.
		sort.Slice(sibLines, func(i, j int) bool {
			ni, _ := strconvAtoi(extractFirstNum(sibLines[i]))
			nj, _ := strconvAtoi(extractFirstNum(sibLines[j]))
			return ni < nj
		})
		thisCovers := ""
		if f := gitea.ParseIssueFields(is.Body); f.Extra != nil {
			thisCovers = f.Extra["covers"]
		}
		prompt, err := a.LLM.LoadPrompt("sa_recover_deps", map[string]string{
			"REPO":      repo,
			"ISSUE_NUM": fmt.Sprint(is.Number),
			"EPIC_NUM":  fmt.Sprint(epicNum),
			"EPIC_BODY": epic.Body,
			"TITLE":     is.Title,
			"BODY":      is.Body,
			"COVERS":    thisCovers,
			"SIBLINGS":  strings.Join(sibLines, "\n"),
		})
		if err != nil {
			return err
		}
		var out recoverDepsOutput
		// sa_recover_deps is short mechanical inference (read epic + sibling
		// list, output 2-5 issue numbers + reason). Haiku is enough; if it
		// returns deps=[] we fall back to need-human anyway. Use CallOptsExt
		// flavor so the LLM still has tea CLI auth (needed if it wants to
		// `tea f view DESIGN.md`).
		opts := a.CallOptsExt(llm.CallOpts{
			Stdin:          prompt,
			PermissionMode: "bypassPermissions",
			Model:          HaikuModel,
		})
		if _, err := a.LLM.CallJSON(ctx, opts, &out); err != nil {
			tlog.Warnf(a.Name(), "recover %s#%d: LLM: %v", repo, is.Number, err)
			continue
		}
		// Filter deps: must be a known sibling; skip self.
		sibSet := map[int64]bool{}
		for _, line := range sibLines {
			n, _ := strconvAtoi(extractFirstNum(line))
			if n > 0 {
				sibSet[int64(n)] = true
			}
		}
		var validDeps []int64
		seen := map[int64]bool{}
		for _, d := range out.Deps {
			if d <= 0 || d == is.Number || seen[d] || !sibSet[d] {
				continue
			}
			seen[d] = true
			validDeps = append(validDeps, d)
		}
		if len(validDeps) == 0 {
			// Give up. Add need-human + drop a marker so we don't
			// re-spend tokens on this issue.
			marker := fmt.Sprintf("%s kind=%s agent=%s verdict=gave-up -->",
				gitea.MarkerPrefix, recoverDepsKind, a.Self.Name)
			body := marker + "\n\n" +
				"⚠️ 本 issue 处于 `blocked label + body 无 Depends` 的死锁态（runSplit 第二轮 EditIssue 静默失败留下），\n" +
				"SA 尝试用 LLM 从父 epic + 兄弟子任务重建依赖列表，但**判断不出**该依赖谁——\n\n" +
				strings.TrimSpace(out.Reason) + "\n\n" +
				"已加 `need-human`。请手工在 body 末尾补一行 `Depends: #N, #M`（或确认无依赖直接摘 `blocked`），SA 下个 tick 会接管。"
			if _, err := a.Gitea.Comment(repo, is.Number, body); err != nil {
				tlog.Warnf(a.Name(), "recover comment %s#%d: %v", repo, is.Number, err)
			}
			if humanID := labels["need-human"]; humanID != 0 && !is.HasLabel("need-human") {
				ids := []int64{humanID}
				for _, l := range is.Labels {
					ids = append(ids, l.ID)
				}
				if err := a.Gitea.ReplaceLabels(repo, is.Number, ids); err != nil {
					tlog.Warnf(a.Name(), "recover label %s#%d: %v", repo, is.Number, err)
				}
			}
			tlog.Infof(a.Name(), "recover %s#%d: gave up (LLM deps=[]); need-human", repo, is.Number)
			continue
		}
		refs := make([]string, 0, len(validDeps))
		for _, n := range validDeps {
			refs = append(refs, fmt.Sprintf("#%d", n))
		}
		newBody := strings.TrimRight(is.Body, "\n") + "\n\nDepends: " + strings.Join(refs, ", ") + "\n"
		if err := a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{Body: &newBody}); err != nil {
			tlog.Warnf(a.Name(), "recover edit %s#%d: %v", repo, is.Number, err)
			continue
		}
		marker := fmt.Sprintf("%s kind=%s agent=%s verdict=recovered -->",
			gitea.MarkerPrefix, recoverDepsKind, a.Self.Name)
		body := marker + "\n\n" +
			fmt.Sprintf("🩹 本 issue 之前 body 缺 `Depends:` 行（runSplit 二轮 EditIssue 静默失败），SA 已根据父 epic + 兄弟子任务重建并补回：`Depends: %s`。\n\n%s",
				strings.Join(refs, ", "), strings.TrimSpace(out.Reason))
		if _, err := a.Gitea.Comment(repo, is.Number, body); err != nil {
			tlog.Warnf(a.Name(), "recover comment %s#%d: %v", repo, is.Number, err)
		}
		tlog.Infof(a.Name(), "recover %s#%d: Depends=%s", repo, is.Number, strings.Join(refs, ","))
	}
	return nil
}

// extractFirstNum pulls the first integer out of a sibling line like
// "#57 source-registry covers=... state=closed". Returns "" if none.
func extractFirstNum(s string) string {
	start := -1
	for i, c := range s {
		if c >= '0' && c <= '9' {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			return s[start:i]
		}
	}
	if start >= 0 {
		return s[start:]
	}
	return ""
}

// ---------- Splitting ----------

type splitOutput struct {
	SubIssues []struct {
		Title string `json:"title" yaml:"title"`
		// Kind: "feature" (default — Dev picks it up via ready-dev),
		// "qa-env-setup" (QA produces a docker test env), or "human"
		// (external/manual prep needed). Empty == feature for back-compat.
		Kind   string `json:"kind" yaml:"kind"`
		Repo   string `json:"repo" yaml:"repo"`
		Branch string `json:"branch" yaml:"branch"`
		Test   string `json:"test" yaml:"test"`
		// EnvSpec names a meta-repo `envs/<name>/` directory. For
		// qa-env-setup tasks it is the proposed env name; for feature
		// tasks with Test=docker it selects which env to run inside.
		EnvSpec string   `json:"env_spec" yaml:"env_spec"`
		Devices []string `json:"devices" yaml:"devices"`
		// Covers: kebab-case DESIGN.md section IDs this sub-task lands
		// (matches `<!-- id=... -->` anchors). QA filters qa-plan cases
		// by this set when the PR for this issue merges. Required for
		// kind=feature, optional otherwise.
		Covers     []string `json:"covers" yaml:"covers"`
		Acceptance []string `json:"acceptance" yaml:"acceptance"`
		Body       string   `json:"body" yaml:"body"`
		// BranchSlug: 2-4 word ASCII feature-branch topic (e.g.
		// "addition-question-generator"). Dev uses it as
		// `feat/<num>-<branch_slug>`. Required when the title is non-ASCII
		// so Dev doesn't fall back to a date-stamped name that SA review
		// will reject.
		BranchSlug string `json:"branch_slug" yaml:"branch_slug"`
		// DependsOn lists 0-based indices into this sub_issues array. The
		// referenced sub-issues must be `done`/closed before this one
		// becomes `ready-dev`; until then it carries `blocked`.
		DependsOn []int `json:"depends_on" yaml:"depends_on"`
	} `json:"sub_issues" yaml:"sub_issues"`
	EpicComment string `json:"epic_comment" yaml:"epic_comment"`
}

// designOutput is the JSON shape emitted by sa_design.md. The DESIGN.md
// content itself is written to disk by the LLM (Write tool) and read back
// by Go — see writeDesignDoc for why.
type designOutput struct {
	Summary string `json:"summary"`
}

// redesignOutput is the JSON shape from sa_redesign.md. Decision drives the
// label flip after this tick: "redesign" → write DESIGN.md, drop need-redesign
// (issue stays ready-dev). "reject" → drop need-redesign with explanation.
// "clarify" → drop need-redesign + add need-human. The DESIGN.md content for
// the redesign branch is written to disk by the LLM (see handleRedesigns).
type redesignOutput struct {
	Decision    string `json:"decision"`
	Explanation string `json:"explanation"`
	// NewAcceptance is optional. When non-empty, the SA prompt judged that
	// DESIGN is correct but the issue's acceptance block has drifted out of
	// sync; this is the new acceptance text that replaces the existing
	// `Acceptance:` block in the issue body. Decoupling DESIGN updates from
	// acceptance updates avoids the ping-pong where Dev keeps hitting an
	// acceptance ↔ DESIGN contradiction (test/android-math-game#54).
	NewAcceptance string `json:"new_acceptance"`
}

// designSummaryKind is the marker key for the post-DESIGN.md summary comment
// that gates the user-confirmation phase. Format follows MakeMarker's
// `sha=<key>` convention used by handleRedesigns.
const designSummaryKind = "design-summary"

func (a *SAAgent) handleSplits(ctx context.Context, repo string) error {
	issues, err := a.Gitea.SearchIssuesByLabel(repo, []string{"need-analysis"}, false)
	if err != nil {
		return err
	}
	for _, is := range issues {
		if is.PullRequest != nil {
			continue
		}
		// Two-phase flow:
		//   Phase 1 (design): no `confirm` label OR DESIGN summary marker
		//     missing — run sa_design (with any new user comments since the
		//     last summary marker), write DESIGN.md to dev, post a summary
		//     comment, ensure `need-human` is on the epic, and exit. User
		//     iterates by adding more comments; each new comment after the
		//     latest marker triggers a re-run.
		//   Phase 2 (split): `confirm` label present AND a DESIGN summary
		//     marker exists — run sa_split, create sub-issues, close epic.
		//
		// Why a gate at all: PM/SA repeatedly mis-understand requirements
		// and DESIGN drift only surfaces after sub-issues are split, by
		// which time fixing it means cascading rework. A human review of
		// DESIGN.md before splitting catches drift cheaply.
		cmts, err := a.Gitea.ListComments(repo, is.Number)
		if err != nil {
			tlog.Warnf(a.Name(), "design list %s#%d: %v", repo, is.Number, err)
			continue
		}
		hasConfirm := is.HasLabel("confirm")
		latestSummaryID, hadSummary := latestDesignSummaryID(cmts, is.Number)
		if hasConfirm && hadSummary {
			if err := a.runSplit(ctx, repo, is); err != nil {
				tlog.Warnf(a.Name(), "split %s#%d: %v", repo, is.Number, err)
				return err
			}
			continue
		}
		// Design phase. Skip when we already posted a summary and there's
		// no fresh user comment after it — wait for the user to either add
		// `confirm` or post more feedback.
		feedback, hasFresh := collectDesignFeedback(cmts, latestSummaryID)
		if hadSummary && !hasFresh && !hasConfirm {
			continue
		}
		if hasConfirm && !hadSummary {
			// User added confirm before SA ever ran sa_design (race or
			// manual). Tell them DESIGN must be written first; the confirm
			// label stays harmlessly until DESIGN posts.
			tlog.Infof(a.Name(), "design %s#%d: confirm set without DESIGN summary; running design first",
				repo, is.Number)
		}
		if err := a.runDesignIteration(ctx, repo, is, feedback); err != nil {
			tlog.Warnf(a.Name(), "design %s#%d: %v", repo, is.Number, err)
			return err
		}
	}
	return nil
}

// latestDesignSummaryID returns the ID of the most recent design-summary
// marker comment for this epic, and whether any was found.
func latestDesignSummaryID(cmts []gitea.Comment, epicNum int64) (int64, bool) {
	want := fmt.Sprintf("sha=%s-%d", designSummaryKind, epicNum)
	latest := int64(0)
	found := false
	for _, c := range cmts {
		if !strings.HasPrefix(c.Body, gitea.MarkerPrefix) {
			continue
		}
		if !strings.Contains(c.Body, want) {
			continue
		}
		if c.ID > latest {
			latest = c.ID
			found = true
		}
	}
	return latest, found
}

// collectDesignFeedback gathers all non-marker comments after the latest
// design-summary marker. Returns the joined feedback text and whether at
// least one fresh comment was found.
func collectDesignFeedback(cmts []gitea.Comment, sinceID int64) (string, bool) {
	var parts []string
	for _, c := range cmts {
		if c.ID <= sinceID {
			continue
		}
		if strings.HasPrefix(c.Body, gitea.MarkerPrefix) {
			continue
		}
		body := strings.TrimSpace(c.Body)
		if body == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("[@%s]\n%s", c.User.Login, body))
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "\n\n---\n\n"), true
}

// runDesignIteration writes (or rewrites) DESIGN.md based on the epic body
// and any user feedback comments since the last marker, then posts a summary
// comment and ensures `need-human` is on the epic so the user knows action is
// expected.
func (a *SAAgent) runDesignIteration(ctx context.Context, repo string, is gitea.Issue, userFeedback string) error {
	fields := gitea.ParseIssueFields(is.Body)
	codeRepo := fields.Repo
	if codeRepo == "" {
		codeRepo = repo
	}
	if fields.Branch != "" && fields.Branch != "dev" {
		tlog.Warnf(a.Name(), "design %s#%d: ignoring Branch=%q from issue, forcing dev",
			repo, is.Number, fields.Branch)
	}
	summary, err := a.writeDesignDoc(ctx, codeRepo, "dev", is, userFeedback)
	if err != nil {
		return err
	}
	// Marker + comment. Same `sha=design-summary-<N>` shape as redesign
	// markers so ParseMarkerField / latestDesignSummaryID can find them
	// reliably.
	marker := gitea.MakeMarker(fmt.Sprintf("%s-%d", designSummaryKind, is.Number), a.Self.Name)
	body := marker + "\n\n📐 **DESIGN.md 已更新到 `dev` 分支**\n\n"
	if s := strings.TrimSpace(summary); s != "" {
		body += s + "\n\n"
	}
	body += "请打开 `DESIGN.md` 审阅。\n\n" +
		"- ✅ 没问题：给本工单加 label `confirm`，下一轮 SA tick 会切分子任务。\n" +
		"- 💬 想调整：在本工单评论里补充意见（哪些控件/接口/常量要改、漏了什么、写多了什么），SA 会读评论自动重写 DESIGN.md。\n"
	if _, err := a.Gitea.Comment(repo, is.Number, body); err != nil {
		tlog.Warnf(a.Name(), "design summary comment %s#%d: %v", repo, is.Number, err)
	}
	// Ensure `need-human` on the epic (keep need-analysis for SA ownership;
	// keep teagent-managed; preserve any other labels).
	labels, _ := a.Gitea.EnsureLabels(repo)
	if humanID := labels["need-human"]; humanID != 0 && !is.HasLabel("need-human") {
		ids := []int64{humanID}
		for _, l := range is.Labels {
			ids = append(ids, l.ID)
		}
		if err := a.Gitea.ReplaceLabels(repo, is.Number, ids); err != nil {
			tlog.Warnf(a.Name(), "design label %s#%d: %v", repo, is.Number, err)
		}
	}
	if a.Notify != nil && a.Notify.Enabled() && a.Cfg.Notify.NotifyEnabled("sa_design_review") {
		_ = a.Notify.Send(ctx, "SA 等待你确认 DESIGN.md",
			fmt.Sprintf("**epic**: %s#%d %s\n\n请审阅 `dev` 分支的 DESIGN.md，确认后给工单加 `confirm` label。",
				repo, is.Number, is.Title))
	}
	tlog.Infof(a.Name(), "design %s#%d: posted summary, awaiting user confirm", repo, is.Number)
	return nil
}

// runSplit executes the post-confirm phase: read the (now user-confirmed)
// DESIGN.md, run sa_split, create sub-issues, attach Depends, close the epic.
// DESIGN.md is NOT rewritten here — the user already approved what's on dev.
func (a *SAAgent) runSplit(ctx context.Context, repo string, is gitea.Issue) error {
	fields := gitea.ParseIssueFields(is.Body)
	if fields.Repo == "" {
		fields.Repo = repo
	}
	splitPath := filepath.Join(os.TempDir(),
		fmt.Sprintf("sa-split-%s-%d.yaml", strings.ReplaceAll(repo, "/", "-"), is.Number))
	_ = os.Remove(splitPath)
	defer os.Remove(splitPath)
	prompt, err := a.LLM.LoadPrompt("sa_split", map[string]string{
		"REPO":              repo,
		"META_REPO":         a.Cfg.MetaRepo,
		"TITLE":             is.Title,
		"BODY":              is.Body,
		"SPLIT_OUTPUT_PATH": splitPath,
	})
	if err != nil {
		return err
	}
	var ack struct {
		Summary string `json:"summary"`
	}
	if _, err := a.LLM.CallJSON(ctx, a.CallOptsExt(llm.CallOpts{
		Stdin:          prompt,
		PermissionMode: "bypassPermissions",
	}), &ack); err != nil {
		return err
	}
	splitBytes, err := os.ReadFile(splitPath)
	if err != nil {
		return fmt.Errorf("LLM did not write %s: %w", splitPath, err)
	}
	if len(strings.TrimSpace(string(splitBytes))) == 0 {
		return fmt.Errorf("LLM wrote empty %s", splitPath)
	}
	var out splitOutput
	if err := yaml.Unmarshal(splitBytes, &out); err != nil {
		return fmt.Errorf("parse %s: %w (head=%.300s)", splitPath, err, string(splitBytes))
	}
	labels, _ := a.Gitea.EnsureLabels(repo)
	readyID := labels["ready-dev"]
	blockedID := labels["blocked"]
	mgID := labels["teagent-managed"]
	envSetupID := labels["qa-env-setup"]
	humanID := labels["need-human"]

	// Two-pass create: first create every sub-issue with placeholder body
	// + an initial label set so we know their numbers; then patch body to
	// fill in `Depends:` references and switch label to `blocked` for any
	// sub with non-empty DependsOn.
	nums := make([]int64, len(out.SubIssues))
	titles := make([]string, len(out.SubIssues))
	bodies := make([]string, len(out.SubIssues))
	var created []string
	for i, sub := range out.SubIssues {
		if sub.Title == "" {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(sub.Kind))
		if kind == "" {
			kind = "feature"
		}
		f := gitea.IssueFields{
			Repo:       firstNonEmpty(sub.Repo, fields.Repo),
			Branch:     firstNonEmpty(sub.Branch, fields.Branch),
			Test:       firstNonEmpty(sub.Test, fields.Test),
			Devices:    sub.Devices,
			Acceptance: sub.Acceptance,
			BranchSlug: sanitizeBranchSlug(sub.BranchSlug),
			Body:       sub.Body,
			Extra:      map[string]string{},
		}
		if sub.EnvSpec != "" {
			f.Extra["envspec"] = sub.EnvSpec
		}
		if kind != "feature" {
			f.Extra["kind"] = kind
		}
		if len(sub.Covers) > 0 {
			f.Extra["covers"] = strings.Join(sub.Covers, ",")
		}
		if f.PRRepo == "" {
			f.PRRepo = f.Repo
		}
		body := f.Render() + fmt.Sprintf("\n\n_Split from #%d by `%s`_\n", is.Number, a.Self.Name)
		ids := []int64{}
		// Initial label depends on kind: feature -> ready-dev (picked up
		// by Dev; flipped to blocked below if it has deps); qa-env-setup
		// -> qa-env-setup (QA picks it up); human -> need-human (PM
		// surfaces to the user). Env-setup / human tasks never enter the
		// Dev queue.
		switch kind {
		case "qa-env-setup":
			if envSetupID != 0 {
				ids = append(ids, envSetupID)
			}
		case "human":
			if humanID != 0 {
				ids = append(ids, humanID)
			}
		default:
			if readyID != 0 {
				ids = append(ids, readyID)
			}
		}
		if mgID != 0 {
			ids = append(ids, mgID)
		}
		ni, err := a.Gitea.CreateIssue(repo, gitea.CreateIssueReq{
			Title: sub.Title, Body: body, Labels: ids,
		})
		if err != nil {
			tlog.Warnf(a.Name(), "create sub-issue: %v", err)
			continue
		}
		nums[i] = ni.Number
		titles[i] = ni.Title
		bodies[i] = body
		created = append(created, fmt.Sprintf("#%d %s", ni.Number, ni.Title))
	}
	// Second pass: attach Depends: + flip label for sub-issues with deps.
	// Only feature tasks get the `blocked` flow — env-setup / human tasks
	// are never blocked on others (they run first, and downstream feature
	// tasks block on them, not the other way around).
	for i, sub := range out.SubIssues {
		if nums[i] == 0 || len(sub.DependsOn) == 0 {
			continue
		}
		subKind := strings.ToLower(strings.TrimSpace(sub.Kind))
		if subKind != "" && subKind != "feature" {
			continue
		}
		depRefs := []string{}
		for _, idx := range sub.DependsOn {
			if idx < 0 || idx >= len(nums) || nums[idx] == 0 || idx == i {
				continue
			}
			depRefs = append(depRefs, fmt.Sprintf("#%d", nums[idx]))
		}
		if len(depRefs) == 0 {
			continue
		}
		newBody := strings.TrimRight(bodies[i], "\n") + "\n\nDepends: " + strings.Join(depRefs, ", ") + "\n"
		// Order matters: write Depends to body FIRST. If that fails, do
		// NOT flip the label to `blocked` — `unblockReady` parses Depends
		// from body, so "blocked label + body without Depends" is a
		// permanently stuck state that can only be recovered by
		// recoverStuckBlocked. Leaving the issue at `ready-dev` (its
		// initial state from first pass) means the deps reconstruction
		// sweeper or a Dev grep-and-pause is a recoverable failure mode.
		// See test/android-tri-player#61 for the canonical incident.
		if err := a.Gitea.EditIssue(repo, nums[i], gitea.EditIssueReq{Body: &newBody}); err != nil {
			tlog.Warnf(a.Name(), "sub-issue #%d Depends edit failed (%v); leaving at ready-dev — recoverStuckBlocked will not be needed",
				nums[i], err)
			continue
		}
		ids := []int64{}
		if blockedID != 0 {
			ids = append(ids, blockedID)
		}
		if mgID != 0 {
			ids = append(ids, mgID)
		}
		if err := a.Gitea.ReplaceLabels(repo, nums[i], ids); err != nil {
			tlog.Warnf(a.Name(), "block sub-issue #%d: %v", nums[i], err)
		} else {
			tlog.Infof(a.Name(), "sub-issue #%d blocked on %s", nums[i], strings.Join(depRefs, ","))
		}
	}
	// Update epic: replace labels with `done` (clears need-analysis,
	// need-human, confirm — all design-phase scaffolding goes away).
	// Comment lists the children so the epic acts as an index.
	comment := strings.TrimSpace(out.EpicComment)
	if comment == "" {
		comment = "已切分为以下子任务："
	}
	comment += "\n\n" + strings.Join(prefix(created, "- "), "\n")
	comment = gitea.MakeMarker(fmt.Sprintf("split-%d", is.Number), a.Self.Name) + "\n\n" + comment
	if _, err := a.Gitea.Comment(repo, is.Number, comment); err != nil {
		tlog.Warnf(a.Name(), "epic comment: %v", err)
	}
	doneID := labels["done"]
	newLabels := []int64{}
	if doneID != 0 {
		newLabels = append(newLabels, doneID)
	}
	if mgID != 0 {
		newLabels = append(newLabels, mgID)
	}
	if err := a.Gitea.ReplaceLabels(repo, is.Number, newLabels); err != nil {
		tlog.Warnf(a.Name(), "epic label: %v", err)
	}
	// Close the epic: after splitting, the work is tracked by the children
	// and the epic itself has nothing more to do. The `done` label remains
	// for dep checks (which already accept closed-or-done equivalently).
	closed := "closed"
	if err := a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{State: &closed}); err != nil {
		tlog.Warnf(a.Name(), "close epic %s#%d: %v", repo, is.Number, err)
	}
	tlog.Infof(a.Name(), "split %s#%d -> %d sub-issues", repo, is.Number, len(created))
	return nil
}

// writeDesignDoc runs sa_design.md and PUTs the resulting DESIGN.md to the
// code repo's dev branch. Returns the LLM-emitted one-line summary so the
// caller can echo it into the user-facing review comment.
//
// `userFeedback` is the joined text of any user comments since the last
// design-summary marker; pass empty on first run. The prompt instructs the
// LLM to read the existing DESIGN.md (if any) and merge those edits.
//
// Output strategy: the LLM writes DESIGN.md to a tmp path via its Write
// tool and returns only metadata in JSON. Embedding the full markdown in
// a JSON string field hits Claude's max output tokens and gets truncated
// mid-string for any non-trivial epic (observed in production: epic
// android-tri-player retrofit cut off in middle of design_md value,
// looping the agent every tick).
func (a *SAAgent) writeDesignDoc(ctx context.Context, codeRepo, branch string, epic gitea.Issue, userFeedback string) (string, error) {
	// Belt-and-suspenders: caller must already have forced `dev`, but we
	// re-assert here so any future caller can't accidentally pass main.
	if branch != "dev" {
		tlog.Warnf(a.Name(), "writeDesignDoc %s: caller passed branch=%q, forcing dev", codeRepo, branch)
		branch = "dev"
	}
	if ok, err := a.Gitea.HasBranch(codeRepo, branch); err != nil {
		return "", err
	} else if !ok {
		return "", fmt.Errorf("repo %s has no %s branch; refusing to write DESIGN.md elsewhere", codeRepo, branch)
	}
	designPath := filepath.Join(os.TempDir(),
		fmt.Sprintf("sa-design-%s-%d.md", strings.ReplaceAll(codeRepo, "/", "-"), epic.Number))
	_ = os.Remove(designPath) // start clean so a stale prior run can't masquerade as a fresh write
	defer os.Remove(designPath)

	prompt, err := a.LLM.LoadPrompt("sa_design", map[string]string{
		"REPO":          codeRepo,
		"META_REPO":     a.Cfg.MetaRepo,
		"TITLE":         epic.Title,
		"BODY":          epic.Body,
		"USER_FEEDBACK": strings.TrimSpace(userFeedback),
		"DESIGN_PATH":   designPath,
	})
	if err != nil {
		return "", err
	}
	var out designOutput
	if _, err := a.LLM.CallJSON(ctx, a.CallOptsExt(llm.CallOpts{
		Stdin:          prompt,
		PermissionMode: "bypassPermissions",
	}), &out); err != nil {
		return "", err
	}
	designBytes, err := os.ReadFile(designPath)
	if err != nil {
		return "", fmt.Errorf("LLM did not write %s: %w", designPath, err)
	}
	body := strings.TrimSpace(string(designBytes))
	if body == "" {
		return "", fmt.Errorf("LLM wrote empty %s", designPath)
	}
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	msg := fmt.Sprintf("design: update DESIGN.md from #%d", epic.Number)
	if s := strings.TrimSpace(out.Summary); s != "" {
		msg = fmt.Sprintf("design: %s (epic #%d)", s, epic.Number)
	}
	if err := a.Gitea.PutFile(codeRepo, branch, "DESIGN.md", msg, []byte(body)); err != nil {
		return "", err
	}
	tlog.Infof(a.Name(), "DESIGN.md updated in %s@%s (epic #%d, %d bytes)", codeRepo, branch, epic.Number, len(body))
	return out.Summary, nil
}

// ---------- Redesign (Dev raised need-redesign) ----------

// handleRedesigns scans `need-redesign` issues. For each, runs sa_redesign,
// then per decision either rewrites DESIGN.md (and drops need-redesign so
// the issue continues as ready-dev) or rejects/clarifies (drops the label
// and notes the verdict in a comment). Marker dedup prevents repeat work
// when the issue stays open across ticks.
func (a *SAAgent) handleRedesigns(ctx context.Context, repo string) error {
	issues, err := a.Gitea.SearchIssuesByLabel(repo, []string{"need-redesign"}, false)
	if err != nil {
		return err
	}
	if len(issues) == 0 {
		return nil
	}
	labels, _ := a.Gitea.EnsureLabels(repo)
	for _, is := range issues {
		if is.PullRequest != nil {
			continue
		}
		// Find the latest Dev `need-redesign` feedback comment. Anything
		// after the most recent SA redesign-marker is fresh.
		cmts, err := a.Gitea.ListComments(repo, is.Number)
		if err != nil {
			tlog.Warnf(a.Name(), "redesign list %s#%d: %v", repo, is.Number, err)
			continue
		}
		latestMarkerID := int64(0)
		for _, c := range cmts {
			if strings.Contains(c.Body, "sha=redesign-") && strings.HasPrefix(c.Body, gitea.MarkerPrefix) {
				if c.ID > latestMarkerID {
					latestMarkerID = c.ID
				}
			}
		}
		// Collect *all* post-marker non-marker comments — multiple humans
		// or rounds of Dev feedback may pile up between SA visits, and
		// arbitrarily keeping only the last one used to discard context
		// that the LLM needed to judge the request.
		var feedbackParts []string
		for _, c := range cmts {
			if c.ID <= latestMarkerID {
				continue
			}
			if strings.HasPrefix(c.Body, gitea.MarkerPrefix) {
				continue
			}
			if strings.TrimSpace(c.Body) == "" {
				continue
			}
			feedbackParts = append(feedbackParts,
				fmt.Sprintf("[@%s]\n%s", c.User.Login, strings.TrimSpace(c.Body)))
		}
		// Empty feedback is **not** an error — the request may be entirely
		// in the issue body (common when a human opens the issue directly
		// to retrofit DESIGN.md on an existing repo). Pass an empty string;
		// the prompt instructs the LLM to fall back to BODY in that case.
		feedback := strings.Join(feedbackParts, "\n\n---\n\n")

		// Loop guard: count past redesign-marker comments with a `reject`
		// decision. If we already rejected once and Dev came back with
		// another need-redesign, do NOT re-evaluate — go straight to
		// clarify (need-human). Two rejects on the same issue =
		// guaranteed ping-pong (test/android-math-game#54: SA reject left
		// stale acceptance vs. updated DESIGN, Dev re-implements, LLM
		// thrashes 30min, timeout, retries forever).
		priorRejects := 0
		for _, c := range cmts {
			if !strings.HasPrefix(c.Body, gitea.MarkerPrefix) {
				continue
			}
			if !strings.Contains(c.Body, fmt.Sprintf("sha=redesign-%d", is.Number)) {
				continue
			}
			// The rejection comment starts with "🚫" emoji per the prompt
			// template below. Cheaper than re-parsing JSON.
			if strings.Contains(c.Body, "🚫") {
				priorRejects++
			}
		}

		designPath := filepath.Join(os.TempDir(),
			fmt.Sprintf("sa-redesign-%s-%d.md", strings.ReplaceAll(repo, "/", "-"), is.Number))
		_ = os.Remove(designPath)
		defer os.Remove(designPath)

		prompt, err := a.LLM.LoadPrompt("sa_redesign", map[string]string{
			"REPO":         repo,
			"ISSUE_NUM":    fmt.Sprint(is.Number),
			"TITLE":        is.Title,
			"BODY":         is.Body,
			"DEV_FEEDBACK": feedback,
			"DESIGN_PATH":  designPath,
		})
		if err != nil {
			return err
		}
		var out redesignOutput
		if _, err := a.LLM.CallJSON(ctx, a.CallOptsExt(llm.CallOpts{
			Stdin:          prompt,
			PermissionMode: "bypassPermissions",
		}), &out); err != nil {
			return err
		}
		decision := strings.ToLower(strings.TrimSpace(out.Decision))
		// Apply loop guard: already rejected once → force clarify.
		if priorRejects >= 1 && decision == "reject" {
			tlog.Warnf(a.Name(), "redesign %s#%d: prior reject count=%d, escalating to clarify (loop guard)", repo, is.Number, priorRejects)
			decision = "clarify"
			if strings.TrimSpace(out.Explanation) == "" {
				out.Explanation = "(loop guard) SA 已经 reject 过本 issue 一次，Dev 仍未能据此实现——避免 ping-pong，转人工澄清。"
			} else {
				out.Explanation = "(loop guard) SA 已经 reject 过本 issue 一次，转人工澄清。本轮 SA 原本的 explanation：" + strings.TrimSpace(out.Explanation)
			}
		}
		fields := gitea.ParseIssueFields(is.Body)
		codeRepo := fields.Repo
		if codeRepo == "" {
			codeRepo = repo
		}
		// Same invariant as writeDesignDoc — engineering branch is always
		// `dev`. Don't let a stale or user-supplied Branch field route the
		// commit to main (which a human-opened retrofit issue trivially
		// could, since they often don't fill the body block).
		designBranch := "dev"
		if fields.Branch != "" && fields.Branch != "dev" {
			tlog.Warnf(a.Name(), "redesign %s#%d: ignoring Branch=%q from issue, forcing dev",
				repo, is.Number, fields.Branch)
		}

		// Drop need-redesign label (always — its presence is the trigger; we
		// don't want a stuck loop). Other labels preserved as-is.
		retainLabels := []int64{}
		for _, l := range is.Labels {
			if l.Name == "need-redesign" {
				continue
			}
			retainLabels = append(retainLabels, l.ID)
		}

		marker := gitea.MakeMarker(fmt.Sprintf("redesign-%d", is.Number), a.Self.Name)
		comment := ""
		switch decision {
		case "redesign":
			designBytes, rerr := os.ReadFile(designPath)
			body := ""
			if rerr == nil {
				body = strings.TrimSpace(string(designBytes))
			}
			if body == "" {
				tlog.Warnf(a.Name(), "redesign %s#%d: decision=redesign but %s missing/empty (%v); falling back to clarify",
					repo, is.Number, designPath, rerr)
				decision = "clarify"
			} else {
				if !strings.HasSuffix(body, "\n") {
					body += "\n"
				}
				msg := fmt.Sprintf("design: respec from #%d need-redesign", is.Number)
				// Belt-and-suspenders: confirm dev exists before pushing.
				// HasBranch's 404 is the only reliable existence test
				// (raw-file reads fall back to default branch silently).
				if ok, herr := a.Gitea.HasBranch(codeRepo, designBranch); herr != nil {
					tlog.Warnf(a.Name(), "redesign HasBranch %s/%s: %v — falling back to clarify", codeRepo, designBranch, herr)
					decision = "clarify"
					break
				} else if !ok {
					tlog.Warnf(a.Name(), "redesign %s has no %s branch — falling back to clarify", codeRepo, designBranch)
					decision = "clarify"
					break
				}
				// Skip PUT when LLM wrote back the unchanged DESIGN
				// (the "redesign with acceptance fix" path described in
				// sa_redesign.md — DESIGN is correct, only acceptance
				// drifted). Avoids spurious commits + missed updates.
				cur, _ := a.Gitea.GetRawFile(codeRepo, designBranch, "DESIGN.md")
				if strings.TrimSpace(string(cur)) == strings.TrimSpace(body) {
					tlog.Infof(a.Name(), "redesign %s#%d: DESIGN.md unchanged (acceptance-only fix path)", repo, is.Number)
					comment = fmt.Sprintf("%s\n\n♻️ DESIGN.md 未改（仅同步 acceptance）。本任务继续 ready-dev。\n\n%s",
						marker, strings.TrimSpace(out.Explanation))
				} else if err := a.Gitea.PutFile(codeRepo, designBranch, "DESIGN.md", msg, []byte(body)); err != nil {
					tlog.Warnf(a.Name(), "redesign put DESIGN.md %s: %v — falling back to clarify", codeRepo, err)
					decision = "clarify"
				} else {
					comment = fmt.Sprintf("%s\n\n♻️ DESIGN.md 已更新（%s）。本任务继续 ready-dev，请按新 spec 重新实现。\n\n%s",
						marker, decision, strings.TrimSpace(out.Explanation))
				}
			}
			// Sync issue acceptance if LLM gave us new_acceptance. Done
			// regardless of whether DESIGN was actually rewritten — the
			// "DESIGN correct, acceptance drifted" path uses redesign +
			// new_acceptance with same DESIGN bytes.
			if newAcc := strings.TrimSpace(out.NewAcceptance); newAcc != "" && decision == "redesign" {
				if updated := replaceAcceptanceBlock(is.Body, newAcc); updated != "" && updated != is.Body {
					if err := a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{Body: &updated}); err != nil {
						tlog.Warnf(a.Name(), "redesign sync acceptance %s#%d: %v", repo, is.Number, err)
					} else {
						tlog.Infof(a.Name(), "redesign %s#%d: synced acceptance (%d→%d bytes)", repo, is.Number, len(is.Body), len(updated))
					}
				}
			}
		}
		switch decision {
		case "reject":
			comment = fmt.Sprintf("%s\n\n🚫 经评估，本次 spec 没有问题——你的反馈被驳回。请按现有 DESIGN.md 重新实现。\n\n%s",
				marker, strings.TrimSpace(out.Explanation))
		case "clarify":
			if id, ok := labels["need-human"]; ok {
				retainLabels = append(retainLabels, id)
			}
			comment = fmt.Sprintf("%s\n\n❓ 反馈信息不足以判断 spec 对错，已加 `need-human` 等待人工澄清。\n\n%s",
				marker, strings.TrimSpace(out.Explanation))
		}
		if comment == "" {
			comment = fmt.Sprintf("%s\n\n（unrecognized decision=%q from sa_redesign; treating as clarify）", marker, out.Decision)
			if id, ok := labels["need-human"]; ok {
				retainLabels = append(retainLabels, id)
			}
		}
		if err := a.Gitea.ReplaceLabels(repo, is.Number, retainLabels); err != nil {
			tlog.Warnf(a.Name(), "redesign relabel %s#%d: %v", repo, is.Number, err)
		}
		if _, err := a.Gitea.Comment(repo, is.Number, comment); err != nil {
			tlog.Warnf(a.Name(), "redesign comment %s#%d: %v", repo, is.Number, err)
		}
		tlog.Infof(a.Name(), "redesign %s#%d -> %s", repo, is.Number, decision)
	}
	return nil
}

// ---------- PR Review ----------

type reviewComment struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Body string `json:"body"`
}

type reviewOutput struct {
	Decision string          `json:"decision"`
	Summary  string          `json:"summary"`
	Comments []reviewComment `json:"comments"`
	// overall_comment is now file-output via OVERALL_PATH (see reviewOne).
	// Multi-line CJK markdown in JSON string fields kept tripping claude
	// into emitting raw newlines / unescaped characters that broke
	// json.Unmarshal mid-parse (test/android-math-game#40).
}

func (a *SAAgent) handleReviews(ctx context.Context, repo string) error {
	prs, err := a.Gitea.ListOpenPRs(repo)
	if err != nil {
		return err
	}
	for _, pr := range prs {
		if err := a.reviewOne(ctx, repo, pr); err != nil {
			tlog.Warnf(a.Name(), "PR %s#%d: %v", repo, pr.Number, err)
		}
	}
	return nil
}

func (a *SAAgent) reviewOne(ctx context.Context, repo string, pr gitea.PullRequest) error {
	// Two-phase dedup: if a marker already exists for this SHA, we still
	// reconcile labels every tick (cheap, no LLM call) so a previous
	// rejection that left the PR in an inconsistent label state — e.g. SA
	// commented "comment" but `need-review` was never dropped — gets fixed
	// without waiting for a new push.
	//
	// Markers may live on either issue-comments or PR-reviews surfaces (we
	// post via CreatePRReview but fall back to Comment), so collect both.
	cms, err := a.markerCarriers(repo, pr.Number)
	if err != nil {
		return err
	}
	// Only short-circuit on real review verdicts. "ci-failed" markers are
	// flagForCIFailure's "skip review on red CI" notice — they must NOT
	// block re-review after CI goes green for the same SHA. Other unknown
	// values (e.g. "legacy" pre-decision markers) also fall through to
	// re-review rather than be treated as a binding verdict.
	if dec := gitea.FindReviewDecision(cms, pr.Head.Sha); dec == "approve" || dec == "comment" {
		a.applyReviewLabels(repo, pr, dec == "approve")
		return nil
	}
	// CI gate: SA only reviews when CI is green. If CI is still running or
	// has failed, skip the LLM review entirely.
	//   "pending"  → at least one check is still running → skip, retry later
	//   "failure"  → at least one failed                 → flag PR for Dev rework
	//   "error"    → CI infra error                       → flag PR for Dev rework
	//   "success"  → proceed with full review
	//   ""         → no statuses reported yet (just-pushed or no CI configured)
	//                → skip; if there's no CI at all, this PR may eventually
	//                  need human attention via liveness signals.
	//
	// Code review on red CI is wasted effort — the diff might be fine but the
	// build/test broke. Dev's reworkOne with the CI-failure feedback fixes
	// that first; SA reviews after the next push lands a green CI.
	if cs, err := a.Gitea.CombinedCommitStatus(repo, pr.Head.Sha); err == nil {
		switch cs.State {
		case "pending", "":
			tlog.Infof(a.Name(), "skip review %s#%d: CI %q (waiting)",
				repo, pr.Number, defaultStr(cs.State, "(empty)"))
			return nil
		case "failure", "error":
			a.flagForCIFailure(repo, pr, cs)
			return nil
		}
	}
	// checkout — SA reads only, so use HTTPS+token (no SSH key needed).
	ws := git.New(a.Cfg.ReposDir, a.Self.Name, "", "", a.Cfg.Gitea.SSHHost)
	if tok, err := a.Self.Token(); err == nil {
		ws.HTTPSURL = a.Cfg.Gitea.URL
		ws.HTTPSUser = a.Self.GiteaUser
		ws.HTTPSToken = tok
	}
	dir, err := ws.CheckoutPRHead(ctx, repo, pr.Head.Ref, pr.Head.Sha)
	if err != nil {
		return err
	}
	// fetch base
	if _, err := ws.EnsureClone(ctx, repo, ""); err != nil {
		return err
	}
	diff, _ := ws.Diff(ctx, dir, "origin/"+pr.Base.Ref)
	logTxt, _ := ws.Log(ctx, dir, "origin/"+pr.Base.Ref, "")
	// dump to tmp
	diffPath := filepath.Join(os.TempDir(), fmt.Sprintf("pr-%s-%d.diff", strings.ReplaceAll(repo, "/", "-"), pr.Number))
	logPath := filepath.Join(os.TempDir(), fmt.Sprintf("pr-%s-%d.log", strings.ReplaceAll(repo, "/", "-"), pr.Number))
	_ = os.WriteFile(diffPath, []byte(diff), 0o644)
	_ = os.WriteFile(logPath, []byte(logTxt), 0o644)
	// CI status
	ciJSON := "{}"
	if cs, err := a.Gitea.CombinedCommitStatus(repo, pr.Head.Sha); err == nil {
		if b, err := json.Marshal(cs); err == nil {
			ciJSON = string(b)
		}
	}
	overallPath := filepath.Join(os.TempDir(), fmt.Sprintf("pr-%s-%d.review.md", strings.ReplaceAll(repo, "/", "-"), pr.Number))
	_ = os.Remove(overallPath)
	defer os.Remove(overallPath)
	// Pull the linked issue's labels + title so the review prompt can apply
	// label-conditional rules (e.g., kind/bug PRs must include a regression
	// guard). Best-effort: missing/non-existent issue → empty string, prompt
	// then skips the conditional check.
	linkedLabels, linkedTitle := "", ""
	if mref := implementsRe.FindStringSubmatch(pr.Body); len(mref) == 3 {
		issueRepo := mref[1]
		if n, err := strconvAtoi(mref[2]); err == nil && n > 0 {
			if linked, err := a.Gitea.GetIssue(issueRepo, int64(n)); err == nil {
				linkedLabels = strings.Join(linked.LabelNames(), ",")
				linkedTitle = linked.Title
			}
		}
	}
	prompt, err := a.LLM.LoadPrompt("sa_review", map[string]string{
		"REPO":          repo,
		"PR":            fmt.Sprint(pr.Number),
		"HEAD_SHA":      pr.Head.Sha,
		"HEAD_REF":      pr.Head.Ref,
		"BASE_REF":      pr.Base.Ref,
		"COMMIT_COUNT":  fmt.Sprint(pr.Commits),
		"DIFF_PATH":     diffPath,
		"LOG_PATH":      logPath,
		"CI_STATUS":     ciJSON,
		"OVERALL_PATH":  overallPath,
		"ISSUE_LABELS":  linkedLabels,
		"ISSUE_TITLE":   linkedTitle,
	})
	if err != nil {
		return err
	}
	var out reviewOutput
	_, err = a.LLM.CallJSON(ctx, a.CallOptsExt(llm.CallOpts{
		WorkDir:        dir,
		PermissionMode: "bypassPermissions",
		Stdin:          prompt,
	}), &out)
	if err != nil {
		return err
	}
	overallComment := ""
	if b, err := os.ReadFile(overallPath); err == nil {
		overallComment = strings.TrimSpace(string(b))
	}
	if overallComment == "" {
		// LLM forgot to write the file. Fall back to the short summary so
		// the PR still gets *some* review note rather than an empty body.
		overallComment = strings.TrimSpace(out.Summary)
		if overallComment == "" {
			overallComment = "_(SA review produced no overall_comment file and no summary; treating as a no-op review.)_"
		}
		tlog.Warnf(a.Name(), "review %s#%d: LLM did not write %s; falling back to summary", repo, pr.Number, overallPath)
	}
	approved := strings.ToLower(out.Decision) == "approve"
	decisionTag := "comment"
	if approved {
		decisionTag = "approve"
	}
	marker := gitea.MakeReviewMarker(pr.Head.Sha, a.Self.Name, decisionTag)
	body := marker + "\n\n" + overallComment
	if len(out.Comments) > 0 {
		body += "\n\n#### 文件意见\n"
		for _, c := range out.Comments {
			body += fmt.Sprintf("- `%s:%d` — %s\n", c.File, c.Line, c.Body)
		}
	}
	event := "COMMENT"
	if approved {
		event = "APPROVED"
	}
	if err := a.Gitea.CreatePRReview(repo, pr.Number, event, body); err != nil {
		// Fallback to a plain comment if review API fails (perm / version).
		tlog.Warnf(a.Name(), "PR review fallthrough -> comment: %v", err)
		if _, err := a.Gitea.Comment(repo, pr.Number, body); err != nil {
			return err
		}
	}
	a.applyReviewLabels(repo, pr, approved)
	tlog.Infof(a.Name(), "reviewed %s#%d decision=%s", repo, pr.Number, out.Decision)
	return nil
}

// applyReviewLabels reconciles the PR's label set to match the review decision.
// Idempotent: safe to call every tick. The linked issue keeps `in-dev` — Dev
// owns the rework, picks the PR up via the `review-failed` label, reads SA's
// feedback from PR comments, and force-pushes to the same branch.
func (a *SAAgent) applyReviewLabels(repo string, pr gitea.PullRequest, approved bool) {
	labels, _ := a.Gitea.EnsureLabels(repo)
	if approved {
		// On approve: ensure need-review (PM auto-merger relies on it),
		// drop review-failed if it lingered from a prior reject.
		ids := []int64{}
		for _, l := range pr.Labels {
			if l.Name == "review-failed" {
				continue
			}
			ids = append(ids, l.ID)
		}
		if id, ok := labels["need-review"]; ok && !hasLabelInPR(pr, "need-review") {
			ids = append(ids, id)
		}
		if hasLabelInPR(pr, "review-failed") || !hasLabelInPR(pr, "need-review") {
			_ = a.Gitea.ReplaceLabels(repo, pr.Number, ids)
		}
		return
	}
	// Reject: drop need-review, add review-failed.
	prLabelIDs := []int64{}
	hasReviewFailed := false
	for _, l := range pr.Labels {
		if l.Name == "need-review" {
			continue
		}
		if l.Name == "review-failed" {
			hasReviewFailed = true
		}
		prLabelIDs = append(prLabelIDs, l.ID)
	}
	if !hasReviewFailed {
		if id, ok := labels["review-failed"]; ok {
			prLabelIDs = append(prLabelIDs, id)
		}
	}
	if hasLabelInPR(pr, "need-review") || !hasReviewFailed {
		_ = a.Gitea.ReplaceLabels(repo, pr.Number, prLabelIDs)
	}
}

// flagForCIFailure routes a CI-red PR through the existing review-failed →
// reworkOne loop. SA itself doesn't run an LLM review (the diff might be
// perfectly fine; CI is failing for build / workflow / infra reasons that
// reviewing the diff won't surface). Instead we synthesize an SA-style review
// marker for the current head SHA carrying a structured failure summary,
// then label the PR `review-failed`. Dev's reworkOne picks it up, reads the
// failed checks (and is told by prompt to inspect ci.yml + tea logs first),
// reworks, and force-pushes a new SHA — at which point SA's next tick
// either approves (CI green) or re-flags (CI red on new SHA).
//
// Idempotency: marker keyed to pr.Head.Sha. If a marker for the current SHA
// already exists, skip — we don't want to spam comments while CI churns.
func (a *SAAgent) flagForCIFailure(repo string, pr gitea.PullRequest, cs *gitea.CombinedStatus) {
	cms, _ := a.Gitea.ListComments(repo, pr.Number)
	for _, c := range cms {
		if strings.HasPrefix(c.Body, gitea.MarkerPrefix) && strings.Contains(c.Body, "sha="+pr.Head.Sha) {
			return // already flagged or already reviewed for this SHA
		}
	}
	if revs, err := a.Gitea.ListPRReviews(repo, pr.Number); err == nil {
		for _, r := range revs {
			if strings.Contains(r.Body, "sha="+pr.Head.Sha) {
				return
			}
		}
	}
	shortSha := pr.Head.Sha
	if len(shortSha) > 8 {
		shortSha = shortSha[:8]
	}
	var b strings.Builder
	// decision="ci-failed" — distinct from real review verdicts ("approve" /
	// "comment") so reviewOne doesn't cache this as a binding decision and
	// keep re-applying review-failed after CI goes green for the same SHA.
	b.WriteString(gitea.MakeReviewMarker(pr.Head.Sha, a.Self.Name, "ci-failed"))
	b.WriteString("\n\n## ⚠️ CI 未通过，跳过代码评审\n\nPR head (`")
	b.WriteString(shortSha)
	b.WriteString("`) 的 CI 汇总状态为 `")
	b.WriteString(cs.State)
	b.WriteString("`。在 CI 变绿之前不进行代码评审——红 CI 上的 diff 评审是浪费工作量。\n\n失败的 check：\n")
	fails := 0
	for _, s := range cs.Statuses {
		if s.State == "failure" || s.State == "error" {
			fmt.Fprintf(&b, "- ❌ `%s` (state=%s)\n", s.Context, s.State)
			fails++
		}
	}
	if fails == 0 {
		b.WriteString("- （无具体子项；汇总已 failure/error）\n")
	}
	b.WriteString("\n**Dev 排查顺序**（reworkOne 会拿到这条评论作为反馈）：\n")
	b.WriteString("1. `tea actions runs list --repo " + repo + " --output json` 找到 head_sha=`" + shortSha + "...` 的最新 run；\n")
	b.WriteString("2. `tea actions runs logs --repo " + repo + " <id>` 读真实失败日志；\n")
	b.WriteString("3. 先怀疑 `.gitea/workflows/ci.yml` 自身（checkout / env / 依赖 / 缺失变量），再怀疑业务代码；\n")
	b.WriteString("4. 修完 force-push 新 SHA；CI 变绿后 SA 才会做正式评审。\n\n审核未通过，请根据上述意见调整后重新提交。")
	if err := a.Gitea.CreatePRReview(repo, pr.Number, "COMMENT", b.String()); err != nil {
		tlog.Warnf(a.Name(), "ci-flag review %s#%d: %v (falling back to comment)", repo, pr.Number, err)
		if _, err := a.Gitea.Comment(repo, pr.Number, b.String()); err != nil {
			tlog.Warnf(a.Name(), "ci-flag comment %s#%d: %v", repo, pr.Number, err)
			return
		}
	}
	a.applyReviewLabels(repo, pr, false)
	tlog.Infof(a.Name(), "flagged %s#%d for CI failure (state=%s, %d failed checks)",
		repo, pr.Number, cs.State, fails)
}

// markerCarriers returns issue comments + PR reviews flattened into a single
// []Comment slice so marker-based lookups (HasReviewedMarker /
// FindReviewDecision) see every body where a review marker might live.
// Reviews go to /pulls/N/reviews; the fallback comment path uses
// /issues/N/comments. We must consult both.
func (a *SAAgent) markerCarriers(repo string, num int64) ([]gitea.Comment, error) {
	out, err := a.Gitea.ListComments(repo, num)
	if err != nil {
		return nil, err
	}
	if revs, err := a.Gitea.ListPRReviews(repo, num); err == nil {
		for _, r := range revs {
			out = append(out, gitea.Comment{ID: r.ID, Body: r.Body, User: r.User})
		}
	}
	return out, nil
}

// ---------- Auto-promote merged PRs to done (close) ----------

// implementsRe matches "Implements <owner>/<name>#<num>" — the format Dev writes
// in PR bodies (see internal/agent/dev.go). Both repo and number are captured.
var implementsRe = regexp.MustCompile(`Implements\s+([\w.\-]+/[\w.\-]+)#(\d+)`)

// promoteMergedPRs scans recently-closed merged PRs in repo, finds the issue
// they reference (via "Implements <repo>#<num>" in PR body), and flips that
// issue to done + state=closed directly. QA validation now happens in a
// release-qa batch task created by PM after all sub-issues land, not per-PR.
// A marker comment on the issue makes the operation idempotent.
func (a *SAAgent) promoteMergedPRs(ctx context.Context, repo string) error {
	prs, err := a.Gitea.ListClosedPRs(repo)
	if err != nil {
		return err
	}
	for _, pr := range prs {
		if !pr.Merged {
			continue
		}
		matches := implementsRe.FindStringSubmatch(pr.Body)
		if len(matches) != 3 {
			continue
		}
		issueRepo := matches[1]
		issueNum, _ := strconvAtoi(matches[2])
		if issueNum <= 0 {
			continue
		}
		marker := fmt.Sprintf("<!-- teagent-promoted-to-done pr=%s#%d -->", repo, pr.Number)
		cms, err := a.Gitea.ListComments(issueRepo, int64(issueNum))
		if err != nil {
			tlog.Warnf(a.Name(), "promote: list comments %s#%d: %v", issueRepo, issueNum, err)
			continue
		}
		alreadyDone := false
		for _, c := range cms {
			if strings.Contains(c.Body, marker) {
				alreadyDone = true
				break
			}
		}
		if alreadyDone {
			continue
		}
		is, err := a.Gitea.GetIssue(issueRepo, int64(issueNum))
		if err != nil {
			tlog.Warnf(a.Name(), "promote: get %s#%d: %v", issueRepo, issueNum, err)
			continue
		}
		if is.State == "closed" || is.HasLabel("done") {
			_, _ = a.Gitea.Comment(issueRepo, int64(issueNum), marker+"\n\n（无需变更：已 done/closed）")
			continue
		}
		labels, _ := a.Gitea.EnsureLabels(issueRepo)
		newIDs := []int64{}
		if id := labels["done"]; id != 0 {
			newIDs = append(newIDs, id)
		}
		if id := labels["teagent-managed"]; id != 0 {
			newIDs = append(newIDs, id)
		}
		if err := a.Gitea.ReplaceLabels(issueRepo, int64(issueNum), newIDs); err != nil {
			tlog.Warnf(a.Name(), "promote: relabel %s#%d: %v", issueRepo, issueNum, err)
			continue
		}
		body := fmt.Sprintf("%s\n\nPR %s#%d 已合并 → 标 `done` 关单，等待 release-qa 批量验证。", marker, repo, pr.Number)
		_, _ = a.Gitea.Comment(issueRepo, int64(issueNum), body)
		closed := "closed"
		if err := a.Gitea.EditIssue(issueRepo, int64(issueNum), gitea.EditIssueReq{State: &closed}); err != nil {
			tlog.Warnf(a.Name(), "promote: close %s#%d: %v", issueRepo, issueNum, err)
		}
		tlog.Infof(a.Name(), "promoted %s#%d to done+closed (via %s#%d)", issueRepo, issueNum, repo, pr.Number)
	}
	return nil
}

func strconvAtoi(s string) (int, error) {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("not a number: %q", s)
		}
		n = n*10 + int(c-'0')
	}
	return n, nil
}

func hasLabelInPR(pr gitea.PullRequest, name string) bool {
	for _, l := range pr.Labels {
		if l.Name == name {
			return true
		}
	}
	return false
}

func defaultStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func prefix(in []string, p string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = p + s
	}
	return out
}

// replaceAcceptanceBlock substitutes the `Acceptance:` block in an issue body
// with newBlock. The block runs from the line starting with "Acceptance:"
// (case-insensitive, leading whitespace allowed) through the last contiguous
// indented bullet line ("- ..." or "  - ..."). newBlock is expected to start
// with "Acceptance:" itself (LLM contract — see sa_redesign.md). Returns "" if
// no Acceptance block was found (caller should leave body untouched).
func replaceAcceptanceBlock(body, newBlock string) string {
	lines := strings.Split(body, "\n")
	startIdx := -1
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(strings.ToLower(t), "acceptance:") {
			startIdx = i
			break
		}
	}
	if startIdx < 0 {
		return ""
	}
	// Block ends at first line that is neither blank nor a bullet ("- ..." or
	// "  - ..." or "* ..." with leading indent).
	endIdx := startIdx + 1
	for endIdx < len(lines) {
		l := lines[endIdx]
		t := strings.TrimSpace(l)
		if t == "" {
			endIdx++
			continue
		}
		if strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") {
			endIdx++
			continue
		}
		break
	}
	// Trim trailing blank lines from the consumed range.
	for endIdx > startIdx+1 && strings.TrimSpace(lines[endIdx-1]) == "" {
		endIdx--
	}
	newLines := strings.Split(strings.TrimRight(newBlock, "\n"), "\n")
	out := append([]string{}, lines[:startIdx]...)
	out = append(out, newLines...)
	out = append(out, lines[endIdx:]...)
	return strings.Join(out, "\n")
}

// sanitizeBranchSlug normalizes the SA-supplied slug to git-branch-safe ASCII:
// lowercase, alphanumerics + dashes, collapsed dashes, max 40 chars. Returns
// "" if the input has no usable letters/digits — caller falls back to the
// title-derived slug.
func sanitizeBranchSlug(s string) string {
	var b strings.Builder
	prev := byte('-')
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prev = byte(r)
		case prev != '-':
			b.WriteByte('-')
			prev = '-'
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 40 {
		out = strings.TrimRight(out[:40], "-")
	}
	return out
}

