package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"teagent/internal/git"
	"teagent/internal/gitea"
	"teagent/internal/llm"
	tlog "teagent/internal/log"
	"teagent/internal/rainier"
)

// QAAgent: runs PM-gated batch QA against dev branch (release-qa label),
// plus env-setup tasks. Sub-issues close directly on PR merge; PM files a
// release-qa task once the whole epic lands. See CLAUDE.md §2.3 (release-qa
// gate).
type QAAgent struct{ *Deps }

func (a *QAAgent) Name() string { return a.Self.Name }
func (a *QAAgent) Role() string { return "qa" }

func (a *QAAgent) Tick(ctx context.Context) error {
	for _, repo := range a.ActiveRepos() {
		if a.IsMetaRepo(repo) {
			continue
		}
		if _, err := a.Gitea.EnsureLabels(repo); err != nil {
			tlog.Warnf(a.Name(), "labels %s: %v", repo, err)
			continue
		}
		// Refresh tests/qa-plan.md if DESIGN.md drifted. Runs before the
		// release-qa loop so each cycle sees the up-to-date plan.
		if err := a.maintainQAPlan(ctx, repo); err != nil {
			if errors.Is(err, llm.ErrCooldown) {
				return err
			}
			tlog.Warnf(a.Name(), "qa-plan %s: %v", repo, err)
		}
		// Batch QA: every open `release-qa` issue is one cycle to run against
		// dev HEAD. PM creates these once all Split-from sub-issues have closed.
		releases, err := a.Gitea.SearchIssuesByLabel(repo, []string{"release-qa"}, false)
		if err != nil {
			tlog.Warnf(a.Name(), "search release-qa %s: %v", repo, err)
			continue
		}
		for _, is := range releases {
			if is.PullRequest != nil {
				continue
			}
			if err := a.runRelease(ctx, repo, is); err != nil {
				tlog.Errorf(a.Name(), "release-qa %s#%d: %v", repo, is.Number, err)
				if errors.Is(err, llm.ErrCooldown) {
					return err
				}
			}
		}
		// Env-setup tasks: produce a docker test environment so downstream
		// feature sub-tasks can run. Output is uploaded as attachments and
		// labeled `env-ready` for PM to land into the meta repo's envs/.
		envIssues, err := a.Gitea.SearchIssuesByLabel(repo, []string{"qa-env-setup"}, false)
		if err != nil {
			tlog.Warnf(a.Name(), "search env-setup %s: %v", repo, err)
			continue
		}
		for _, is := range envIssues {
			if is.PullRequest != nil {
				continue
			}
			// Skip already-handed-off issues (env-ready label means we've
			// produced output; PM will close once landed into meta repo).
			if is.HasLabel("env-ready") {
				continue
			}
			if err := a.runEnvSetup(ctx, repo, is); err != nil {
				tlog.Errorf(a.Name(), "env-setup %s#%d: %v", repo, is.Number, err)
				if errors.Is(err, llm.ErrCooldown) {
					return err
				}
			}
		}
	}
	return nil
}

type qaOutput struct {
	Script   string `json:"script"`
	Lang     string `json:"lang"` // bash | python
	Devices  []string `json:"devices"` // optional override
	Notes    string `json:"notes"`
}

// qaPlanOutput is the JSON shape from qa_plan.md. Plan markdown is written
// to disk by the LLM (Write tool) — see maintainQAPlan for why we don't
// pass it through JSON.
type qaPlanOutput struct {
	Summary string `json:"summary"`
}

// designShaPrefix is the leading 12 hex chars of sha256(DESIGN.md). Embedded
// in the qa-plan's first-line marker; used to detect drift cheaply without
// downloading the full plan body.
func designShaPrefix(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:12]
}

// extractPlanDesignSha pulls the design-sha value out of the plan's first
// line marker `<!-- design-sha=XXXXXXXXXXXX -->`. Returns "" if not found.
func extractPlanDesignSha(plan []byte) string {
	if len(plan) == 0 {
		return ""
	}
	// Only inspect first 200 bytes — marker must be on line 1.
	end := len(plan)
	if end > 200 {
		end = 200
	}
	line := string(plan[:end])
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	return gitea.ParseMarkerField(line, "design-sha=")
}

// maintainQAPlan refreshes tests/qa-plan.md when DESIGN.md drifts. The
// design-sha marker on the plan's first line lets us skip the LLM call
// entirely when nothing changed — cheap idempotent self-check.
func (a *QAAgent) maintainQAPlan(ctx context.Context, repo string) error {
	// Engineering branch is `dev` for PM-bootstrapped repos. Skip repos
	// that don't have one (test-only / pre-managed sandboxes); raw-file
	// reads can't tell us "branch missing" because Gitea silently falls
	// back to the default branch on the raw endpoint.
	branch := "dev"
	if ok, err := a.Gitea.HasBranch(repo, branch); err != nil {
		return err
	} else if !ok {
		return nil
	}

	design, err := a.Gitea.GetRawFile(repo, branch, "DESIGN.md")
	if err != nil || len(design) == 0 {
		// No DESIGN.md yet → SA hasn't designed the epic; skip silently.
		return nil
	}
	wantSha := designShaPrefix(design)

	cur, _ := a.Gitea.GetRawFile(repo, branch, "tests/qa-plan.md")
	if extractPlanDesignSha(cur) == wantSha {
		return nil // up to date
	}

	planPath := filepath.Join(os.TempDir(),
		fmt.Sprintf("qa-plan-%s.md", strings.ReplaceAll(repo, "/", "-")))
	_ = os.Remove(planPath)
	defer os.Remove(planPath)

	prompt, err := a.LLM.LoadPrompt("qa_plan", map[string]string{
		"REPO":         repo,
		"DESIGN_MD":    string(design),
		"CURRENT_PLAN": string(cur),
		"DESIGN_SHA":   wantSha,
		"PLAN_PATH":    planPath,
	})
	if err != nil {
		return err
	}
	var out qaPlanOutput
	if _, err := a.LLM.CallJSON(ctx, a.CallOptsExt(llm.CallOpts{
		Stdin:          prompt,
		PermissionMode: "bypassPermissions",
	}), &out); err != nil {
		return err
	}
	planBytes, err := os.ReadFile(planPath)
	if err != nil {
		return fmt.Errorf("LLM did not write %s: %w", planPath, err)
	}
	body := strings.TrimSpace(string(planBytes))
	if body == "" {
		return fmt.Errorf("LLM wrote empty %s", planPath)
	}
	// Self-check: the LLM should have stamped the design-sha we asked for.
	// If it ignored the placeholder, force-prepend a correct marker so the
	// next tick won't loop regenerating.
	if extractPlanDesignSha([]byte(body)) != wantSha {
		body = fmt.Sprintf("<!-- design-sha=%s -->\n%s", wantSha, body)
	}
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	msg := fmt.Sprintf("qa: refresh qa-plan (design-sha=%s)", wantSha)
	if s := strings.TrimSpace(out.Summary); s != "" {
		msg = fmt.Sprintf("qa: %s (design-sha=%s)", s, wantSha)
	}
	if err := a.Gitea.PutFile(repo, branch, "tests/qa-plan.md", msg, []byte(body)); err != nil {
		return err
	}
	tlog.Infof(a.Name(), "qa-plan refreshed in %s@%s (design-sha=%s)", repo, branch, wantSha)
	return nil
}

// runRelease executes one batch QA cycle for a release-qa issue. Reads the
// PM-templated body to pick up scope/Test/Devices, regenerates an aggregate
// test script from qa-plan.md against `dev` HEAD, runs it, and records a
// pass/fail verdict. Failure path opens a BUG sub-issue (Split from epic +
// kind/bug + need-analysis) so SA picks it up via the standard split flow.
func (a *QAAgent) runRelease(ctx context.Context, repo string, is gitea.Issue) error {
	m := releaseQAMarkerRe.FindStringSubmatch(is.Body)
	if len(m) != 3 {
		return a.markReleaseQAScriptBug(repo, is,
			"release-qa issue body missing `<!-- teagent-release-qa epic=N cycle=K -->` marker", nil)
	}
	epicNum, _ := strconvAtoi(m[1])
	cycle, _ := strconvAtoi(m[2])

	test, envSpec, devices, acceptance := a.aggregateBatchConfig(repo, int64(epicNum))
	if test == "none" {
		return a.markReleaseQAPassed(repo, is, "Test=none across delivered sub-issues — nothing to validate", "")
	}
	if test == "" {
		// Empty Test fields across all sub-issues: try repo-level inference,
		// otherwise hand off to human.
		if t := a.inferTestKind(repo); t != "" {
			tlog.Infof(a.Name(), "release-qa %s#%d: Test missing across subs, inferring %q from repo content", repo, is.Number, t)
			test = t
		} else {
			return a.markReleaseQAScriptBug(repo, is, "no Test kind across sub-issues and repo has no inferable toolchain", nil)
		}
	}

	// Clone repo at dev branch — that's the integration target this gate guards.
	workdir := ""
	ws := git.New(a.Cfg.ReposDir, a.Self.Name, "", "", a.Cfg.Gitea.SSHHost)
	if tok, err := a.Self.Token(); err == nil {
		ws.HTTPSURL = a.Cfg.Gitea.URL
		ws.HTTPSUser = a.Self.GiteaUser
		ws.HTTPSToken = tok
	}
	if dir, err := ws.EnsureClone(ctx, repo, "dev"); err != nil {
		tlog.Warnf(a.Name(), "clone %s@dev: %v", repo, err)
	} else {
		workdir = dir
	}

	// For rainier mode, ensure DEVICES is populated with a real device name.
	// Otherwise LLM has been observed to invent "C1, C2, C3, ..." (cluster
	// names) and skip every device-side case as "no ADB device available"
	// (test/android-tri-player#36). aggregateBatchConfig pulls per-sub-issue
	// Devices: fields; if every sub-issue used "default" without naming, we
	// fall back to pickDefaultRainierDevice — same as runRainier's fallback.
	if test == "rainier" && len(devices) == 0 {
		if d := a.pickDefaultRainierDevice(ctx); d != "" {
			tlog.Infof(a.Name(), "release-qa %s#%d: aggregated Devices empty, defaulting to %q from rainier list", repo, is.Number, d)
			devices = []string{d}
		}
	}
	planBytes, _ := a.Gitea.GetRawFile(repo, "dev", "tests/qa-plan.md")
	prompt, err := a.LLM.LoadPrompt("qa_batch_generate", map[string]string{
		"REPO":           repo,
		"BRANCH":         "dev",
		"WORKDIR":        workdir,
		"RELEASE_QA_NUM": fmt.Sprint(is.Number),
		"EPIC_NUM":       fmt.Sprint(epicNum),
		"CYCLE":          fmt.Sprint(cycle),
		"TEST_KIND":      test,
		"ENV_SPEC":       envSpec,
		"DEVICES":        strings.Join(devices, ","),
		"ACCEPTANCE":     acceptance,
		"QA_PLAN":        string(planBytes),
	})
	if err != nil {
		return err
	}
	var out qaOutput
	callOpts := llm.CallOpts{Stdin: prompt, WorkDir: workdir, PermissionMode: "bypassPermissions"}
	if _, err := a.LLM.CallJSON(ctx, a.CallOptsExt(callOpts), &out); err != nil {
		return err
	}
	if strings.TrimSpace(out.Script) == "" {
		return a.markReleaseQAScriptBug(repo, is, "QA agent produced empty script", nil)
	}

	ext := ".sh"
	interp := []string{"bash"}
	if strings.ToLower(out.Lang) == "python" {
		ext = ".py"
		interp = []string{"python3"}
	}
	tmp := filepath.Join(os.TempDir(), fmt.Sprintf("release-qa-%s-%d%s", strings.ReplaceAll(repo, "/", "-"), is.Number, ext))
	if err := os.WriteFile(tmp, []byte(out.Script), 0o755); err != nil {
		return err
	}
	defer os.Remove(tmp)

	var (
		log     string
		runErr  error
		artifacts string
	)
	switch test {
	case "local-gpu", "local":
		log, runErr = a.runLocal(ctx, interp, tmp, workdir)
	case "docker":
		if envSpec == "" {
			return a.markReleaseQAScriptBug(repo, is, "Test=docker requires EnvSpec across sub-issues", nil)
		}
		if workdir == "" {
			return a.markReleaseQAScriptBug(repo, is, "Test=docker requires a checked-out workdir (clone failed)", nil)
		}
		log, runErr = a.runDocker(ctx, envSpec, tmp, workdir)
	case "rainier":
		dev := ""
		if len(out.Devices) > 0 {
			dev = out.Devices[0]
		} else if len(devices) > 0 {
			dev = devices[0]
		} else if d := a.pickDefaultRainierDevice(ctx); d != "" {
			tlog.Infof(a.Name(), "release-qa %s#%d: Devices missing, defaulting to %q", repo, is.Number, d)
			dev = d
		}
		if dev == "" {
			return a.markReleaseQAScriptBug(repo, is, "rainier release-qa requires Devices: field (no ADB device available to default to)", nil)
		}
		if workdir == "" {
			return a.markReleaseQAScriptBug(repo, is, "rainier release-qa requires a checked-out workdir (clone failed)", nil)
		}
		// release-qa runs the aggregate script on the *host* (cwd =
		// workdir) — gives it the cloned source tree, gradle, git,
		// DESIGN.md. Device-side checks must be packaged as inline
		// sub-scripts and dispatched via `rainier run <dev> ...` from
		// inside the host script. Pushing the whole script to the rainier
		// node breaks every host-only case (mixed qa-plan can't be split
		// at runtime — see test/android-tri-player#27).
		log, runErr = a.runLocal(ctx, interp, tmp, workdir)
		artifacts = a.captureRainierSnapshot(ctx, repo, is.Number, dev)
	case "external":
		return a.handoffExternalRelease(repo, is, out.Script, out.Lang)
	default:
		return a.markReleaseQAScriptBug(repo, is, "unknown Test kind: "+test, nil)
	}

	if runErr == nil {
		return a.markReleaseQAPassed(repo, is, log, artifacts)
	}

	triage, verdict, missingTools := a.triageBatchFailure(ctx, repo, is, out.Script, log)
	switch verdict {
	case "qa-script-bug":
		return a.markReleaseQAScriptBug(repo, is, fmt.Sprintf("execution failed: %v", runErr),
			[]string{log, triage, artifacts})
	case "qa-env-gap":
		// release-qa env Dockerfile is missing tools — file a qa-env-setup
		// task to amend the existing env, NOT a dev-bug. Dev can't fix this
		// (env lives in meta_repo/envs/, Dev only touches code repos).
		return a.failReleaseWithEnvAmend(ctx, repo, is, int64(epicNum), cycle, out.Script, log, triage, missingTools, runErr, artifacts)
	}
	// dev-bug / env-issue / design-overspec / unclear → file BUG and fail the cycle.
	return a.failReleaseWithBug(ctx, repo, is, int64(epicNum), cycle, out.Script, log, triage, runErr, artifacts)
}

// aggregateBatchConfig walks every Split-from #<epic> sub-issue (any state)
// and collects a unified Test/EnvSpec/Devices choice plus aggregated
// acceptance criteria. Test takes the most common non-empty value across
// sub-issues; "none" wins only when ALL agree on it. Devices is the union.
func (a *QAAgent) aggregateBatchConfig(repo string, epicNum int64) (test, envSpec string, devices []string, acceptance string) {
	subs, err := a.Gitea.SearchIssuesAllStates(repo, nil, false)
	if err != nil {
		return "", "", nil, ""
	}
	counts := map[string]int{}
	envCounts := map[string]int{}
	devSet := map[string]bool{}
	var acc []string
	considered := 0
	noneAgreed := 0
	for _, s := range subs {
		if s.PullRequest != nil || s.Number == epicNum {
			continue
		}
		mm := splitFromQARe.FindStringSubmatch(s.Body)
		if len(mm) < 2 {
			continue
		}
		n, _ := strconvAtoi(mm[1])
		if int64(n) != epicNum {
			continue
		}
		// Skip BUG bookkeeping issues filed by past failed cycles — they
		// describe the *failure*, not the surface to test.
		if s.HasLabel("kind/bug") {
			continue
		}
		f := gitea.ParseIssueFields(s.Body)
		considered++
		if f.Test == "none" {
			noneAgreed++
		} else if f.Test != "" {
			counts[f.Test]++
		}
		if e := strings.TrimSpace(f.Extra["envspec"]); e != "" {
			envCounts[e]++
		}
		for _, d := range f.Devices {
			d = strings.TrimSpace(d)
			if d != "" {
				devSet[d] = true
			}
		}
		for _, ln := range f.Acceptance {
			ln = strings.TrimSpace(ln)
			if ln != "" {
				acc = append(acc, fmt.Sprintf("- (#%d) %s", s.Number, ln))
			}
		}
	}
	if considered > 0 && noneAgreed == considered {
		return "none", "", nil, ""
	}
	for k, c := range counts {
		if test == "" || c > counts[test] {
			test = k
		}
	}
	for k, c := range envCounts {
		if envSpec == "" || c > envCounts[envSpec] {
			envSpec = k
		}
	}
	for d := range devSet {
		devices = append(devices, d)
	}
	acceptance = strings.Join(acc, "\n")
	return
}

// splitFromQARe is a local copy of the splitFromRe pattern used by PM. We
// rely on the marker form `Split from #N` written into BUG/sub-issue bodies.
var splitFromQARe = regexp.MustCompile(`(?i)Split from #(\d+)`)

// triageBatchFailure classifies a release-qa failure. Verdict subset:
// dev-bug | qa-script-bug | env-issue | qa-env-gap | unclear (no
// design-overspec — that path is gone in batch mode; design-vs-impl
// questions become BUG issues with need-analysis and SA decides).
//
// Returns (markdown, verdict, missingTools). missingTools is non-empty only
// when verdict=="qa-env-gap"; it lists tools the env Dockerfile must add.
func (a *QAAgent) triageBatchFailure(ctx context.Context, repo string, is gitea.Issue, script, log string) (string, string, []string) {
	prompt, err := a.LLM.LoadPrompt("qa_triage", map[string]string{
		"REPO":      repo,
		"ISSUE_NUM": fmt.Sprint(is.Number),
		"TITLE":     is.Title,
		"BODY":      truncate(is.Body, 4000),
		"SCRIPT":    truncate(script, 4000),
		"LOG":       truncate(log, 6000),
	})
	if err != nil {
		tlog.Warnf(a.Name(), "triage prompt %s#%d: %v", repo, is.Number, err)
		return "", "", nil
	}
	var t struct {
		Verdict         string   `json:"verdict"`
		Analysis        string   `json:"analysis"`
		SuggestedAction string   `json:"suggested_action"`
		MissingTools    []string `json:"missing_tools"`
	}
	// Triage is short-text classification (4 verdict slots + a paragraph of
	// analysis) — Haiku handles it without quality loss. Misclassification
	// blast radius is small: dev-bug vs qa-env-gap vs qa-script-bug routes
	// to different downstream paths but all land at human-visible state.
	if _, err := a.LLM.CallJSON(ctx, a.CallOptsHaiku(prompt), &t); err != nil {
		tlog.Warnf(a.Name(), "triage call %s#%d: %v", repo, is.Number, err)
		return "", "", nil
	}
	if t.Verdict == "" {
		return "", "", nil
	}
	emoji := map[string]string{
		"dev-bug":       "🐛",
		"qa-script-bug": "🧪",
		"env-issue":     "🌐",
		"qa-env-gap":    "📦",
		"unclear":       "❓",
	}[t.Verdict]
	if emoji == "" {
		emoji = "❓"
	}
	md := fmt.Sprintf("\n\n### %s QA 分析 — `%s`\n\n%s\n\n**建议行动：** %s\n",
		emoji, t.Verdict, strings.TrimSpace(t.Analysis), strings.TrimSpace(t.SuggestedAction))
	return md, t.Verdict, t.MissingTools
}

// failReleaseWithBug closes the release-qa issue with `release-qa-failed`
// and files a BUG sub-issue under the epic so SA's standard split/Dev flow
// picks up the work. The BUG body carries the failing log + triage + a
// `Split from #<epic>` marker so PM's `allDone` check naturally blocks the
// next release-qa cycle until it's resolved.
func (a *QAAgent) failReleaseWithBug(ctx context.Context, repo string, is gitea.Issue, epicNum int64, cycle int, script, log, triage string, runErr error, artifacts string) error {
	bugBody := a.composeBugBody(repo, is.Number, epicNum, cycle, runErr, log, triage)
	labels, _ := a.Gitea.EnsureLabels(repo)
	ids := []int64{}
	for _, name := range []string{"kind/bug", "need-analysis", "teagent-managed"} {
		if id := labels[name]; id != 0 {
			ids = append(ids, id)
		}
	}
	title := fmt.Sprintf("[bug] release-qa cycle %d failed under epic #%d", cycle, epicNum)
	bug, err := a.Gitea.CreateIssue(repo, gitea.CreateIssueReq{
		Title:  title,
		Body:   bugBody,
		Labels: ids,
	})
	if err != nil {
		// On BUG creation failure, still mark the release-qa as failed so we
		// don't loop; PM will re-evaluate next tick.
		tlog.Errorf(a.Name(), "file bug %s (epic #%d cycle %d): %v", repo, epicNum, cycle, err)
		return a.markReleaseQAFailed(repo, is, "(failed to file BUG sub-issue: "+err.Error()+")", log, triage, artifacts)
	}
	tlog.Warnf(a.Name(), "release-qa %s#%d failed cycle %d → filed BUG #%d", repo, is.Number, cycle, bug.Number)
	bugLink := fmt.Sprintf("filed BUG #%d", bug.Number)
	return a.markReleaseQAFailed(repo, is, bugLink, log, triage, artifacts)
}

// failReleaseWithEnvAmend is the qa-env-gap path: triage decided the failure
// is caused by tools missing from the release-qa env Dockerfile (e.g. UI cases
// need Playwright/Chromium but the docker env never installed them). Filing a
// dev-bug here would be wrong — Dev can't fix env Dockerfiles (those live in
// meta_repo/envs/, owned by QA + PM). Instead we file a `qa-env-setup`
// sub-issue (Split from epic) so QA's runEnvSetup picks it up next tick to
// amend the existing env, and PM lands the new Dockerfile.
//
// release-qa is still marked failed so PM gates the next cycle on the env
// fix landing — same dependency model as a dev-bug.
func (a *QAAgent) failReleaseWithEnvAmend(ctx context.Context, repo string, is gitea.Issue, epicNum int64, cycle int, script, log, triage string, missingTools []string, runErr error, artifacts string) error {
	envSpec := ""
	if f := gitea.ParseIssueFields(is.Body); f.Extra != nil {
		envSpec = f.Extra["envspec"]
	}

	body := a.composeEnvAmendBody(repo, is.Number, epicNum, cycle, envSpec, missingTools, runErr, log, triage)
	labels, _ := a.Gitea.EnsureLabels(repo)
	ids := []int64{}
	for _, name := range []string{"qa-env-setup", "teagent-managed"} {
		if id := labels[name]; id != 0 {
			ids = append(ids, id)
		}
	}
	title := fmt.Sprintf("[qa-env] amend env after release-qa cycle %d (epic #%d)", cycle, epicNum)
	envIssue, err := a.Gitea.CreateIssue(repo, gitea.CreateIssueReq{
		Title:  title,
		Body:   body,
		Labels: ids,
	})
	if err != nil {
		tlog.Errorf(a.Name(), "file env-amend %s (epic #%d cycle %d): %v", repo, epicNum, cycle, err)
		return a.markReleaseQAFailed(repo, is, "(failed to file qa-env-setup sub-issue: "+err.Error()+")", log, triage, artifacts)
	}
	tlog.Warnf(a.Name(), "release-qa %s#%d cycle %d → filed qa-env-setup #%d (missing=%v)",
		repo, is.Number, cycle, envIssue.Number, missingTools)
	link := fmt.Sprintf("filed qa-env-setup #%d (env Dockerfile needs amending: %s)",
		envIssue.Number, strings.Join(missingTools, ", "))
	return a.markReleaseQAFailed(repo, is, link, log, triage, artifacts)
}

// composeEnvAmendBody renders a qa-env-setup amend issue body. Format
// matches what runEnvSetup expects: Acceptance + EnvSpec field + "what to add"
// section. The LLM running runEnvSetup will read the existing env's
// Dockerfile from meta_repo and produce v2 with the listed tools added.
func (a *QAAgent) composeEnvAmendBody(repo string, releaseQANum int64, epicNum int64, cycle int, envSpec string, missingTools []string, runErr error, log, triage string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Split from #%d\n\n", epicNum)
	if envSpec != "" {
		fmt.Fprintf(&b, "EnvSpec: %s\n\n", envSpec)
	}
	b.WriteString("Acceptance:\n")
	b.WriteString("- 修订现有 env Dockerfile（**保留 env 名不变**），把下面列出的工具/包装上；其它已有内容不改。\n")
	b.WriteString("- 镜像重 build 后，原本因缺工具被打 `ENV-GAP:` 的 case 至少能跑起来（不要求 PASS，只要求不再 ENV-GAP）。\n")
	b.WriteString("- 在 env 的 README.md 里新增一段说明这次加了什么、为什么加（引用 release-qa 失败的 case 列表作为出处）。\n\n")
	fmt.Fprintf(&b, "## Origin\n本任务由 QA 在 release-qa #%d (cycle %d) 失败后自动开出——triage 判定 verdict=`qa-env-gap`，意味着 dev 代码不一定有问题，但当前 release-qa env 缺工具导致一整段 case 被 SKIP，等于裸奔上线。**不要**把这条派给 SA / Dev 当 dev-bug，env Dockerfile 在 meta repo 由 QA 维护。\n\n", releaseQANum, cycle)
	if envSpec != "" {
		fmt.Fprintf(&b, "## Env to amend\n`envs/%s/`（已存在；本任务 amend，不新建）。\n\n", envSpec)
		fmt.Fprintf(&b, "先 `tea f view --repo %s -b main envs/%s/Dockerfile` 读现状，再产出 v2。\n\n", "{{META_REPO}}", envSpec)
	} else {
		b.WriteString("## Env to amend\n（release-qa issue 未声明 EnvSpec——你需要从 release-qa scope 里推断当前用的是哪个 env，或新建一个并把 EnvSpec 字段写到 release-qa issue 里。）\n\n")
	}
	if len(missingTools) > 0 {
		b.WriteString("## Missing tools (按出现频次倒序，从 ENV-GAP 行聚合)\n")
		for _, t := range missingTools {
			fmt.Fprintf(&b, "- %s\n", t)
		}
		b.WriteString("\n安装姿势按 `qa_env_setup.md` 的工具触发词表选；不知道怎么装就读现有 env Dockerfile 的安装风格沿用。\n\n")
	}
	fmt.Fprintf(&b, "## Symptom\n```\n%s\n```\n\n", strings.TrimSpace(fmt.Sprintf("execution error: %v", runErr)))
	fmt.Fprintf(&b, "## Log tail\n```\n%s\n```\n", truncate(log, 6000))
	if strings.TrimSpace(triage) != "" {
		b.WriteString(triage)
	}
	fmt.Fprintf(&b, "\n<!-- qa-env-amend release-qa=%d cycle=%d epic=%d -->\n", releaseQANum, cycle, epicNum)
	return b.String()
}

// composeBugBody renders the BUG issue body with the standard sub-issue
// shape (Split from + Acceptance + a QA failure section). SA's split prompt
// reads this verbatim.
func (a *QAAgent) composeBugBody(repo string, releaseQANum int64, epicNum int64, cycle int, runErr error, log, triage string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Split from #%d\n\n", epicNum)
	b.WriteString("Acceptance:\n- The dev-branch behavior described below must match DESIGN.md / qa-plan.md and pass the next release-qa cycle.\n\n")
	fmt.Fprintf(&b, "## Origin\nFiled by QA after release-qa #%d (cycle %d) failed against `dev` HEAD.\n\n", releaseQANum, cycle)
	fmt.Fprintf(&b, "## Symptom\n```\n%s\n```\n\n", strings.TrimSpace(fmt.Sprintf("execution error: %v", runErr)))
	fmt.Fprintf(&b, "## Log tail\n```\n%s\n```\n", truncate(log, 6000))
	if strings.TrimSpace(triage) != "" {
		b.WriteString(triage)
	}
	fmt.Fprintf(&b, "\n<!-- qa-batch-bug release-qa=%d cycle=%d epic=%d -->\n", releaseQANum, cycle, epicNum)
	return b.String()
}

// markReleaseQAPassed labels the release-qa issue release-qa-passed and
// closes it. PM's next tick sees the verdict and cuts the release.
func (a *QAAgent) markReleaseQAPassed(repo string, is gitea.Issue, log, artifacts string) error {
	labels, _ := a.Gitea.EnsureLabels(repo)
	ids := []int64{}
	for _, name := range []string{"release-qa", "release-qa-passed", "teagent-managed"} {
		if id := labels[name]; id != 0 {
			ids = append(ids, id)
		}
	}
	if err := a.Gitea.ReplaceLabels(repo, is.Number, ids); err != nil {
		return err
	}
	body := fmt.Sprintf("%s\n\n✅ release-qa passed — PM may cut the release.\n\n```\n%s\n```%s",
		gitea.MakeMarker(fmt.Sprintf("release-qa-pass-%d", is.Number), a.Self.Name),
		truncate(log, 6000), artifacts)
	_, _ = a.Gitea.Comment(repo, is.Number, body)
	closed := "closed"
	if err := a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{State: &closed}); err != nil {
		tlog.Warnf(a.Name(), "close release-qa %s#%d: %v", repo, is.Number, err)
	}
	tlog.Infof(a.Name(), "release-qa passed %s#%d", repo, is.Number)
	return nil
}

// markReleaseQAFailed labels the release-qa issue release-qa-failed and
// closes it. PM's next tick will wait for new BUG sub-issues to close
// before kicking off another cycle.
func (a *QAAgent) markReleaseQAFailed(repo string, is gitea.Issue, summary, log, triage, artifacts string) error {
	labels, _ := a.Gitea.EnsureLabels(repo)
	ids := []int64{}
	for _, name := range []string{"release-qa", "release-qa-failed", "teagent-managed"} {
		if id := labels[name]; id != 0 {
			ids = append(ids, id)
		}
	}
	if err := a.Gitea.ReplaceLabels(repo, is.Number, ids); err != nil {
		return err
	}
	// Failure fingerprint — used by PM to detect convergence failures (two
	// consecutive cycles failing with the same root cause). Hash inputs are
	// chosen to be stable across "same root cause, different log timestamps":
	// triage (verdict + analysis) is the primary signal; we add a coarse
	// truncated log so a triage-less failure still produces a discriminator.
	fp := ContentHash("rqa-fp",
		strings.TrimSpace(triage),
		truncate(log, 1024))
	fpMarker := fmt.Sprintf("<!-- teagent-rqa-fp fp=%s -->", fp)
	body := fmt.Sprintf("%s\n%s\n\n❌ release-qa failed — %s.\n\n```\n%s\n```%s%s",
		gitea.MakeMarker(fmt.Sprintf("release-qa-fail-%d", is.Number), a.Self.Name),
		fpMarker,
		summary, truncate(log, 6000), triage, artifacts)
	_, _ = a.Gitea.Comment(repo, is.Number, body)
	closed := "closed"
	if err := a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{State: &closed}); err != nil {
		tlog.Warnf(a.Name(), "close release-qa %s#%d: %v", repo, is.Number, err)
	}
	return nil
}

// markReleaseQAScriptBug is for failures we cannot route to Dev (the qa-plan
// or batch generator itself misbehaved). Labels the release-qa issue with
// `need-human` so PM/operator can intervene; no BUG sub-issue is filed.
//
// **Leaves the issue open** on purpose — closed + need-human is
// invisible to humans browsing open issues. PM's findReleaseQA also
// handles open with verdict labels, so this won't confuse the cycle
// state machine.
func (a *QAAgent) markReleaseQAScriptBug(repo string, is gitea.Issue, reason string, extras []string) error {
	labels, _ := a.Gitea.EnsureLabels(repo)
	ids := []int64{}
	for _, name := range []string{"release-qa", "need-human", "teagent-managed"} {
		if id := labels[name]; id != 0 {
			ids = append(ids, id)
		}
	}
	if err := a.Gitea.ReplaceLabels(repo, is.Number, ids); err != nil {
		return err
	}
	body := fmt.Sprintf("%s\n\n🧑 release-qa cannot proceed — %s\n\nFix `tests/qa-plan.md` (drop / rewrite offending case + bump `<!-- design-sha=... -->` to force regen) or amend DESIGN.md, then drop the `need-human` label so PM resumes the cycle.\n\n%s",
		gitea.MakeMarker(fmt.Sprintf("release-qa-script-bug-%d", is.Number), a.Self.Name),
		reason,
		strings.Join(extras, "\n\n"))
	_, _ = a.Gitea.Comment(repo, is.Number, body)
	tlog.Warnf(a.Name(), "release-qa %s#%d → need-human (open): %s", repo, is.Number, reason)
	return nil
}

// handoffExternalRelease handles Test=external for batch QA: upload the
// generated script as an attachment, hand off to a human, and label
// release-qa with need-human so PM doesn't try to auto-cut the release.
func (a *QAAgent) handoffExternalRelease(repo string, is gitea.Issue, script, lang string) error {
	ext := ".sh"
	mime := "text/x-shellscript"
	if strings.ToLower(lang) == "python" {
		ext = ".py"
		mime = "text/x-python"
	}
	name := fmt.Sprintf("release-qa-%d%s", is.Number, ext)
	if _, err := a.Gitea.UploadIssueAttachment(repo, is.Number, name, mime, []byte(script)); err != nil {
		tlog.Warnf(a.Name(), "upload external release-qa %s#%d: %v", repo, is.Number, err)
	}
	return a.markReleaseQAScriptBug(repo, is,
		fmt.Sprintf("Test=external — please run `%s` against dev branch and either pass (label `release-qa-passed`, close) or file a `kind/bug` issue and label `release-qa-failed`", name),
		[]string{fmt.Sprintf("```\n%s\n```", truncate(script, 4000))})
}

// captureRainierSnapshot uploads a final-state screenshot of the DUT to the
// issue and returns inline markdown for the comment body. Prefers ADB
// screencap (real DUT output, PNG) when the device's USB-ADB is up;
// otherwise falls back to the HDMI grabber (JPEG; sometimes test patterns
// like color bars on broken setups).
//
// All failures are non-fatal (logged + empty string returned).
func (a *QAAgent) captureRainierSnapshot(ctx context.Context, repo string, num int64, device string) string {
	c, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	r := rainier.New(a.Self.RainierConfig)
	slug := strings.ReplaceAll(repo, "/", "-")

	// ADB path preferred — produces actual UI bytes.
	if r.DeviceADBAvailable(c, device) {
		name := fmt.Sprintf("qa-%s-%d-final.png", slug, num)
		path := filepath.Join(os.TempDir(), name)
		defer os.Remove(path)
		if err := r.SnapshotADB(c, device, path); err == nil {
			return uploadSnapshot(a, repo, num, device, "ADB", name, "image/png", path)
		} else {
			tlog.Warnf(a.Name(), "adb snapshot %s#%d (%s): %v — falling back to HDMI", repo, num, device, err)
		}
	}

	// HDMI fallback (also the path when ADB is genuinely unavailable).
	name := fmt.Sprintf("qa-%s-%d-final.jpg", slug, num)
	path := filepath.Join(os.TempDir(), name)
	defer os.Remove(path)
	if _, err := r.Snapshot(c, device, path); err != nil {
		tlog.Warnf(a.Name(), "hdmi snapshot %s#%d (%s): %v", repo, num, device, err)
		return ""
	}
	return uploadSnapshot(a, repo, num, device, "HDMI", name, "image/jpeg", path)
}

func uploadSnapshot(a *QAAgent, repo string, num int64, device, method, name, mime, path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		tlog.Warnf(a.Name(), "read snapshot %s: %v", path, err)
		return ""
	}
	att, err := a.Gitea.UploadIssueAttachment(repo, num, name, mime, data)
	if err != nil {
		tlog.Warnf(a.Name(), "upload snapshot %s#%d: %v", repo, num, err)
		return ""
	}
	return fmt.Sprintf("\n\n📷 终态截图（%s / device=%s）：\n\n![%s](%s)", method, device, name, att.BrowserDownloadURL)
}

func (a *QAAgent) runLocal(ctx context.Context, interp []string, script, workdir string) (string, error) {
	c, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	args := append(append([]string{}, interp[1:]...), script)
	cmd := exec.CommandContext(c, interp[0], args...)
	if workdir != "" {
		cmd.Dir = workdir
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (a *QAAgent) runRainier(ctx context.Context, device, script string) (string, error) {
	r := rainier.New(a.Self.RainierConfig)
	out, err := r.Run(ctx, device, script, 30*time.Minute)
	if err != nil {
		return out, err
	}
	// rainier CLI returns 0 as long as dispatch to the device succeeded —
	// the device-side script's exit code is embedded in the output as
	// `Process finished with return code N`. Without parsing this we'd
	// mark fail-as-pass (test/android-math-game#33: FATAL DESIGN.md
	// missing + return code 2 was reported as ✅ QA passed).
	if rc := parseRainierExit(out); rc != 0 {
		return out, fmt.Errorf("script exited with return code %d", rc)
	}
	return out, nil
}

// parseRainierExit extracts the device-side exit code from a `rainier run`
// transcript. Returns 0 when no marker is found (treat as pass — same as
// historical behavior, but most successful runs do print "return code 0").
// When multiple markers appear (rare), the last one wins.
func parseRainierExit(out string) int {
	const marker = "Process finished with return code "
	idx := strings.LastIndex(out, marker)
	if idx < 0 {
		return 0
	}
	tail := out[idx+len(marker):]
	end := 0
	for end < len(tail) && tail[end] >= '0' && tail[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	rc := 0
	for i := 0; i < end; i++ {
		rc = rc*10 + int(tail[i]-'0')
	}
	return rc
}

// pickDefaultRainierDevice queries `rainier list` and returns the first
// device whose USB-ADB link is up (Fingerprint non-empty). Returns "" when
// the list is empty, the call errors, or no device has a working link.
// Used as fallback when an issue lacks the Devices field.
func (a *QAAgent) pickDefaultRainierDevice(ctx context.Context) string {
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r := rainier.New(a.Self.RainierConfig)
	devs, err := r.Devices(c)
	if err != nil || len(devs) == 0 {
		return ""
	}
	for _, d := range devs {
		if strings.TrimSpace(d.Fingerprint) != "" {
			return d.Name
		}
	}
	return ""
}

// runDocker fetches envs/<envName>/{Dockerfile,run.sh} from the meta repo,
// builds (cached by docker daemon) `teagent-env:<envName>`, and runs the QA
// script inside the container with workdir bind-mounted at /work. The image
// only carries the toolchain — the test script + workdir come in as mounts.
func (a *QAAgent) runDocker(ctx context.Context, envName, scriptPath, workdir string) (string, error) {
	dfBytes, err := a.Gitea.GetRawFile(a.Cfg.MetaRepo, "main", "envs/"+envName+"/Dockerfile")
	if err != nil {
		return "", fmt.Errorf("fetch Dockerfile for env %s: %w", envName, err)
	}
	rsBytes, err := a.Gitea.GetRawFile(a.Cfg.MetaRepo, "main", "envs/"+envName+"/run.sh")
	if err != nil {
		return "", fmt.Errorf("fetch run.sh for env %s: %w", envName, err)
	}
	dir, err := os.MkdirTemp("", "qa-env-"+strings.ReplaceAll(envName, "/", "-")+"-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), dfBytes, 0o644); err != nil {
		return "", err
	}
	runShPath := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(runShPath, rsBytes, 0o755); err != nil {
		return "", err
	}
	tag := "teagent-env:" + envName

	bctx, bcancel := context.WithTimeout(ctx, 20*time.Minute)
	defer bcancel()
	bcmd := exec.CommandContext(bctx, "docker", "build", "-q", "-t", tag, dir)
	if bout, berr := bcmd.CombinedOutput(); berr != nil {
		return string(bout), fmt.Errorf("docker build %s: %w", tag, berr)
	}

	rctx, rcancel := context.WithTimeout(ctx, 30*time.Minute)
	defer rcancel()
	args := []string{"run", "--rm",
		"-v", workdir + ":/work",
		"-v", scriptPath + ":/tmp/qa-script:ro",
		"-v", runShPath + ":/tmp/run.sh:ro",
		"-w", "/work",
		tag, "bash", "/tmp/run.sh", "/tmp/qa-script",
	}
	rcmd := exec.CommandContext(rctx, "docker", args...)
	out, err := rcmd.CombinedOutput()
	return string(out), err
}

// inferTestKind picks a sensible Test kind for issues whose body forgot
// to specify one. Looks at well-known manifest files on the repo's `dev`
// branch; returns "" when none of them match (caller escalates).
//
//   settings.gradle / settings.gradle.kts / app/build.gradle*  → rainier
//   go.mod / package.json / pyproject.toml / Cargo.toml        → local-gpu
func (a *QAAgent) inferTestKind(repo string) string {
	// Engineering branch is dev (PM bootstrap invariant). Skip if absent.
	if ok, err := a.Gitea.HasBranch(repo, "dev"); err != nil || !ok {
		return ""
	}
	hasFile := func(path string) bool {
		b, err := a.Gitea.GetRawFile(repo, "dev", path)
		return err == nil && len(b) > 0
	}
	// Android signals win — they imply UI behavior that local unit tests
	// can't fully verify (the same trap as test/android-tri-player#8 with
	// SA-chosen local-gpu and silent gradle-only QA).
	for _, p := range []string{"settings.gradle.kts", "settings.gradle", "app/build.gradle.kts", "app/build.gradle"} {
		if hasFile(p) {
			return "rainier"
		}
	}
	for _, p := range []string{"go.mod", "package.json", "pyproject.toml", "Cargo.toml", "Makefile"} {
		if hasFile(p) {
			return "local-gpu"
		}
	}
	return ""
}


// ---------- env-setup ----------

type envSetupOutput struct {
	EnvName    string `json:"env_name"`
	Reuse      bool   `json:"reuse"`
	Dockerfile string `json:"dockerfile"`
	RunSh      string `json:"run_sh"`
	Readme     string `json:"readme"`
	Notes      string `json:"notes"`
}

// runEnvSetup asks the LLM to produce a Dockerfile + run.sh + README for a
// new test env (or claim reuse of an existing one), uploads the three files
// as issue attachments, and labels the issue `env-ready` so PM will land it
// into <meta-repo>/envs/<env_name>/. Reuse path skips uploads and just
// records the chosen env name in a comment.
func (a *QAAgent) runEnvSetup(ctx context.Context, repo string, is gitea.Issue) error {
	f := gitea.ParseIssueFields(is.Body)
	envSpec := f.Extra["envspec"]
	prompt, err := a.LLM.LoadPrompt("qa_env_setup", map[string]string{
		"REPO":       repo,
		"META_REPO":  a.Cfg.MetaRepo,
		"ISSUE_NUM":  fmt.Sprint(is.Number),
		"TITLE":      is.Title,
		"BODY":       is.Body,
		"ENV_SPEC":   envSpec,
		"ACCEPTANCE": strings.Join(f.Acceptance, "\n- "),
	})
	if err != nil {
		return err
	}
	var out envSetupOutput
	// CallOptsExt: LLM uses `tea` to inspect existing meta-repo envs/ before
	// proposing a new one (avoid duplicates).
	if _, err := a.LLM.CallJSON(ctx, a.CallOptsExt(llm.CallOpts{Stdin: prompt}), &out); err != nil {
		return err
	}
	envName := strings.TrimSpace(out.EnvName)
	if envName == "" {
		return a.markEnvFailed(repo, is, "env-setup output missing env_name")
	}

	labels, _ := a.Gitea.EnsureLabels(repo)
	envReadyID := labels["env-ready"]
	mgID := labels["teagent-managed"]
	envSetupID := labels["qa-env-setup"]

	if out.Reuse {
		// Reuse path: no files to upload. Just record the decision so PM /
		// downstream tasks know which env to point at; do NOT add env-ready
		// (nothing for PM to land), keep `qa-env-setup` so the issue is
		// findable, and close.
		body := fmt.Sprintf("%s\n\n♻️ 复用现有 env `%s`，无需新建 Dockerfile。\n\n%s",
			gitea.MakeMarker(fmt.Sprintf("env-reuse-%d", is.Number), a.Self.Name),
			envName, strings.TrimSpace(out.Notes))
		_, _ = a.Gitea.Comment(repo, is.Number, body)
		// Persist EnvSpec into issue body for downstream visibility.
		if f.Extra == nil {
			f.Extra = map[string]string{}
		}
		f.Extra["envspec"] = envName
		nb := f.Render()
		_ = a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{Body: &nb})
		closed := "closed"
		_ = a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{State: &closed})
		tlog.Infof(a.Name(), "env-setup %s#%d reuses %s", repo, is.Number, envName)
		return nil
	}

	if strings.TrimSpace(out.Dockerfile) == "" || strings.TrimSpace(out.RunSh) == "" {
		return a.markEnvFailed(repo, is, "env-setup output missing dockerfile/run_sh")
	}
	// Upload three artifacts. Names are stable so PM's landing pass can find
	// them by name.
	uploads := []struct {
		name, mime, content string
	}{
		{"Dockerfile", "text/plain", out.Dockerfile},
		{"run.sh", "text/x-shellscript", out.RunSh},
		{"README.md", "text/markdown", strings.TrimSpace(out.Readme) + "\n"},
	}
	for _, u := range uploads {
		if _, err := a.Gitea.UploadIssueAttachment(repo, is.Number, u.name, u.mime, []byte(u.content)); err != nil {
			tlog.Warnf(a.Name(), "upload %s for %s#%d: %v", u.name, repo, is.Number, err)
			return a.markEnvFailed(repo, is, "attachment upload failed: "+err.Error())
		}
	}

	// Persist env_name into issue body Extra so PM can read it back.
	if f.Extra == nil {
		f.Extra = map[string]string{}
	}
	f.Extra["envspec"] = envName
	nb := f.Render()
	_ = a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{Body: &nb})

	// Label: keep qa-env-setup (so it's findable) + add env-ready so PM
	// wakes and lands the artifacts.
	ids := []int64{}
	if envSetupID != 0 {
		ids = append(ids, envSetupID)
	}
	if envReadyID != 0 {
		ids = append(ids, envReadyID)
	}
	if mgID != 0 {
		ids = append(ids, mgID)
	}
	if err := a.Gitea.ReplaceLabels(repo, is.Number, ids); err != nil {
		tlog.Warnf(a.Name(), "label env-ready %s#%d: %v", repo, is.Number, err)
	}

	body := fmt.Sprintf("%s\n\n📦 测试环境产出：`%s`\n\n```dockerfile\n%s\n```\n\n```bash\n%s\n```\n\n%s\n\nPM 会把以上 attachment 落到 `%s` 仓的 `envs/%s/` 目录；之后 `Test=docker` + `EnvSpec=%s` 即可调用。",
		gitea.MakeMarker(fmt.Sprintf("env-ready-%d", is.Number), a.Self.Name),
		envName,
		truncate(out.Dockerfile, 4000),
		truncate(out.RunSh, 1500),
		strings.TrimSpace(out.Notes),
		a.Cfg.MetaRepo, envName, envName)
	_, _ = a.Gitea.Comment(repo, is.Number, body)
	tlog.Infof(a.Name(), "env-setup %s#%d -> env-ready (env=%s)", repo, is.Number, envName)
	return nil
}

func (a *QAAgent) markEnvFailed(repo string, is gitea.Issue, reason string) error {
	body := fmt.Sprintf("%s\n\n❌ env-setup 失败: %s\n\n请人工 review 这条 issue 的需求字段。",
		gitea.MakeMarker(fmt.Sprintf("env-fail-%d", is.Number), a.Self.Name),
		reason)
	_, _ = a.Gitea.Comment(repo, is.Number, body)
	// Add need-human so PM picks this up.
	labels, _ := a.Gitea.EnsureLabels(repo)
	if humanID := labels["need-human"]; humanID != 0 {
		ids := []int64{humanID}
		for _, l := range is.Labels {
			if l.Name == "qa-env-setup" || l.Name == "teagent-managed" {
				ids = append(ids, l.ID)
			}
		}
		_ = a.Gitea.ReplaceLabels(repo, is.Number, ids)
	}
	tlog.Warnf(a.Name(), "env-setup failed %s#%d: %s", repo, is.Number, reason)
	return nil
}
