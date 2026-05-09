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

	"gopkg.in/yaml.v3"

	"teagent/internal/git"
	"teagent/internal/gitea"
	"teagent/internal/llm"
	tlog "teagent/internal/log"
)

// PMAgent: inbox triage, repo management, periodic summaries, memory upkeep.
type PMAgent struct{ *Deps }

// notify wraps Notify.Send: gated by config.Notify.NotifyEnabled, swallows
// errors (logged) so notification failures never break the agent loop.
func (a *PMAgent) notify(ctx context.Context, event, title, body string) {
	if !a.Cfg.Notify.NotifyEnabled(event) {
		return
	}
	if a.Notify == nil || !a.Notify.Enabled() {
		return
	}
	if err := a.Notify.Send(ctx, title, body); err != nil {
		tlog.Warnf(a.Name(), "notify(%s): %v", event, err)
	}
}

// issueLink renders a markdown link to a Gitea issue/PR — assumes web URL
// follows /<repo>/issues/<num> convention.
func (a *PMAgent) issueLink(repo string, num int64) string {
	return fmt.Sprintf("[%s#%d](%s/%s/issues/%d)", repo, num, strings.TrimRight(a.Cfg.Gitea.URL, "/"), repo, num)
}

func (a *PMAgent) Name() string { return a.Self.Name }
func (a *PMAgent) Role() string { return "pm" }

func (a *PMAgent) Tick(ctx context.Context) error {
	// 1. Inbox: process new requests in meta repo.
	if err := a.handleInbox(ctx); err != nil {
		tlog.Warnf(a.Name(), "inbox: %v", err)
		if errors.Is(err, llm.ErrCooldown) {
			return err // bubble to Loop so it can write the right cooldown
		}
	}
	// 1b. Delivery tracking: close inbox issues whose derived work is all done.
	if err := a.checkDeliveredInbox(ctx); err != nil {
		tlog.Warnf(a.Name(), "delivery: %v", err)
	}
	// 2. Escalation: rewrite memory in response to bad events.
	if err := a.handleEscalations(ctx); err != nil {
		tlog.Warnf(a.Name(), "escalations: %v", err)
		if errors.Is(err, llm.ErrCooldown) {
			return err
		}
	}
	// 3a. Liveness: are other agents alive? are queues backing up?
	if err := a.livenessCheck(ctx); err != nil {
		tlog.Warnf(a.Name(), "liveness: %v", err)
	}
	// 3b. Auto-merge SA-approved PRs.
	for _, repo := range a.ActiveRepos() {
		if a.IsMetaRepo(repo) {
			continue
		}
		if err := a.mergeApprovedPRs(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "merge %s: %v", repo, err)
		}
		// Sweep stale feat/* branches whose PR is already merged. Cheap;
		// no-op when nothing to clean. Catches branches that pre-date the
		// atomic delete-on-merge or any race that left them around.
		a.pruneMergedFeatureBranches(ctx, repo)
		// Sweep closed-but-need-human issues — closed + need-human is
		// contradictory (humans browse OPEN issues), happens when an old
		// path closed an issue and *then* someone added need-human, or
		// when need-human was added on a `done`-closed epic.
		a.reopenNeedHumanIssues(ctx, repo)
	}
	// 4. Periodic summaries — for each non-meta active repo.
	for _, repo := range a.ActiveRepos() {
		if a.IsMetaRepo(repo) {
			continue
		}
		if err := a.summarizeRepo(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "summary %s: %v", repo, err)
		}
	}
	// 4b. README edits: process kind/readme issues — PM directly rewrites
	// README.md on dev (no SA split, no Dev PR). Independent of release.
	for _, repo := range a.ActiveRepos() {
		if a.IsMetaRepo(repo) {
			continue
		}
		if err := a.handleReadmeEdits(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "readme-edit %s: %v", repo, err)
			if errors.Is(err, llm.ErrCooldown) {
				return err
			}
		}
	}
	// 5. Env landing: collect QA's env-setup output (Dockerfile + run.sh +
	// README) from issues labeled `env-ready` and commit them into the meta
	// repo's envs/<env_name>/ directory, then close the issue.
	for _, repo := range a.ActiveRepos() {
		if a.IsMetaRepo(repo) {
			continue
		}
		if err := a.landEnvSetup(ctx, repo); err != nil {
			tlog.Warnf(a.Name(), "env-land %s: %v", repo, err)
		}
	}
	return nil
}

// landEnvSetup scans `env-ready` open issues, downloads the three artifacts
// (Dockerfile / run.sh / README.md) attached by QA, and commits them into
// the meta repo at envs/<env_name>/ as a single batch commit. On success
// the source issue is closed with a marker comment so subsequent ticks
// skip it (idempotent).
func (a *PMAgent) landEnvSetup(ctx context.Context, repo string) error {
	if _, err := a.Gitea.EnsureLabels(repo); err != nil {
		return err
	}
	issues, err := a.Gitea.SearchIssuesByLabel(repo, []string{"env-ready"}, false)
	if err != nil {
		return err
	}
	for _, is := range issues {
		if is.PullRequest != nil {
			continue
		}
		// Dedup: skip if we've already landed this issue.
		comments, err := a.Gitea.ListComments(repo, is.Number)
		if err == nil {
			marker := fmt.Sprintf("env-landed-%d", is.Number)
			alreadyLanded := false
			for _, c := range comments {
				if strings.Contains(c.Body, "sha="+marker) {
					alreadyLanded = true
					break
				}
			}
			if alreadyLanded {
				continue
			}
		}
		f := gitea.ParseIssueFields(is.Body)
		envName := strings.TrimSpace(f.Extra["envspec"])
		if envName == "" {
			tlog.Warnf(a.Name(), "env-ready %s#%d missing EnvSpec; skip", repo, is.Number)
			continue
		}
		atts, err := a.Gitea.ListIssueAttachments(repo, is.Number)
		if err != nil {
			tlog.Warnf(a.Name(), "list attachments %s#%d: %v", repo, is.Number, err)
			continue
		}
		want := map[string]bool{"Dockerfile": true, "run.sh": true, "README.md": true}
		picked := map[string]gitea.Attachment{}
		for _, at := range atts {
			if want[at.Name] {
				if _, ok := picked[at.Name]; !ok {
					picked[at.Name] = at
				}
			}
		}
		if len(picked) < 3 {
			tlog.Warnf(a.Name(), "env-ready %s#%d missing one of Dockerfile/run.sh/README.md; have=%d",
				repo, is.Number, len(picked))
			continue
		}
		ops := make([]gitea.FileOp, 0, 3)
		failed := false
		for _, name := range []string{"Dockerfile", "run.sh", "README.md"} {
			data, err := a.Gitea.DownloadAttachment(picked[name])
			if err != nil {
				tlog.Warnf(a.Name(), "download %s for %s#%d: %v", name, repo, is.Number, err)
				failed = true
				break
			}
			ops = append(ops, gitea.NewFileOp("envs/"+envName+"/"+name, data))
		}
		if failed {
			continue
		}
		msg := fmt.Sprintf("env(%s): land from %s#%d", envName, repo, is.Number)
		if err := a.Gitea.PutFiles(a.Cfg.MetaRepo, "main", msg, ops); err != nil {
			tlog.Warnf(a.Name(), "land env %s into %s: %v", envName, a.Cfg.MetaRepo, err)
			continue
		}
		marker := gitea.MakeMarker(fmt.Sprintf("env-landed-%d", is.Number), a.Self.Name)
		body := fmt.Sprintf("%s\n\n✅ 已落地到 `%s/envs/%s/`。后续任务可用 `Test=docker` + `EnvSpec=%s` 调用。",
			marker, a.Cfg.MetaRepo, envName, envName)
		_, _ = a.Gitea.Comment(repo, is.Number, body)
		closed := "closed"
		_ = a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{State: &closed})
		tlog.Infof(a.Name(), "landed env %s from %s#%d", envName, repo, is.Number)
	}
	return nil
}

// ---------- summary (existing behaviour) ----------

func (a *PMAgent) summarizeRepo(ctx context.Context, repo string) error {
	if _, err := a.Gitea.EnsureLabels(repo); err != nil {
		return err
	}
	sticky, err := a.findOrCreateSticky(repo)
	if err != nil {
		return err
	}
	// Frequency gate: only summarize when no PM-marker comment was posted on
	// the sticky within SummaryInterval. Stateless — the truth is in Gitea
	// comments, not on local disk; daemon restart and config change behave
	// the same way users expect.
	if !a.summaryDue(repo, sticky.Number) {
		return nil
	}
	open, err := a.Gitea.SearchIssuesByLabel(repo, nil, false)
	if err != nil {
		return err
	}
	// Short-circuit: if the only open issue is the sticky itself, the repo is
	// idle — don't burn an LLM call to write "no work in progress" every day.
	// When new issues appear the sticky resumes naturally.
	idle := true
	for _, is := range open {
		if is.Number != sticky.Number {
			idle = false
			break
		}
	}
	if idle {
		tlog.Infof(a.Name(), "summary skipped: %s has no active issues", repo)
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Repository: %s\nOpen issues (%d):\n\n", repo, len(open))
	for _, is := range open {
		if is.Number == sticky.Number {
			continue
		}
		labels := strings.Join(is.LabelNames(), ",")
		assignees := ""
		if is.Assignee != nil {
			assignees = is.Assignee.Login
		}
		fmt.Fprintf(&b, "- #%d [%s] (assignee=%s, updated=%s) %s\n",
			is.Number, labels, assignees, is.UpdatedAt.Format("2006-01-02"), is.Title)
	}
	prompt, err := a.LLM.LoadPrompt("pm_summary", map[string]string{
		"REPO": repo, "DATE": time.Now().Format("2006-01-02"), "INPUT": b.String(),
	})
	if err != nil {
		return err
	}
	// Daily summary is template fill (read issue/label list, render markdown
	// status table). Haiku handles it fine; if quality dips, the only effect
	// is the sticky comment reads less crisp — no state change.
	_, env, err := a.LLM.Call(ctx, a.CallOptsHaiku(prompt))
	if err != nil {
		return err
	}
	body := fmt.Sprintf("%s\n\n_PM update %s by `%s`_\n\n%s",
		gitea.MakeMarker("pm-"+time.Now().Format("20060102T150405"), a.Self.Name),
		time.Now().Format("2006-01-02 15:04"),
		a.Self.Name,
		strings.TrimSpace(env.Result),
	)
	if _, err := a.Gitea.Comment(repo, sticky.Number, body); err != nil {
		return err
	}
	tlog.Infof(a.Name(), "summary posted to %s#%d", repo, sticky.Number)
	a.notify(ctx, "summary",
		fmt.Sprintf("项目 %s 周期总结", repo),
		fmt.Sprintf("**sticky**: %s\n\n%s",
			a.issueLink(repo, sticky.Number),
			strings.TrimSpace(env.Result)))
	return nil
}

// summaryDue returns true when *today's* scheduled summary slot has passed
// (now ≥ today@SummaryAt local) and we haven't yet posted one after that slot.
//
// Aligns with how a human teammate reports: a single fixed slot (e.g. 09:30)
// every working day. Multiple PM ticks per day all see the same slot and only
// the first one past it actually writes; subsequent ones see "已经写过今日报告"
// and skip.
//
// Detection is stateless: we identify our own summaries by the marker prefix
// "<!-- ai-pr-bot v1 sha=pm-<TS>" (TS=20060102T150405) embedded in each PM
// summary comment's body. No local state file is involved.
func (a *PMAgent) summaryDue(repo string, stickyNum int64) bool {
	hhmm, err := time.ParseInLocation("15:04", a.Cfg.PM.SummaryAt, time.Local)
	if err != nil {
		// validate() already checked; defensive fallback to "always due".
		return true
	}
	now := time.Now()
	slot := time.Date(now.Year(), now.Month(), now.Day(), hhmm.Hour(), hhmm.Minute(), 0, 0, time.Local)
	if now.Before(slot) {
		return false // today's slot hasn't arrived yet
	}
	cms, err := a.Gitea.ListComments(repo, stickyNum)
	if err != nil {
		tlog.Warnf(a.Name(), "summaryDue: list comments %s#%d: %v", repo, stickyNum, err)
		return true // err on the side of writing
	}
	for _, c := range cms {
		if !strings.Contains(c.Body, gitea.MarkerPrefix+" sha=pm-") {
			continue
		}
		idx := strings.Index(c.Body, "sha=pm-")
		if idx < 0 {
			continue
		}
		rest := c.Body[idx+len("sha=pm-"):]
		const layout = "20060102T150405"
		if len(rest) < len(layout) {
			continue
		}
		ts, err := time.ParseInLocation(layout, rest[:len(layout)], time.Local)
		if err != nil {
			continue
		}
		// If any prior PM summary was written at-or-after today's slot, today
		// is done.
		if !ts.Before(slot) {
			return false
		}
	}
	return true
}

func (a *PMAgent) findOrCreateSticky(repo string) (*gitea.Issue, error) {
	if is, err := a.Gitea.FindOpenIssueByTitle(repo, "[teagent] PM status"); err == nil && is != nil {
		return is, nil
	}
	labels, err := a.Gitea.EnsureLabels(repo)
	if err != nil {
		return nil, err
	}
	ids := []int64{}
	if id := labels["pm-status"]; id != 0 {
		ids = append(ids, id)
	}
	if id := labels["teagent-managed"]; id != 0 {
		ids = append(ids, id)
	}
	body := "This is the rolling PM status thread for `" + repo + "`. PM appends one summary comment per day (at the configured `pm.summary_at` slot); idle days with no open issues are skipped.\n"
	is, err := a.Gitea.CreateIssue(repo, gitea.CreateIssueReq{
		Title:  "[teagent] PM status",
		Body:   body,
		Labels: ids,
	})
	if err != nil {
		return nil, err
	}
	return is, nil
}

// ---------- inbox ----------

type inboxAction struct {
	Action            string `json:"action"` // route_existing | create_repo | ask_more_info
	TargetRepo        string `json:"target_repo"`
	NewRepo           struct {
		Name          string `json:"name"`
		Description   string `json:"description"`
		DefaultBranch string `json:"default_branch"`
		Gitignores    string `json:"gitignores"`
		License       string `json:"license"`
	} `json:"new_repo"`
	EpicTitle         string   `json:"epic_title"`
	EpicBody          string   `json:"epic_body"`
	UserReply         string   `json:"user_reply"`
	MoreInfoQuestions []string `json:"more_info_questions"`
	// Labels lets PM bypass the default `need-analysis` route (which sends
	// the epic to SA for splitting) when the request is something PM handles
	// directly — currently `kind/readme` for README copy edits.
	Labels []string `json:"labels"`
}

func (a *PMAgent) handleInbox(ctx context.Context) error {
	meta := a.Cfg.MetaRepo
	if _, err := a.Gitea.EnsureLabels(meta); err != nil {
		return err
	}
	a.ensureInboxLabels(meta)

	issues, err := a.Gitea.SearchIssuesByLabel(meta, nil, false)
	if err != nil {
		return err
	}
	for _, is := range issues {
		if is.PullRequest != nil {
			continue
		}
		// Skip teagent's own sticky issues and already-handled ones.
		// Title check is a belt-and-braces guard for stickies whose label may
		// have been lost or never attached due to label-catalog drift.
		if is.HasLabel("pm-status") || is.HasLabel("liveness-alert") ||
			is.HasLabel("inbox-handled") ||
			is.Title == "[teagent] PM status" || is.Title == "[teagent] liveness alert" {
			continue
		}
		// `inbox-needs-info` means we're waiting on the user. But if they add
		// `confirm` (one-click confirm path), let it through even if they
		// forgot to drop `inbox-needs-info`.
		if is.HasLabel("inbox-needs-info") && !is.HasLabel("confirm") {
			continue
		}
		if err := a.processInboxOne(ctx, is); err != nil {
			tlog.Warnf(a.Name(), "inbox#%d: %v", is.Number, err)
		}
	}
	return nil
}

func (a *PMAgent) ensureInboxLabels(repo string) {
	for _, l := range []gitea.CreateLabelReq{
		{Name: "inbox-new", Color: "#fbca04"},
		{Name: "inbox-handled", Color: "#0e8a16"},
		{Name: "inbox-needs-info", Color: "#d4c5f9"},
		{Name: "confirm", Color: "#b60205", Description: "User confirmation gate (PM 建仓 / SA 切分前)"},
	} {
		if _, ok, _ := a.Gitea.LabelIDByName(repo, l.Name); ok {
			continue
		}
		_, _ = a.Gitea.CreateLabel(repo, l)
	}
}

func (a *PMAgent) processInboxOne(ctx context.Context, is gitea.Issue) error {
	// User clarifications live in the comment thread (especially when they
	// reply after `inbox-needs-info`); the LLM must see them or it will keep
	// asking the same questions and ignore the user's answer.
	cs, _ := a.Gitea.ListComments(a.Cfg.MetaRepo, is.Number)
	userBodies := FilterUserCommentBodies(cs)
	var commentsBuf strings.Builder
	for _, c := range cs {
		body := strings.TrimSpace(c.Body)
		if body == "" {
			continue
		}
		// Skip teagent's own marker-tagged comments to keep the prompt focused on user input.
		if strings.HasPrefix(body, "<!-- teagent:") || strings.HasPrefix(body, gitea.MarkerPrefix) {
			continue
		}
		fmt.Fprintf(&commentsBuf, "--- @%s ---\n%s\n\n", c.User.Login, body)
	}
	// Web-UI attachments on the inbox issue become original requirement docs:
	// metadata always shown to the LLM; text-typed contents inlined; binaries
	// archived to docs/requirements/ at create_repo time.
	atts := a.fetchInboxAttachments(is.Number)
	attList, attInline := formatAttachmentsForPrompt(atts)

	// Content-hash gate. If a previous tick already ran the LLM on this exact
	// input (same title/body/user comments/attachment list) and recorded a
	// processed marker, skip — re-running would burn tokens for an identical
	// answer. The marker is invalidated automatically when any input changes
	// (e.g. user adds a clarifying comment).
	hashInputs := append([]string{is.Title, is.Body, attList}, userBodies...)
	contentSha := ContentHash(hashInputs...)
	if gitea.HasProcessedMarker(cs, "pm-inbox", contentSha, a.Self.Name) {
		return nil
	}

	prompt, err := a.LLM.LoadPrompt("pm_inbox", map[string]string{
		"REPO":               a.Cfg.MetaRepo,
		"ISSUE_NUM":          fmt.Sprint(is.Number),
		"TITLE":              is.Title,
		"BODY":               is.Body,
		"COMMENTS":           strings.TrimSpace(commentsBuf.String()),
		"KNOWN_REPOS":        strings.Join(a.ActiveRepos(), ","),
		"ATTACHMENTS_LIST":   attList,
		"ATTACHMENTS_INLINE": attInline,
	})
	if err != nil {
		return err
	}
	var act inboxAction
	if _, err := a.LLM.CallJSON(ctx, a.CallOpts(prompt), &act); err != nil {
		return err
	}
	var actErr error
	switch act.Action {
	case "ask_more_info":
		actErr = a.inboxAskMore(is, act)
	case "route_existing":
		actErr = a.inboxRoute(is, act)
	case "create_repo":
		actErr = a.inboxCreateRepo(ctx, is, act, atts)
	default:
		actErr = fmt.Errorf("unknown inbox action %q", act.Action)
	}
	if actErr == nil {
		// Record processed marker so the next tick skips re-running the LLM on
		// the same input. We only land here on a successful action — failures
		// stay un-marked and will retry next tick.
		_, _ = a.Gitea.Comment(a.Cfg.MetaRepo, is.Number,
			gitea.MakeProcessedMarker("pm-inbox", contentSha, a.Self.Name))
	}
	return actErr
}

func (a *PMAgent) inboxAskMore(is gitea.Issue, act inboxAction) error {
	body := gitea.MakeMarker(fmt.Sprintf("inbox-ask-%d", is.Number), a.Self.Name) + "\n\n"
	body += strings.TrimSpace(act.UserReply) + "\n\n"
	if len(act.MoreInfoQuestions) > 0 {
		body += "请补充以下信息后再 `unlabel inbox-needs-info` 让我重试：\n"
		for _, q := range act.MoreInfoQuestions {
			body += "- " + q + "\n"
		}
	}
	if _, err := a.Gitea.Comment(a.Cfg.MetaRepo, is.Number, body); err != nil {
		return err
	}
	if err := a.setSingleLabel(a.Cfg.MetaRepo, is.Number, "inbox-needs-info"); err != nil {
		return err
	}
	a.notify(context.Background(), "inbox_needs_user",
		"PM 需要你补充信息",
		fmt.Sprintf("**inbox issue**: %s\n**title**: %s\n\n%s",
			a.issueLink(a.Cfg.MetaRepo, is.Number), is.Title,
			strings.TrimSpace(act.UserReply)))
	return nil
}

func (a *PMAgent) inboxRoute(is gitea.Issue, act inboxAction) error {
	if act.TargetRepo == "" {
		return fmt.Errorf("route_existing without target_repo")
	}
	if !contains(a.ActiveRepos(), act.TargetRepo) {
		// Unknown repo — fall back to ask_more_info to avoid wild routing.
		act.UserReply = fmt.Sprintf("我不确定 `%s` 是否归 teagent 管理；请在 issue 里指定一个已知仓：%s",
			act.TargetRepo, strings.Join(a.ActiveRepos(), ", "))
		return a.inboxAskMore(is, act)
	}
	return a.createEpicAndRouteInbox(is, act, act.TargetRepo, nil)
}

func (a *PMAgent) inboxCreateRepo(ctx context.Context, is gitea.Issue, act inboxAction, atts []*inboxAttachment) error {
	if act.NewRepo.Name == "" {
		return fmt.Errorf("create_repo without new_repo.name")
	}
	owner := strings.SplitN(a.Cfg.MetaRepo, "/", 2)[0]
	target := owner + "/" + act.NewRepo.Name

	// Confirm gate: unless auto_create_repo or label `confirm` is set, just propose.
	if !a.Cfg.PM.AutoCreateRepo && !is.HasLabel("confirm") {
		body := gitea.MakeMarker(fmt.Sprintf("inbox-propose-%d", is.Number), a.Self.Name) + "\n\n"
		body += fmt.Sprintf("我打算建仓 `%s`：\n\n- description: %s\n- default branch: %s\n- gitignores: %s\n- license: %s\n\n",
			target, act.NewRepo.Description, defStr(act.NewRepo.DefaultBranch, "main"), act.NewRepo.Gitignores, act.NewRepo.License)
		body += "并在该仓建 epic：**" + act.EpicTitle + "**\n\n"
		body += "如确认请加 label `confirm`，下一轮 PM tick 会真正执行。（不需要手动 unlabel `inbox-needs-info`，`confirm` 会盖过它。）"
		if _, err := a.Gitea.Comment(a.Cfg.MetaRepo, is.Number, body); err != nil {
			return err
		}
		if err := a.setSingleLabel(a.Cfg.MetaRepo, is.Number, "inbox-needs-info"); err != nil {
			return err
		}
		a.notify(context.Background(), "inbox_needs_user",
			"PM 等待你确认建仓",
			fmt.Sprintf("**inbox**: %s\n**待建仓**: `%s`\n**epic**: %s\n\n如同意请加 label `pm-confirm`，PM 下个 tick 会真正建仓。",
				a.issueLink(a.Cfg.MetaRepo, is.Number), target, act.EpicTitle))
		return nil
	}

	// Real action. Engineering repos use a dev/main split: auto-init creates
	// `main`, then we fork `dev` and switch the default branch to `dev`.
	// Day-to-day Dev work lives on `dev`; PM merges to `main` only on release.
	repo, err := a.Gitea.CreateOrgRepo(owner, gitea.CreateRepoReq{
		Name:          act.NewRepo.Name,
		Description:   act.NewRepo.Description,
		Private:       false,
		AutoInit:      true,
		DefaultBranch: "main",
		Gitignores:    act.NewRepo.Gitignores,
		License:       act.NewRepo.License,
	})
	if err != nil {
		return err
	}
	tlog.Infof(a.Name(), "created repo %s", repo.FullName)

	// Fork `dev` from `main` and make it default.
	if err := a.Gitea.CreateBranch(target, "dev", "main"); err != nil {
		tlog.Warnf(a.Name(), "create dev branch on %s: %v", target, err)
	}
	devBranch := "dev"
	if err := a.Gitea.EditRepo(target, gitea.EditRepoReq{DefaultBranch: &devBranch}); err != nil {
		tlog.Warnf(a.Name(), "set default branch dev on %s: %v", target, err)
	}

	// Workflow labels in the new repo.
	_, _ = a.Gitea.EnsureLabels(target)

	// Grant write access to every non-PM agent. Org membership alone doesn't
	// give Members push/issue-write on freshly created repos, which leaves SA
	// hitting 403 on label edits and Dev unable to push branches.
	for _, ag := range a.Cfg.Agents {
		if ag.Role == "pm" || ag.GiteaUser == "" || ag.GiteaUser == a.Self.GiteaUser {
			continue
		}
		if err := a.Gitea.AddCollaborator(target, ag.GiteaUser, "write"); err != nil {
			tlog.Warnf(a.Name(), "grant %s write on %s: %v", ag.GiteaUser, target, err)
		}
	}

	// Bootstrap the new repo in ONE commit: README skeleton + placeholder CI
	// workflow + every attachment archived under docs/requirements/. Was N
	// separate PutFile calls (= N commits) before — confusing for users
	// browsing a "freshly initialized" repo's history.
	readmeBody := []byte(fmt.Sprintf(readmeSkeleton, act.NewRepo.Name, act.NewRepo.Description))
	ops := []gitea.FileOp{
		gitea.NewFileOp("README.md", readmeBody),
		gitea.NewFileOp("DESIGN.md", []byte(designSkeleton)),
		gitea.NewFileOp(".gitea/workflows/ci.yml", []byte(CISkeleton)),
	}
	attOps, archivedAttachments := a.attachmentOps(atts)
	ops = append(ops, attOps...)

	bootstrapMsg := "chore: bootstrap teagent repo"
	if len(archivedAttachments) > 0 {
		bootstrapMsg = fmt.Sprintf("chore: bootstrap teagent repo + import inbox#%d (%d attachment(s))",
			is.Number, len(archivedAttachments))
	}
	if err := a.Gitea.PutFiles(target, "dev", bootstrapMsg, ops); err != nil {
		tlog.Warnf(a.Name(), "bootstrap %s: %v", target, err)
	}
	if len(archivedAttachments) > 0 {
		tlog.Infof(a.Name(), "imported %d attachment(s) from inbox#%d into %s/docs/requirements/",
			len(archivedAttachments), is.Number, target)
	}

	// Add to managed-repos.yaml in meta repo.
	if err := a.appendManagedRepos(target); err != nil {
		tlog.Warnf(a.Name(), "append managed-repos.yaml: %v", err)
	}
	if err := a.Mgr.RefreshActiveRepos(ctx); err != nil {
		tlog.Warnf(a.Name(), "refresh active repos: %v", err)
	}
	// Install the webhook on the brand-new repo so SA/Dev/QA events start
	// flowing immediately. Without this PM creates a repo, work moves
	// through it for hours, but every cross-role transition has to wait
	// for periodic ticks (observed in production: SA approve on
	// test/sentinel-pulse#11 left PM idle until its 30m timer because
	// no webhook was installed on the freshly-created repo).
	a.installRepoWebhook(target)

	return a.createEpicAndRouteInbox(is, act, target, archivedAttachments)
}

// installRepoWebhook is best-effort. Skips silently when webhook isn't
// configured (cfg.Webhook.PublicURL empty) — the user can still run
// `teagent webhook-install` manually. The events list mirrors the CLI
// subcommand so behavior stays in sync.
func (a *PMAgent) installRepoWebhook(repo string) {
	if a.Cfg.Webhook.PublicURL == "" || a.Cfg.Webhook.SecretEnv == "" {
		return
	}
	secret := os.Getenv(a.Cfg.Webhook.SecretEnv)
	if secret == "" {
		tlog.Warnf(a.Name(), "webhook auto-install %s: env %s empty, skip", repo, a.Cfg.Webhook.SecretEnv)
		return
	}
	if err := a.Gitea.EnsureRepoWebhook(repo, a.Cfg.Webhook.PublicURL, secret, gitea.DefaultWebhookEvents); err != nil {
		tlog.Warnf(a.Name(), "webhook auto-install %s: %v", repo, err)
		return
	}
	tlog.Infof(a.Name(), "webhook installed on %s -> %s", repo, a.Cfg.Webhook.PublicURL)
}

func (a *PMAgent) createEpicAndRouteInbox(is gitea.Issue, act inboxAction, targetRepo string, archivedAttachments []string) error {
	labels, _ := a.Gitea.EnsureLabels(targetRepo)
	ids := []int64{}
	// Override labels (e.g. kind/readme) skip the default need-analysis →
	// SA-split path; the named owner role (PM for kind/readme) handles the
	// epic directly.
	if len(act.Labels) > 0 {
		for _, name := range act.Labels {
			if id := labels[name]; id != 0 {
				ids = append(ids, id)
			}
		}
	} else if id := labels["need-analysis"]; id != 0 {
		ids = append(ids, id)
	}
	if id := labels["teagent-managed"]; id != 0 {
		ids = append(ids, id)
	}
	epicBody := strings.TrimSpace(act.EpicBody)
	if epicBody == "" {
		epicBody = is.Body
	}
	// Force engineering-repo epics to target the `dev` branch — that's where
	// Dev work lives now; `main` is reserved for PM-driven releases. The
	// meta repo keeps `main` since it has no dev branch.
	if targetRepo != a.Cfg.MetaRepo {
		epicBody = forceBranchField(epicBody, "dev")
	}
	if len(archivedAttachments) > 0 {
		epicBody += "\n\n---\n**原始需求文档**（已归档到 `docs/requirements/`）：\n"
		for _, n := range archivedAttachments {
			epicBody += "- " + n + "\n"
		}
	}
	epicBody += fmt.Sprintf("\n\n_来自 inbox %s#%d_\n", a.Cfg.MetaRepo, is.Number)
	epic, err := a.Gitea.CreateIssue(targetRepo, gitea.CreateIssueReq{
		Title:  defStr(act.EpicTitle, is.Title),
		Body:   epicBody,
		Labels: ids,
	})
	if err != nil {
		return err
	}
	// Reply on the inbox issue. Embed a structured marker so PM's later
	// "delivery" pass can find the epic to track. The inbox issue is left
	// **open** with `inbox-handled` — it's only closed when every derived
	// sub-task lands at `done` / closed and a release-qa cycle passes
	// (see checkDeliveredInbox).
	body := gitea.MakeMarker(fmt.Sprintf("inbox-routed-%d", is.Number), a.Self.Name) + "\n\n"
	body += fmt.Sprintf("<!-- teagent-routed target=%s epic=%d -->\n\n", targetRepo, epic.Number)
	if act.UserReply != "" {
		body += strings.TrimSpace(act.UserReply) + "\n\n"
	}
	body += fmt.Sprintf("已转交至 %s#%d。所有相关子任务通过 QA 测试后我会回到这里告诉你结果，然后关闭本 issue。", targetRepo, epic.Number)
	if _, err := a.Gitea.Comment(a.Cfg.MetaRepo, is.Number, body); err != nil {
		return err
	}
	if err := a.setSingleLabel(a.Cfg.MetaRepo, is.Number, "inbox-handled"); err != nil {
		return err
	}
	return nil
}

// routedRe matches the structured marker we write on inbox issues at routing
// time: <!-- teagent-routed target=owner/repo epic=42 -->
var routedRe = regexp.MustCompile(`<!--\s*teagent-routed\s+target=([\w./-]+)\s+epic=(\d+)\s*-->`)

// splitFromRe matches "_Split from #N" in a sub-issue body (SA splits add it).
var splitFromRe = regexp.MustCompile(`(?i)Split from #(\d+)`)

// isDoneLike returns true when an issue is closed or carries the terminal
// `done` label.
func isDoneLike(is *gitea.Issue) bool {
	if is == nil {
		return false
	}
	if is.State == "closed" {
		return true
	}
	return is.HasLabel("done")
}

// checkDeliveredInbox walks every open `inbox-handled` issue in the meta repo,
// finds the routed epic via the structured marker, and gates release on the
// release-qa cycle: when all sub-issues are done, file (or look up) a
// release-qa issue in the target repo; only when QA marks it
// release-qa-passed do we cut the release and close the inbox.
func (a *PMAgent) checkDeliveredInbox(ctx context.Context) error {
	meta := a.Cfg.MetaRepo
	issues, err := a.Gitea.SearchIssuesByLabel(meta, []string{"inbox-handled"}, false)
	if err != nil {
		return err
	}
	for _, is := range issues {
		if is.PullRequest != nil {
			continue
		}
		cms, err := a.Gitea.ListComments(meta, is.Number)
		if err != nil {
			continue
		}
		var target string
		var epicNum int64
		for _, c := range cms {
			if m := routedRe.FindStringSubmatch(c.Body); len(m) == 3 {
				target = m[1]
				if n, err := strconvAtoi(m[2]); err == nil {
					epicNum = int64(n)
				}
				break
			}
		}
		if target == "" || epicNum == 0 {
			continue
		}
		epic, err := a.Gitea.GetIssue(target, epicNum)
		if err != nil {
			continue
		}
		if !isDoneLike(epic) {
			continue
		}
		// Walk *open* sub-issues in target repo. Closed children (incl. BUG
		// issues filed by QA) don't appear here; we only block on open ones.
		open, err := a.Gitea.SearchIssuesByLabel(target, nil, false)
		if err != nil {
			continue
		}
		allDone := true
		for _, sub := range open {
			if sub.PullRequest != nil || sub.Number == epicNum {
				continue
			}
			m := splitFromRe.FindStringSubmatch(sub.Body)
			if len(m) < 2 {
				continue
			}
			n, _ := strconvAtoi(m[1])
			if int64(n) != epicNum {
				continue
			}
			s := sub
			if !isDoneLike(&s) {
				allDone = false
				break
			}
		}
		if !allDone {
			continue
		}
		if hasReleasedMarker(cms, target) {
			continue
		}
		// Same-repo serialization: don't kick off a release-qa cycle here
		// while another epic in this repo still has open sub-issues.
		// Otherwise dev contains both epics and batch QA against the
		// other's not-yet-merged sections will false-fail.
		if a.otherEpicActiveInRepo(target, epicNum) {
			continue
		}
		// release-qa lifecycle.
		rq, rqStatus, cycle := a.findReleaseQA(target, epicNum)
		// Read epic comments once for both reset detection and cap-hit
		// idempotency checks below.
		epicCms, _ := a.Gitea.ListComments(target, epicNum)
		// Cycle-reset detection: if a previous tick escalated cap-hit and a
		// human has since cleared `need-human` from the epic (their way of
		// saying "let's try again"), post a reset marker so subsequent cap
		// checks count cycles starting from this point — otherwise the next
		// failed cycle would immediately re-escalate at the same cap, leaving
		// the epic permanently stuck. test/sentinel-pulse#1 is the canonical
		// case: cap=5 hit, human dropped need-human + closed with `done`,
		// PM stayed pinned to "failed at cap" forever.
		if hasCapHit(epicCms) && epic != nil && !epic.HasLabel("need-human") {
			if _, alreadyReset := cycleResetBaseline(epicCms); !alreadyReset {
				marker := fmt.Sprintf("<!-- teagent-release-qa-cycle-reset target=%s epic=%d baseline=%d -->", target, epicNum, cycle)
				body := fmt.Sprintf("%s\n\n♻️ 检测到 `need-human` 已摘除——按用户判断重置 release-qa cap 计数。\n\n- 重置前最新 cycle: %d\n- baseline: %d（之后 cap 检查使用 `cycle - baseline`）\n- 下一轮 PM tick 会开 cycle %d，cap 重新从 0 计起。",
					marker, cycle, cycle, cycle+1)
				if _, err := a.Gitea.Comment(target, epicNum, body); err != nil {
					tlog.Warnf(a.Name(), "release-qa cycle-reset comment %s#%d: %v", target, epicNum, err)
				} else {
					tlog.Infof(a.Name(), "release-qa cycle-reset %s epic=%d baseline=%d", target, epicNum, cycle)
					// Refetch comments so cycleResetBaseline below sees the new marker.
					epicCms, _ = a.Gitea.ListComments(target, epicNum)
				}
			}
		}
		baseline, _ := cycleResetBaseline(epicCms)
		effectiveCycle := cycle - baseline
		switch rqStatus {
		case "open":
			// QA still working; nothing to do.
			continue
		case "failed":
			// QA filed BUG sub-issues last cycle; allDone is true now, so
			// kick off the next cycle — unless we've hit the per-epic
			// cycle cap. release-qa is token-expensive (one full QA LLM
			// round per cycle); without a cap a stuck epic will burn
			// indefinitely.
			cap := a.Cfg.PM.MaxReleaseQACycles
			if cap > 0 && effectiveCycle >= cap {
				if err := a.escalateReleaseQACap(ctx, target, epic, epicNum, rq, effectiveCycle, cap, ""); err != nil {
					tlog.Warnf(a.Name(), "release-qa cap escalate %s epic=%d: %v", target, epicNum, err)
				}
				continue
			}
			// Convergence guard: if the last 2 failed cycles produced
			// identical fingerprints, the auto-loop is not progressing
			// (Dev's fix didn't change the failure signature) — escalate
			// now instead of burning another full QA round on the same
			// failure mode. CLAUDE.md §2.3 already documents this rule;
			// here we encode it.
			fps := a.recentFailedFingerprints(target, epicNum, baseline)
			if len(fps) >= 2 && fps[0] != "" && fps[0] == fps[1] {
				reason := fmt.Sprintf("连续 2 轮 release-qa 以相同 fingerprint (`%s`) 失败 — Dev 修了 BUG 但失败签名没变化，说明根因没找对（spec / qa-plan / 实现路径之一不对）。继续自动 cycle 只会复制同样的 LLM 调用，因此提前 escalate。", fps[0])
				if err := a.escalateReleaseQACap(ctx, target, epic, epicNum, rq, cycle, cap, reason); err != nil {
					tlog.Warnf(a.Name(), "release-qa convergence escalate %s epic=%d: %v", target, epicNum, err)
				}
				continue
			}
			if err := a.ensureReleaseQA(ctx, target, epic, epicNum, cycle+1); err != nil {
				tlog.Warnf(a.Name(), "release-qa next cycle %s epic=%d: %v", target, epicNum, err)
			}
			continue
		case "none":
			if err := a.ensureReleaseQA(ctx, target, epic, epicNum, 1); err != nil {
				tlog.Warnf(a.Name(), "release-qa init %s epic=%d: %v", target, epicNum, err)
			}
			continue
		case "passed":
			// Fall through to cutRelease below.
		}
		_ = rq // placeholder; passed status uses cutRelease path below.

		releaseURL, tag, err := a.cutRelease(target, epic, open, epicNum)
		if err != nil {
			tlog.Warnf(a.Name(), "release %s (epic #%d): %v", target, epicNum, err)
			continue
		}
		marker := fmt.Sprintf("<!-- teagent-released target=%s tag=%s -->", target, tag)
		msg := fmt.Sprintf("%s\n\n✅ 已交付并发布：%s#%d 及其全部子任务通过 release-qa。\n\n**Release**: [%s](%s)\n\n本 issue 自动关闭。",
			marker, target, epicNum, tag, releaseURL)
		_, _ = a.Gitea.Comment(meta, is.Number, msg)
		closed := "closed"
		_ = a.Gitea.EditIssue(meta, is.Number, gitea.EditIssueReq{State: &closed})
		a.notify(ctx, "delivered",
			fmt.Sprintf("%s 已交付 %s", target, tag),
			fmt.Sprintf("**inbox**: %s\n**epic**: %s\n**release**: %s",
				a.issueLink(meta, is.Number), a.issueLink(target, epicNum), releaseURL))
		tlog.Infof(a.Name(), "delivered inbox %s#%d (epic %s#%d, release %s)", meta, is.Number, target, epicNum, tag)
	}
	return nil
}

// releaseQAMarkerRe matches: <!-- teagent-release-qa epic=N cycle=K -->
var releaseQAMarkerRe = regexp.MustCompile(`<!--\s*teagent-release-qa\s+epic=(\d+)\s+cycle=(\d+)\s*-->`)

// rqaCapHitRe matches escalateReleaseQACap's per-epic marker, e.g.
// <!-- teagent-release-qa-cap-hit target=foo/bar epic=1 -->
var rqaCapHitRe = regexp.MustCompile(`<!--\s*teagent-release-qa-cap-hit\s+target=\S+\s+epic=(\d+)\s*-->`)

// rqaCycleResetRe matches the reset marker posted by maybePostCycleReset
// after a human clears need-human following a cap-hit:
// <!-- teagent-release-qa-cycle-reset target=foo/bar epic=1 baseline=K -->
var rqaCycleResetRe = regexp.MustCompile(`<!--\s*teagent-release-qa-cycle-reset\s+target=\S+\s+epic=(\d+)\s+baseline=(\d+)\s*-->`)

// cycleResetBaseline scans an epic's comments and returns the highest reset
// baseline that comes AFTER the latest cap-hit marker. baseline is the cycle
// number captured at reset time; cap checks use `cycle - baseline` so the
// counter restarts at zero each time a human un-escalates the epic.
//
// Returns (baseline, true) if a valid reset state is in effect; (0, false)
// otherwise (no cap-hit yet, or cap-hit not yet reset).
func cycleResetBaseline(cms []gitea.Comment) (int, bool) {
	var capHitID, resetID int64
	var baseline int
	for _, c := range cms {
		if rqaCapHitRe.MatchString(c.Body) && c.ID > capHitID {
			capHitID = c.ID
		}
		if m := rqaCycleResetRe.FindStringSubmatch(c.Body); len(m) >= 3 && c.ID > resetID {
			resetID = c.ID
			if n, err := strconvAtoi(m[2]); err == nil {
				baseline = n
			}
		}
	}
	if capHitID == 0 || resetID <= capHitID {
		return 0, false
	}
	return baseline, true
}

// hasCapHit returns true if an epic's comments contain at least one cap-hit
// escalation marker.
func hasCapHit(cms []gitea.Comment) bool {
	for _, c := range cms {
		if rqaCapHitRe.MatchString(c.Body) {
			return true
		}
	}
	return false
}

// rqaFingerprintRe matches the failure fingerprint marker that QA writes on
// markReleaseQAFailed:  <!-- teagent-rqa-fp fp=<hex> -->
var rqaFingerprintRe = regexp.MustCompile(`<!--\s*teagent-rqa-fp\s+fp=([0-9a-f]+)\s*-->`)

// recentFailedFingerprints walks the failed release-qa cycles for an epic and
// returns their fingerprints, latest-cycle-first. Empty entries mean the
// cycle's failure comment lacked a fingerprint marker (older cycles before
// the marker was introduced) — the caller treats those as non-matching.
//
// Used to detect convergence failures: when two consecutive cycles fail with
// identical fingerprints, PM escalates instead of starting another QA round.
//
// `minCycle` filters out cycles strictly less than the bound (e.g., pre-reset
// cycles after a cycle-reset baseline takes effect). Pass 0 to include all.
// Without this filter, a fresh post-reset cycle would be compared against
// pre-reset cycles and trip convergence on the first failure, immediately
// re-escalating the epic the user just un-escalated.
func (a *PMAgent) recentFailedFingerprints(target string, epicNum int64, minCycle int) []string {
	all, err := a.Gitea.SearchIssuesAllStates(target, nil, false)
	if err != nil {
		return nil
	}
	type entry struct {
		cycle int
		fp    string
	}
	var entries []entry
	for i := range all {
		is := all[i]
		if is.PullRequest != nil {
			continue
		}
		m := releaseQAMarkerRe.FindStringSubmatch(is.Body)
		if len(m) != 3 {
			continue
		}
		en, _ := strconvAtoi(m[1])
		if int64(en) != epicNum {
			continue
		}
		failed := is.HasLabel("release-qa-failed") ||
			(is.State == "closed" && !is.HasLabel("release-qa-passed") && !is.HasLabel("need-human"))
		if !failed {
			continue
		}
		cy, _ := strconvAtoi(m[2])
		if cy <= minCycle {
			continue
		}
		fp := ""
		// Search the issue's comments for the fingerprint marker. (We don't
		// embed it in the body because QA writes it as a comment alongside
		// the failure summary.)
		if cms, err := a.Gitea.ListComments(target, is.Number); err == nil {
			for _, c := range cms {
				if mm := rqaFingerprintRe.FindStringSubmatch(c.Body); len(mm) == 2 {
					fp = mm[1] // last marker wins (covers re-failure on the same issue)
				}
			}
		}
		entries = append(entries, entry{cycle: cy, fp: fp})
	}
	// Sort latest cycle first.
	for i := 0; i < len(entries); i++ {
		for j := i + 1; j < len(entries); j++ {
			if entries[j].cycle > entries[i].cycle {
				entries[i], entries[j] = entries[j], entries[i]
			}
		}
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.fp)
	}
	return out
}

// findReleaseQA scans the target repo for the most recent release-qa issue
// belonging to the given epic. Returns (issue, status, cycle) where status is
// "open" | "passed" | "failed" | "none".
func (a *PMAgent) findReleaseQA(target string, epicNum int64) (*gitea.Issue, string, int) {
	// Search by marker, not just label — humans intervening manually have
	// been observed to drop the `release-qa` label by mistake (using `tea i
	// edit --label ...` overwrites the whole label set). The marker on the
	// body is more reliable than the label.
	all, err := a.Gitea.SearchIssuesAllStates(target, nil, false)
	if err != nil {
		return nil, "none", 0
	}
	var best *gitea.Issue
	var bestCycle int
	var bestStatus string
	for i := range all {
		is := all[i]
		if is.PullRequest != nil {
			continue
		}
		m := releaseQAMarkerRe.FindStringSubmatch(is.Body)
		if len(m) != 3 {
			continue
		}
		en, _ := strconvAtoi(m[1])
		if int64(en) != epicNum {
			continue
		}
		cy, _ := strconvAtoi(m[2])
		// Verdict label takes precedence over state — a human marking the
		// issue passed/failed manually shouldn't be ignored just because
		// they forgot to close it. Only fall back to "open" when there is
		// truly no verdict yet.
		var st string
		switch {
		case is.HasLabel("release-qa-passed"):
			st = "passed"
		case is.HasLabel("release-qa-failed"):
			st = "failed"
		case is.State != "closed":
			st = "open"
		default:
			st = "failed" // closed without verdict — treat conservatively as failed
		}
		if best == nil || cy > bestCycle || (cy == bestCycle && is.Number > best.Number) {
			b := is
			best = &b
			bestCycle = cy
			bestStatus = st
		}
	}
	if best == nil {
		return nil, "none", 0
	}
	return best, bestStatus, bestCycle
}

// otherEpicActiveInRepo returns true if a different epic in target repo still
// has at least one open Split-from sub-issue. Used to serialize release-qa
// cycles per repo so dev branch QA isn't polluted by another in-flight epic.
func (a *PMAgent) otherEpicActiveInRepo(target string, currentEpic int64) bool {
	open, err := a.Gitea.SearchIssuesByLabel(target, nil, false)
	if err != nil {
		return false
	}
	for _, sub := range open {
		if sub.PullRequest != nil {
			continue
		}
		m := splitFromRe.FindStringSubmatch(sub.Body)
		if len(m) < 2 {
			continue
		}
		n, _ := strconvAtoi(m[1])
		if int64(n) == currentEpic || n == 0 {
			continue
		}
		// A sub-issue split from a different epic is still open.
		return true
	}
	return false
}

// ensureReleaseQA creates a release-qa issue in target repo for the given
// epic+cycle if one isn't already open. Body is templated (no LLM): lists
// scope sub-issues, dev branch HEAD, Test/Devices/EnvSpec hints. QA picks it
// up via webhook (label release-qa).
func (a *PMAgent) ensureReleaseQA(ctx context.Context, target string, epic *gitea.Issue, epicNum int64, cycle int) error {
	// Idempotency: if already open for this cycle, skip.
	if existing, st, cy := a.findReleaseQA(target, epicNum); existing != nil && st == "open" && cy == cycle {
		return nil
	}
	// Collect scope: all sub-issues with Split from #<epic>, regardless of state.
	subs, err := a.Gitea.SearchIssuesAllStates(target, nil, false)
	if err != nil {
		return err
	}
	var scope []gitea.Issue
	for _, sub := range subs {
		if sub.PullRequest != nil || sub.Number == epicNum {
			continue
		}
		m := splitFromRe.FindStringSubmatch(sub.Body)
		if len(m) < 2 {
			continue
		}
		n, _ := strconvAtoi(m[1])
		if int64(n) != epicNum {
			continue
		}
		scope = append(scope, sub)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<!-- teagent-release-qa epic=%d cycle=%d -->\n\n", epicNum, cycle)
	fmt.Fprintf(&b, "Release-QA for epic #%d (cycle %d). QA must run the aggregate qa-plan.md against `dev` HEAD and either pass (label `release-qa-passed`, close) or file BUG sub-issues + label `release-qa-failed`.\n\n", epicNum, cycle)
	fmt.Fprintf(&b, "## Branch\n- target: `%s`\n- branch: `dev` (use `git fetch && git checkout dev && git rev-parse HEAD` to record the SHA in the run log)\n\n", target)
	b.WriteString("## Scope\n")
	if len(scope) == 0 {
		b.WriteString("(no Split-from sub-issues found — likely indicates an upstream bug)\n")
	}
	for _, s := range scope {
		state := s.State
		if state == "" {
			state = "open"
		}
		fmt.Fprintf(&b, "- #%d %s _(%s)_\n", s.Number, s.Title, state)
	}
	b.WriteString("\n## Test\n- kind: see DESIGN.md / per-repo conventions; default `unit`.\n- env: see `.teagent/release-qa.yaml` if present, else infer.\n- devices: same fallback.\n\n")
	b.WriteString("## How to run\n- `git fetch && git checkout dev`\n- generate aggregate test from `qa-plan.md` (run **all** cases, no per-issue Covers filter)\n- on failure, file one BUG issue per failing case via `qa_bug_filer` (label `kind/bug` + `need-analysis` + `Split from #" + fmt.Sprintf("%d", epicNum) + "`)\n")
	labels, _ := a.Gitea.EnsureLabels(target)
	ids := []int64{}
	if id := labels["release-qa"]; id != 0 {
		ids = append(ids, id)
	}
	if id := labels["teagent-managed"]; id != 0 {
		ids = append(ids, id)
	}
	title := fmt.Sprintf("[release-qa] epic #%d cycle %d", epicNum, cycle)
	ni, err := a.Gitea.CreateIssue(target, gitea.CreateIssueReq{
		Title:  title,
		Body:   b.String(),
		Labels: ids,
	})
	if err != nil {
		return err
	}
	tlog.Infof(a.Name(), "filed release-qa %s#%d (epic #%d cycle %d, %d sub-issues in scope)", target, ni.Number, epicNum, cycle, len(scope))
	a.notify(ctx, "release_qa_filed",
		fmt.Sprintf("%s release-qa cycle %d", target, cycle),
		fmt.Sprintf("**release-qa**: %s\n**epic**: %s\n**scope**: %d sub-issues",
			a.issueLink(target, ni.Number), a.issueLink(target, epicNum), len(scope)))
	return nil
}


// escalateReleaseQACap is the terminal action when an epic has burned through
// pm.max_release_qa_cycles without a release-qa-passed verdict. We:
//   - label the epic itself `need-human` (PM escalation channel) and post a
//     summary of how many cycles failed and the open BUG/sub-issue trail;
//   - post a comment on the latest closed release-qa explaining no further
//     cycles will be auto-filed;
// Idempotent: marker comment on epic prevents re-escalation across PM ticks.
// escalateReleaseQACap escalates an epic to need-human when the auto release-qa
// loop should stop. Two trigger paths:
//  1. cap == cycles count: pm.max_release_qa_cycles reached (reason left empty).
//  2. convergence guard: caller passes a non-empty `reason` describing why we
//     bailed before the cap (e.g. two cycles with identical fingerprint).
//
// Marker on the epic stays the same in either case so re-escalation across
// PM ticks is idempotent.
func (a *PMAgent) escalateReleaseQACap(ctx context.Context, target string, epic *gitea.Issue, epicNum int64, latestRQ *gitea.Issue, cycles, cap int, reason string) error {
	marker := fmt.Sprintf("<!-- teagent-release-qa-cap-hit target=%s epic=%d -->", target, epicNum)
	cms, _ := a.Gitea.ListComments(target, epicNum)
	// Idempotency: if the latest cap-hit has NOT been reset by a subsequent
	// cycle-reset marker, skip — escalation already in effect. If a reset
	// happened after the prior cap-hit, allow a new escalation (the user
	// un-escalated; we've now accumulated enough new failures to re-trip cap).
	var latestCapHitID, latestResetID int64
	for _, c := range cms {
		if strings.Contains(c.Body, marker) && c.ID > latestCapHitID {
			latestCapHitID = c.ID
		}
		if rqaCycleResetRe.MatchString(c.Body) && c.ID > latestResetID {
			latestResetID = c.ID
		}
	}
	if latestCapHitID > 0 && latestCapHitID > latestResetID {
		return nil // already escalated since the last reset; idempotent
	}
	labels, _ := a.Gitea.EnsureLabels(target)
	humanID := labels["need-human"]
	mgID := labels["teagent-managed"]
	ids := []int64{}
	if epic != nil {
		for _, l := range epic.Labels {
			// Drop need-human (re-add fresh) and `done` — `done` + closed
			// state would hide the issue from human attention; the whole
			// point of need-human is "look at this".
			if l.Name == "need-human" || l.Name == "teagent-managed" || l.Name == "done" {
				continue
			}
			ids = append(ids, l.ID)
		}
	}
	if humanID != 0 {
		ids = append(ids, humanID)
	}
	if mgID != 0 {
		ids = append(ids, mgID)
	}
	if err := a.Gitea.ReplaceLabels(target, epicNum, ids); err != nil {
		tlog.Warnf(a.Name(), "release-qa cap relabel %s#%d: %v", target, epicNum, err)
	}
	// Reopen the epic if it was closed (split flow closes epics on done) —
	// closed + need-human is invisible to humans browsing open issues.
	if epic != nil && epic.State == "closed" {
		open := "open"
		if err := a.Gitea.EditIssue(target, epicNum, gitea.EditIssueReq{State: &open}); err != nil {
			tlog.Warnf(a.Name(), "release-qa cap reopen epic %s#%d: %v", target, epicNum, err)
		}
	}

	rqLink := ""
	if latestRQ != nil {
		rqLink = fmt.Sprintf("最新 release-qa：%s\n", a.issueLink(target, latestRQ.Number))
	}
	headline := fmt.Sprintf("🛑 **release-qa cycle 上限 hit (cycles=%d, cap=%d)**\n\n本 epic 已经连续 %d 轮 release-qa 失败，按 `pm.max_release_qa_cycles=%d` 上限不再自动开新一轮——QA 一轮一轮跑会快速烧 token，需要人工介入诊断。",
		cycles, cap, cycles, cap)
	if strings.TrimSpace(reason) != "" {
		headline = fmt.Sprintf("🛑 **release-qa 失败收敛警报 (cycle=%d, cap=%d)**\n\n%s",
			cycles, cap, strings.TrimSpace(reason))
	}
	body := fmt.Sprintf("%s\n\n%s\n\n%s\n请人工：\n1. 看最新 release-qa 失败日志 + 已开的 BUG sub-issues，判断是 spec 问题、Dev 实现卡住、还是 qa-plan/脚本 bug。\n2. 想清楚根因后修对应文件（DESIGN.md / 代码 / qa-plan.md / 该 BUG sub-issue acceptance 等），把上限调高（`pm.max_release_qa_cycles`）或手动 reopen 本 issue + 摘 `need-human` label，PM 下一轮就会再开一个 release-qa。\n3. 也可以人工把 release-qa 验证一次，过了的话直接给最新 release-qa label `release-qa-passed` + 关单，PM 会接到 verdict 切 release。",
		marker, headline, rqLink)
	if _, err := a.Gitea.Comment(target, epicNum, body); err != nil {
		tlog.Warnf(a.Name(), "release-qa cap epic comment %s#%d: %v", target, epicNum, err)
	}
	if latestRQ != nil {
		_, _ = a.Gitea.Comment(target, latestRQ.Number, fmt.Sprintf("%s\n\n本 release-qa 失败后达 cycle 上限，PM 已停止自动开新一轮，并把 epic %s 标 `need-human`。详见 epic 评论。", marker, a.issueLink(target, epicNum)))
	}
	a.notify(ctx, "escalation",
		fmt.Sprintf("%s epic %d release-qa 达上限 (%d/%d)", target, epicNum, cycles, cap),
		fmt.Sprintf("**epic**: %s\n**最新 release-qa**: %s\n连续 %d 轮失败，PM 已停止自动开新一轮。",
			a.issueLink(target, epicNum),
			func() string {
				if latestRQ != nil {
					return a.issueLink(target, latestRQ.Number)
				}
				return "-"
			}(),
			cycles))
	tlog.Warnf(a.Name(), "release-qa cap hit %s epic=%d cycles=%d cap=%d → epic labeled need-human", target, epicNum, cycles, cap)
	return nil
}

// hasReleasedMarker checks the inbox issue's comment stream for a prior
// successful release marker for the given target repo. Used to make
// checkDeliveredInbox idempotent so a transient failure mid-release doesn't
// re-merge dev→main twice.
func hasReleasedMarker(cms []gitea.Comment, target string) bool {
	needle := "teagent-released target=" + target
	for _, c := range cms {
		if strings.Contains(c.Body, needle) {
			return true
		}
	}
	return false
}

// cutRelease performs the dev→main release sequence for an engineering repo:
// (1) create PR, (2) merge, (3) tag a date-based version, (4) create
// matching Gitea release with a body listing the delivered sub-issues.
// Returns the release HTML URL and the tag name.
func (a *PMAgent) cutRelease(target string, epic *gitea.Issue, open []gitea.Issue, epicNum int64) (string, string, error) {
	// Pre-flight: if a previous cutRelease already opened a dev→main release
	// PR that we couldn't merge (e.g. dev↔main divergence), do NOT start a
	// new release: each retry burns a full README-refresh LLM round, advances
	// dev's HEAD, and produces yet another mergeable=false PR — the test/
	// android-tri-player#55 dead-loop. Surface to humans instead so the
	// conflict gets fixed (typically by merging main back into dev) before
	// the next release attempt.
	if existing := a.findOpenReleasePR(target); existing != nil {
		shortSha := existing.Head.Sha
		if len(shortSha) > 8 {
			shortSha = shortSha[:8]
		}
		a.escalateStuckReleasePR(target, epic, epicNum, existing)
		return "", "", fmt.Errorf("release PR #%d already open (head=%s mergeable=%v) — skipping cutRelease until it merges or a human intervenes",
			existing.Number, shortSha, existing.Mergeable)
	}
	tag := "v" + time.Now().UTC().Format("20060102-150405")
	// Build a release body that lists the delivered sub-issues for the
	// changelog. Uses the same `Split from #<epic>` heuristic as elsewhere.
	var notes strings.Builder
	notes.WriteString(fmt.Sprintf("Epic: #%d %s\n\nDelivered sub-issues:\n", epicNum, epic.Title))
	for _, sub := range open {
		if sub.Number == epicNum || sub.PullRequest != nil {
			continue
		}
		m := splitFromRe.FindStringSubmatch(sub.Body)
		if len(m) < 2 {
			continue
		}
		n, _ := strconvAtoi(m[1])
		if int64(n) != epicNum {
			continue
		}
		notes.WriteString(fmt.Sprintf("- #%d %s\n", sub.Number, sub.Title))
	}
	// Refresh README.md on dev BEFORE opening the release PR — the PR diff
	// then carries doc updates too, main/dev stay in sync after merge, and
	// the next release doesn't hit a README conflict. We let an LLM rewrite
	// the whole README (intro/build/run + new changelog entry, stripping
	// any leftover design notes) rather than just appending changelog.
	// Failures are non-fatal: the release still ships, doc just lags a
	// cycle and the next tick retries.
	if err := a.refreshReadmeForRelease(context.Background(), target, tag); err != nil {
		tlog.Warnf(a.Name(), "readme refresh %s: %v", target, err)
	}
	// Open the release PR. Title intentionally matches what SA's review
	// prompt expects (feat/feature/chore prefix isn't required for release
	// PRs since no review hits them — PM merges directly).
	pr, err := a.Gitea.CreatePR(target, gitea.CreatePRReq{
		Title: "release: " + tag,
		Body:  notes.String(),
		Head:  "dev",
		Base:  "main",
	})
	if err != nil {
		return "", "", fmt.Errorf("create release PR: %w", err)
	}
	if err := a.Gitea.MergePR(target, pr.Number, gitea.MergePROpts{
		Method:  "merge",
		Message: "release " + tag,
		// release PR is dev→main; never delete dev.
	}); err != nil {
		return "", "", fmt.Errorf("merge release PR #%d: %w", pr.Number, err)
	}
	rel, err := a.Gitea.CreateRelease(target, gitea.CreateReleaseReq{
		TagName:         tag,
		TargetCommitish: "main",
		Name:            tag,
		Body:            notes.String(),
	})
	if err != nil {
		return "", "", fmt.Errorf("create release tag: %w", err)
	}
	// Best-effort: build & attach an installable artifact (currently Android APK)
	// so `releases/...` ships something the user can actually try, not just src.
	a.tryAttachReleaseArtifacts(target, rel.ID, tag)
	return rel.HTMLURL, tag, nil
}

// refreshReadmeForRelease asks an LLM to rewrite the entire README.md on
// `dev` for an outgoing release: refresh intro/build/run sections, prepend
// a new `### <tag>` block to the Changelog with the release's sub-issues,
// and strip any leftover "design notes" content (which belongs in DESIGN.md).
//
// The LLM uses `tea` to inspect the current README, recent issues, and
// DESIGN.md itself — we don't pre-collect context here (CLAUDE.md §4).
// Idempotency: if the tag already appears in README, skip the LLM round-trip.
//
// Output strategy: LLM writes the new README to a tmp path via its Write
// tool and returns only metadata in JSON. Embedding the full markdown in a
// JSON string field hits Claude's max output tokens and gets truncated mid-
// string for any non-trivial README (observed: sentinel-pulse#23 cut off in
// the middle of new_readme value, looping the agent every tick). Same
// pattern as SA's writeDesignDoc — see CLAUDE.md.
func (a *PMAgent) refreshReadmeForRelease(ctx context.Context, repo, tag string) error {
	cur, err := a.Gitea.GetRawFile(repo, "dev", "README.md")
	if err != nil {
		return fmt.Errorf("read README.md: %w", err)
	}
	body := string(cur)
	if strings.Contains(body, "### "+tag+"\n") || strings.Contains(body, "### "+tag+" ") {
		return nil
	}

	readmePath := filepath.Join(os.TempDir(),
		fmt.Sprintf("pm-release-readme-%s-%s.md", strings.ReplaceAll(repo, "/", "-"), tag))
	_ = os.Remove(readmePath)
	defer os.Remove(readmePath)

	prompt, err := a.LLM.LoadPrompt("pm_release_readme", map[string]string{
		"REPO":        repo,
		"TAG":         tag,
		"DATE":        time.Now().UTC().Format("2006-01-02"),
		"README_PATH": readmePath,
	})
	if err != nil {
		return err
	}
	var out struct {
		CommitMsg           string `json:"commit_msg"`
		StrippedDesignNotes bool   `json:"stripped_design_notes"`
		Notes               string `json:"notes"`
	}
	if _, err := a.LLM.CallJSON(ctx, a.CallOptsExt(llm.CallOpts{
		Stdin:          prompt,
		PermissionMode: "bypassPermissions",
	}), &out); err != nil {
		return err
	}
	readmeBytes, err := os.ReadFile(readmePath)
	if err != nil {
		return fmt.Errorf("LLM did not write %s: %w", readmePath, err)
	}
	newBody := strings.TrimSpace(string(readmeBytes))
	if newBody == "" {
		return fmt.Errorf("LLM wrote empty %s", readmePath)
	}
	if !strings.Contains(newBody, "### "+tag) {
		return fmt.Errorf("LLM new_readme missing ### %s entry", tag)
	}
	if newBody == strings.TrimSpace(body) {
		return nil
	}
	msg := strings.TrimSpace(out.CommitMsg)
	if msg == "" {
		msg = "docs(release): refresh README for " + tag
	}
	if err := a.Gitea.PutFile(repo, "dev", "README.md", msg, []byte(newBody+"\n")); err != nil {
		return err
	}
	if strings.TrimSpace(out.Notes) != "" {
		tlog.Infof(a.Name(), "release readme %s notes: %s", repo, out.Notes)
	}
	return nil
}

// handleReadmeEdits processes any open issues labeled `kind/readme` in repo
// — they are README copy/section edits routed by PM (skipping SA split / Dev
// implementation). For each: the LLM reads the current README via `tea`,
// produces a full new README, PM commits it to `dev`, comments back, closes.
func (a *PMAgent) handleReadmeEdits(ctx context.Context, repo string) error {
	labels, err := a.Gitea.EnsureLabels(repo)
	if err != nil {
		return err
	}
	issues, err := a.Gitea.SearchIssuesByLabel(repo, []string{"kind/readme"}, false)
	if err != nil {
		return err
	}
	for _, is := range issues {
		if is.PullRequest != nil || is.State == "closed" {
			continue
		}
		if err := a.handleReadmeEditOne(ctx, repo, is, labels); err != nil {
			tlog.Warnf(a.Name(), "readme edit %s#%d: %v", repo, is.Number, err)
			if errors.Is(err, llm.ErrCooldown) {
				return err
			}
		}
	}
	return nil
}

func (a *PMAgent) handleReadmeEditOne(ctx context.Context, repo string, is gitea.Issue, labels map[string]int64) error {
	var commentsBuf strings.Builder
	if cs, err := a.Gitea.ListComments(repo, is.Number); err == nil {
		for _, c := range cs {
			body := strings.TrimSpace(c.Body)
			if body == "" || strings.HasPrefix(body, "<!-- teagent") {
				continue
			}
			fmt.Fprintf(&commentsBuf, "--- @%s ---\n%s\n\n", c.User.Login, body)
		}
	}
	// Same output strategy as writeDesignDoc / refreshReadmeForRelease: LLM
	// writes the new README to a tmp file via its Write tool, returns only
	// metadata in JSON. Stuffing a multi-KB README into a JSON string field
	// blows past Claude's max output tokens and truncates mid-string
	// (sentinel-pulse#23: "unexpected end of JSON input" body cut off in
	// the middle of new_readme).
	readmePath := filepath.Join(os.TempDir(),
		fmt.Sprintf("pm-readme-edit-%s-%d.md", strings.ReplaceAll(repo, "/", "-"), is.Number))
	_ = os.Remove(readmePath)
	defer os.Remove(readmePath)

	prompt, err := a.LLM.LoadPrompt("pm_readme_edit", map[string]string{
		"REPO":        repo,
		"ISSUE_NUM":   fmt.Sprint(is.Number),
		"TITLE":       is.Title,
		"BODY":        is.Body,
		"COMMENTS":    strings.TrimSpace(commentsBuf.String()),
		"README_PATH": readmePath,
	})
	if err != nil {
		return err
	}
	var out struct {
		Action    string   `json:"action"`
		CommitMsg string   `json:"commit_msg"`
		UserReply string   `json:"user_reply"`
		Questions []string `json:"questions"`
	}
	if _, err := a.LLM.CallJSON(ctx, a.CallOptsExt(llm.CallOpts{
		Stdin:          prompt,
		PermissionMode: "bypassPermissions",
	}), &out); err != nil {
		return err
	}

	switch out.Action {
	case "edit":
		readmeBytes, err := os.ReadFile(readmePath)
		if err != nil {
			return fmt.Errorf("LLM did not write %s: %w", readmePath, err)
		}
		newBody := strings.TrimSpace(string(readmeBytes))
		if newBody == "" {
			return fmt.Errorf("LLM wrote empty %s", readmePath)
		}
		msg := strings.TrimSpace(out.CommitMsg)
		if msg == "" {
			msg = fmt.Sprintf("docs(readme): apply #%d", is.Number)
		}
		// PutFile (singular) handles create-vs-update transparently;
		// PutFiles' batch API would 422 because README.md already exists.
		if err := a.Gitea.PutFile(repo, "dev", "README.md", msg, []byte(newBody+"\n")); err != nil {
			return err
		}
		marker := gitea.MakeMarker(fmt.Sprintf("readme-edit-%d", is.Number), a.Self.Name)
		body := marker + "\n\n"
		if r := strings.TrimSpace(out.UserReply); r != "" {
			body += r + "\n\n"
		}
		body += fmt.Sprintf("✅ 已在 `dev` 分支更新 README.md（commit: %s）。下次 release 会带上。", msg)
		_, _ = a.Gitea.Comment(repo, is.Number, body)
		closed := "closed"
		_ = a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{State: &closed})
		tlog.Infof(a.Name(), "readme edit landed %s#%d", repo, is.Number)
		return nil

	case "reject":
		// Hand back to normal flow: drop kind/readme, add need-analysis so SA picks up.
		body := gitea.MakeMarker(fmt.Sprintf("readme-reject-%d", is.Number), a.Self.Name) + "\n\n"
		if r := strings.TrimSpace(out.UserReply); r != "" {
			body += r + "\n\n"
		}
		body += "本工单实际涉及代码 / 构建 / 设计变更，已转回正常流程（`need-analysis`），由 SA 切分。"
		_, _ = a.Gitea.Comment(repo, is.Number, body)
		if id := labels["kind/readme"]; id != 0 {
			_ = a.Gitea.RemoveLabel(repo, is.Number, id)
		}
		if id := labels["need-analysis"]; id != 0 {
			_ = a.Gitea.AddLabels(repo, is.Number, []int64{id})
		}
		return nil

	case "ask":
		body := gitea.MakeMarker(fmt.Sprintf("readme-ask-%d", is.Number), a.Self.Name) + "\n\n"
		if r := strings.TrimSpace(out.UserReply); r != "" {
			body += r + "\n\n"
		}
		if len(out.Questions) > 0 {
			body += "请补充以下信息：\n"
			for _, q := range out.Questions {
				body += "- " + q + "\n"
			}
		}
		_, _ = a.Gitea.Comment(repo, is.Number, body)
		return nil

	default:
		return fmt.Errorf("unknown readme-edit action %q", out.Action)
	}
}

// tryAttachReleaseArtifacts asks an LLM what installable artifacts (if any) make
// sense for this project, runs the build script the LLM produces, then uploads
// every matched output file to the release. Any step failing is non-fatal — the
// release stands without binaries; we just log and move on.
//
// The LLM is the source of truth for "what should ship": Android Gradle → APK,
// Flutter → APK / IPA, Go CLI → static binary, web app → built tarball, docs
// repo → skip. PM never hardcodes the build command or output path.
func (a *PMAgent) tryAttachReleaseArtifacts(repo string, releaseID int64, tag string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	ws := git.New(a.Cfg.ReposDir, a.Self.Name, "", "", a.Cfg.Gitea.SSHHost)
	if tok, err := a.Self.Token(); err == nil {
		ws.HTTPSURL = a.Cfg.Gitea.URL
		ws.HTTPSUser = a.Self.GiteaUser
		ws.HTTPSToken = tok
	}
	dir, err := ws.EnsureClone(ctx, repo, "main")
	if err != nil {
		tlog.Warnf(a.Name(), "release-artifact clone %s: %v", repo, err)
		return
	}

	prompt, err := a.LLM.LoadPrompt("pm_release", map[string]string{
		"REPO":    repo,
		"TAG":     tag,
		"WORKDIR": dir,
	})
	if err != nil {
		tlog.Warnf(a.Name(), "release-artifact load prompt: %v", err)
		return
	}
	var plan struct {
		Build   bool     `json:"build"`
		Reason  string   `json:"reason"`
		Lang    string   `json:"lang"`
		Script  string   `json:"script"`
		Outputs []string `json:"outputs"` // glob patterns relative to workdir
	}
	callOpts := llm.CallOpts{Stdin: prompt, WorkDir: dir, PermissionMode: "bypassPermissions"}
	if _, err := a.LLM.CallJSON(ctx, a.CallOptsExt(callOpts), &plan); err != nil {
		tlog.Warnf(a.Name(), "release-artifact plan: %v", err)
		return
	}
	if !plan.Build || strings.TrimSpace(plan.Script) == "" || len(plan.Outputs) == 0 {
		tlog.Infof(a.Name(), "release-artifact %s %s: skip (%s)", repo, tag, plan.Reason)
		return
	}

	ext := ".sh"
	interp := []string{"bash"}
	if strings.ToLower(plan.Lang) == "python" {
		ext = ".py"
		interp = []string{"python3"}
	}
	scriptPath := filepath.Join(os.TempDir(), fmt.Sprintf("pm-release-%s-%s%s", strings.ReplaceAll(repo, "/", "-"), tag, ext))
	if err := os.WriteFile(scriptPath, []byte(plan.Script), 0o755); err != nil {
		tlog.Warnf(a.Name(), "release-artifact write script: %v", err)
		return
	}
	defer os.Remove(scriptPath)

	args := append(append([]string{}, interp[1:]...), scriptPath)
	cmd := exec.CommandContext(ctx, interp[0], args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		tlog.Warnf(a.Name(), "release-artifact %s build: %v\n%.2000s", repo, err, string(out))
		return
	}

	uploaded := 0
	for _, pat := range plan.Outputs {
		matches, _ := filepath.Glob(filepath.Join(dir, pat))
		for _, m := range matches {
			fi, err := os.Stat(m)
			if err != nil || fi.IsDir() {
				continue
			}
			data, err := os.ReadFile(m)
			if err != nil {
				tlog.Warnf(a.Name(), "release-artifact read %s: %v", m, err)
				continue
			}
			name := filepath.Base(m)
			asset, err := a.Gitea.UploadReleaseAsset(repo, releaseID, name, "", data)
			if err != nil {
				tlog.Warnf(a.Name(), "release-artifact upload %s: %v", name, err)
				continue
			}
			uploaded++
			tlog.Infof(a.Name(), "release-artifact %s attached %s (%d bytes) -> %s", repo, name, len(data), asset.BrowserDownloadURL)
		}
	}
	if uploaded == 0 {
		tlog.Warnf(a.Name(), "release-artifact %s: build ok but no files matched outputs %v", repo, plan.Outputs)
	}
}

func (a *PMAgent) setSingleLabel(repo string, num int64, label string) error {
	labels, _ := a.Gitea.EnsureLabels(repo)
	id := labels[label]
	if id == 0 {
		// label may live outside the workflow set (e.g. inbox-* — created lazily).
		var ok bool
		id, ok, _ = a.Gitea.LabelIDByName(repo, label)
		if !ok {
			nl, err := a.Gitea.CreateLabel(repo, gitea.CreateLabelReq{Name: label, Color: "#cccccc"})
			if err != nil {
				return err
			}
			id = nl.ID
		}
	}
	return a.Gitea.ReplaceLabels(repo, num, []int64{id})
}

func (a *PMAgent) appendManagedRepos(target string) error {
	data, err := a.Gitea.GetRawFile(a.Cfg.MetaRepo, "", "managed-repos.yaml")
	if err != nil {
		return err
	}
	var doc struct {
		Repos []string `yaml:"repos"`
	}
	if len(data) > 0 {
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return err
		}
	}
	for _, r := range doc.Repos {
		if r == target {
			return nil // already there
		}
	}
	doc.Repos = append(doc.Repos, target)
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return err
	}
	return a.Gitea.PutFile(a.Cfg.MetaRepo, "", "managed-repos.yaml", "chore: register "+target, out)
}

// readmeSkeleton is the starter README PM drops on the `dev` branch at repo
// bootstrap. README is **owned by SA / PM** — Dev must not edit it (the
// SA review prompt rejects any PR that touches README.md or DESIGN.md).
// Spec details live in DESIGN.md instead. Two %s slots: project name,
// description.
const readmeSkeleton = "# %s\n\n" +
	"%s\n\n" +
	"> 本仓由 teagent 管理。`dev` 分支为日常开发分支；通过 QA 测试后由 PM 合并到 `main` 并打 release tag。\n\n" +
	"## 技术栈\n\n（SA 在 DESIGN.md 落地后会更新此处：语言、主要框架、运行时、版本约束。）\n\n" +
	"## 设计与 spec\n\n" +
	"本仓的模块接口、UI 元素、非功能性约束**全部**记录在 [`DESIGN.md`](./DESIGN.md)。\n\n" +
	"- DESIGN.md 由 SA 维护；Dev 只读不改\n" +
	"- 测试用例集 [`tests/qa-plan.md`](./tests/qa-plan.md) 由 QA 基于 DESIGN.md 自动生成\n" +
	"- Dev 觉得 DESIGN 不可实现，应在 issue 上加 `need-redesign` label 让 SA 重写\n\n" +
	"## 如何构建 / 运行\n\n（SA 第一个任务里更新：本地构建命令、运行命令、依赖安装。）\n\n" +
	"## Changelog\n\n_（每次 release 时由 PM 自动追加 tag 和摘要。）_\n"

// designSkeleton is the empty DESIGN.md PM drops at repo bootstrap. SA
// fills in real content during the first epic split via sa_design.md.
// Section IDs are placeholders the LLM will replace; the structure is
// what matters here.
const designSkeleton = `# DESIGN

> 本文件是本仓的 spec 真相来源，由 SA 维护。Dev 只读不改；QA 基于本文件生成 ` + "`tests/qa-plan.md`" + `。

## 模块接口

_（SA 在第一个 epic 切分后填写：每个模块用 ` + "`### Name <!-- id=kebab-case -->`" + ` 锚点 + 函数签名 / 数据结构。）_

## UI 元素

_（SA 在第一个 epic 切分后填写：每屏 / 每个关键控件用 ` + "`### Screen <!-- id=kebab-case -->`" + ` 锚点 + 颜色 hex / 文案原话 / 布局描述。）_

## 非功能性约束

_（性能 / 兼容 / 资源 等可观察约束。）_
`

// CISkeleton is the placeholder Gitea Actions workflow. SA's first sub-task
// for any non-trivial repo instructs Dev to replace the noop step with the
// real language's build+test commands. Triggers are intentionally narrow:
// only PRs targeting dev/main run automatically (avoids burning CI on every
// feature-branch push), and workflow_dispatch lets humans run on demand.
//
// NOTE on checkout: we deliberately do **not** use `actions/checkout@v3` /
// `@v4`. On a Gitea instance hosted under a subpath (e.g.
// `https://host/gitea`) those actions resolve the clone URL via JS
// `new URL(repo, GITHUB_SERVER_URL)`, which by RFC 3986 strips the trailing
// path segment when GITHUB_SERVER_URL has no trailing slash — so
// `https://host/gitea` + `AI/test` resolves to `https://host/AI/test`
// (404). Bash string concatenation preserves the subpath; we use that.
const CISkeleton = `name: ci
on:
  pull_request:
    branches: [dev, main]
  workflow_dispatch:
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      # Manual checkout — actions/checkout@v3 mangles subpath Gitea URLs.
      # Notes:
      #  - GITHUB_TOKEN is NOT auto-exported into the shell on Gitea Actions;
      #    we inject ${{ github.token }} via the step's env: block.
      #  - We embed the token directly in the remote URL
      #    (https://x-access-token:TOKEN@host/path.git) instead of using
      #    http.extraheader — survives subpaths, no interactive auth prompt.
      - name: Checkout
        env:
          GH_TOKEN: ${{ github.token }}
        run: |
          set -euo pipefail
          host_path="${GITHUB_SERVER_URL#https://}"
          host_path="${host_path#http://}"
          git init .
          git remote add origin "https://x-access-token:${GH_TOKEN}@${host_path}/${GITHUB_REPOSITORY}.git"
          git fetch --depth=1 origin "${GITHUB_SHA}"
          git checkout -f "${GITHUB_SHA}"
      # Dev fills in language-specific build/test steps in the first task.
      - name: noop
        run: echo "no test target configured yet"
`

// forceBranchField rewrites the `Branch:` line in an issue-fields block (or
// inserts one at the top if missing). Used to pin engineering-repo epics to
// `dev` regardless of what the LLM produced.
func forceBranchField(body, branch string) string {
	lines := strings.Split(body, "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "Branch:") {
			lines[i] = "Branch: " + branch
			return strings.Join(lines, "\n")
		}
	}
	// No Branch field present — prepend one.
	return "Branch: " + branch + "\n" + body
}

func defStr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// ---------- escalations ----------

type memUpdate struct {
	AgentMemory string `json:"agent_memory"` // empty means leave unchanged
	RoleMemory  string `json:"role_memory"`
	Notes       string `json:"notes"`
}

// handleEscalations scans every active non-meta repo for need-human issues
// carrying an unprocessed teagent-event marker, and rewrites memory accordingly.
func (a *PMAgent) handleEscalations(ctx context.Context) error {
	for _, repo := range a.ActiveRepos() {
		if a.IsMetaRepo(repo) {
			continue
		}
		issues, err := a.Gitea.SearchIssuesByLabel(repo, []string{"need-human"}, false)
		if err != nil {
			tlog.Warnf(a.Name(), "escalation search %s: %v", repo, err)
			continue
		}
		for _, is := range issues {
			if err := a.escalateOne(ctx, repo, is); err != nil {
				tlog.Warnf(a.Name(), "escalateOne %s#%d: %v", repo, is.Number, err)
			}
		}
	}
	return nil
}

func (a *PMAgent) escalateOne(ctx context.Context, repo string, is gitea.Issue) error {
	cms, err := a.Gitea.ListComments(repo, is.Number)
	if err != nil {
		return err
	}
	// Find latest event marker; check if it has been processed.
	var eventCm *gitea.Comment
	for i := range cms {
		if strings.Contains(cms[i].Body, "<!-- teagent-event ") {
			c := cms[i]
			eventCm = &c
		}
	}
	if eventCm == nil {
		return nil
	}
	processedTag := fmt.Sprintf("<!-- teagent-memory-updated event-cm=%d -->", eventCm.ID)
	for _, c := range cms {
		if strings.Contains(c.Body, processedTag) {
			return nil // already handled
		}
	}

	// Identify the agent that emitted the event (parse "agent=<name>").
	targetAgent := parseKV(eventCm.Body, "agent=")
	if targetAgent == "" {
		targetAgent = a.guessAgentFromIssue(is)
	}
	role := a.roleOf(targetAgent)
	if role == "" {
		return fmt.Errorf("cannot resolve role for agent %q", targetAgent)
	}
	// PM does not edit its own memory — that would be self-reinforcing and
	// hard to audit. If an event somehow targets a PM agent, drop a marker
	// and skip so we don't loop on it.
	if role == "pm" {
		processedTag := fmt.Sprintf("<!-- teagent-memory-updated event-cm=%d -->", eventCm.ID)
		_, _ = a.Gitea.Comment(repo, is.Number, processedTag+"\n\nPM 不修改自身 memory，跳过该事件。")
		tlog.Infof(a.Name(), "skip self-memory update for %s#%d (target=%s)", repo, is.Number, targetAgent)
		return nil
	}

	// Load existing memory files (may be missing → empty).
	curAgent := readOr(a.Gitea, a.Cfg.MetaRepo, "agents/"+targetAgent+".md")
	curRole := readOr(a.Gitea, a.Cfg.MetaRepo, "roles/"+role+".md")

	// Build prompt and call LLM.
	prompt, err := a.LLM.LoadPrompt("pm_memory_update", map[string]string{
		"AGENT":         targetAgent,
		"ROLE":          role,
		"REPO":          repo,
		"ISSUE_NUM":     fmt.Sprint(is.Number),
		"ISSUE_TITLE":   is.Title,
		"ISSUE_BODY":    is.Body,
		"EVENT_BODY":    eventCm.Body,
		"CUR_AGENT_MD":  curAgent,
		"CUR_ROLE_MD":   curRole,
		"COMMENT_TAIL":  joinTailComments(cms, 5),
	})
	if err != nil {
		return err
	}
	var upd memUpdate
	if _, err := a.LLM.CallJSON(ctx, a.CallOpts(prompt), &upd); err != nil {
		return err
	}
	wrote := false
	if strings.TrimSpace(upd.AgentMemory) != "" {
		msg := fmt.Sprintf("memory: update agents/%s.md (event %s#%d cm=%d)", targetAgent, repo, is.Number, eventCm.ID)
		if err := a.Gitea.PutFile(a.Cfg.MetaRepo, "", "agents/"+targetAgent+".md", msg, []byte(upd.AgentMemory)); err != nil {
			tlog.Warnf(a.Name(), "put agent memory: %v", err)
		} else {
			wrote = true
		}
	}
	if strings.TrimSpace(upd.RoleMemory) != "" {
		msg := fmt.Sprintf("memory: update roles/%s.md (event %s#%d cm=%d)", role, repo, is.Number, eventCm.ID)
		if err := a.Gitea.PutFile(a.Cfg.MetaRepo, "", "roles/"+role+".md", msg, []byte(upd.RoleMemory)); err != nil {
			tlog.Warnf(a.Name(), "put role memory: %v", err)
		} else {
			wrote = true
		}
	}

	// Always reply with the processed marker so we don't loop.
	reply := processedTag + "\n\nPM 已根据该事件调整记忆。"
	if upd.Notes != "" {
		reply += "\n\n要点：" + upd.Notes
	}
	if !wrote {
		reply += "\n\n（未实际改写：LLM 判定无需更新）"
	}
	if _, err := a.Gitea.Comment(repo, is.Number, reply); err != nil {
		return err
	}
	if wrote {
		_ = a.Mgr.RefreshMemory(ctx)
	}
	a.notify(ctx, "escalation",
		fmt.Sprintf("agent %s 卡住，需要关注", targetAgent),
		fmt.Sprintf("**issue**: %s — %s\n**事件**: %s\n**memory updated**: %v\n\n%s",
			a.issueLink(repo, is.Number), is.Title,
			strings.TrimSpace(strings.SplitN(eventCm.Body, "-->", 2)[0]+"-->"),
			wrote, upd.Notes))
	return nil
}

func parseKV(text, prefix string) string {
	return gitea.ParseMarkerField(text, prefix)
}

func (a *PMAgent) guessAgentFromIssue(is gitea.Issue) string {
	if is.Assignee != nil {
		return is.Assignee.Login
	}
	for _, ag := range a.Cfg.Agents {
		if ag.Role == "dev" {
			return ag.Name
		}
	}
	return ""
}

func (a *PMAgent) roleOf(agentName string) string {
	for _, ag := range a.Cfg.Agents {
		if ag.Name == agentName || ag.GiteaUser == agentName {
			return ag.Role
		}
	}
	return ""
}

func readOr(c *gitea.Client, repo, path string) string {
	data, err := c.GetRawFile(repo, "", path)
	if err != nil || data == nil {
		return ""
	}
	return string(data)
}

func joinTailComments(cms []gitea.Comment, n int) string {
	if len(cms) > n {
		cms = cms[len(cms)-n:]
	}
	var b strings.Builder
	for _, c := range cms {
		fmt.Fprintf(&b, "--- @%s ---\n%s\n\n", c.User.Login, c.Body)
	}
	return b.String()
}

// ---------- auto-merge approved PRs ----------

// mergeApprovedPRs scans open PRs in repo and merges any that satisfy:
//   - has at least one APPROVED review (non-stale)
//   - has zero outstanding REQUEST_CHANGES reviews
//   - is mergeable (no conflicts; gitea's `mergeable` flag)
//   - does NOT carry a `do-not-merge` label
//
// On success it adds a marker comment on the PR for traceability. After the
// merge, SA's promoteMergedPRs (next SA tick) flips the referenced issue's
// label to done and closes it; release-qa is filed by PM later when the
// whole epic lands.
func (a *PMAgent) mergeApprovedPRs(ctx context.Context, repo string) error {
	prs, err := a.Gitea.ListOpenPRs(repo)
	if err != nil {
		return err
	}
	for _, pr := range prs {
		if hasLabelInPR(pr, "do-not-merge") || hasLabelInPR(pr, "wip") {
			continue
		}
		if !pr.Mergeable {
			// Real merge conflict with base. With two Devs in flight the dev
			// branch moves fast; whoever's PR is behind gets a hard conflict
			// and would otherwise sit forever. Push it back through the
			// review-failed → reworkOne loop, which always re-implements
			// against the latest base.
			a.flagForRebase(ctx, repo, pr)
			continue
		}
		reviews, err := a.Gitea.ListPRReviews(repo, pr.Number)
		if err != nil {
			tlog.Warnf(a.Name(), "list reviews %s#%d: %v", repo, pr.Number, err)
			continue
		}
		// Take the latest non-stale review per user; tally APPROVED vs REQUEST_CHANGES.
		latest := map[string]gitea.PRReview{}
		for _, r := range reviews {
			if r.State == "" || r.State == "PENDING" || r.Stale {
				continue
			}
			prev, ok := latest[r.User.Login]
			if !ok || r.SubmittedAt.After(prev.SubmittedAt) {
				latest[r.User.Login] = r
			}
		}
		hasApproved, hasChanges := false, false
		for _, r := range latest {
			switch r.State {
			case "APPROVED":
				hasApproved = true
			case "REQUEST_CHANGES":
				hasChanges = true
			}
		}
		if !hasApproved || hasChanges {
			continue
		}
		// Idempotency / safety: avoid retrying merge on a PR we've already touched.
		// (Gitea returns an error on double-merge anyway, but checking comments avoids
		// cluttering logs with noise.)
		marker := fmt.Sprintf("<!-- teagent-merged-by pm=%s pr=%d -->", a.Self.Name, pr.Number)
		cms, _ := a.Gitea.ListComments(repo, pr.Number)
		alreadyTouched := false
		for _, c := range cms {
			if strings.Contains(c.Body, marker) {
				alreadyTouched = true
				break
			}
		}
		if alreadyTouched {
			continue
		}
		msg := fmt.Sprintf("Merged automatically by teagent PM (`%s`) — SA approved", a.Self.Name)
		// Delete the head branch on merge — Dev's feat/* branches are
		// single-shot and pile up fast (sentinel-pulse had 10+ stale
		// feat/* leftovers). Gate: only delete branches that look like
		// Dev's naming pattern; never touch dev/main even if a PR target
		// somehow points there (defense in depth — also enforced by the
		// release path which sets DeleteBranchAfterMerge=false explicitly).
		deleteHead := isDevFeatureBranch(pr.Head.Ref)
		// Method=rebase: Dev pre-squashes to 1 commit (SA review precheck
		// `commit_count == 1`) so a Gitea "merge" creates a no-op merge
		// commit that adds zero info, just clutters `git log`. Rebase
		// fast-forwards the PR's single commit onto dev/main → linear
		// history with just Dev's actual commit. Release path (cutRelease)
		// keeps method=merge so the dev→main boundary still has a marker.
		if err := a.Gitea.MergePR(repo, pr.Number, gitea.MergePROpts{
			Method:                 "rebase",
			Message:                msg,
			DeleteBranchAfterMerge: deleteHead,
		}); err != nil {
			tlog.Warnf(a.Name(), "merge %s#%d: %v", repo, pr.Number, err)
			continue
		}
		_, _ = a.Gitea.Comment(repo, pr.Number, marker+"\n\n"+msg+"。下次 SA tick 会把对应 issue 标 `done` 关单。")
		tlog.Infof(a.Name(), "merged %s#%d (head=%s deleted=%v)", repo, pr.Number, pr.Head.Ref, deleteHead)
		a.notify(ctx, "automerge",
			"PR 已自动合并",
			fmt.Sprintf("**PR**: %s — %s\n**作者**: %s",
				a.issueLink(repo, pr.Number), pr.Title, pr.User.Login))
	}
	return nil
}

// isDevFeatureBranch returns true for branch names that match Dev's auto-
// generated head branches: `feat/...` or `feature/...`. Anything else
// (`dev`, `main`, `release/...`, `hotfix/...`, manual branches) is left
// alone — DeleteBranchAfterMerge gating uses this so we never accidentally
// nuke an integration branch.
func isDevFeatureBranch(name string) bool {
	return strings.HasPrefix(name, "feat/") || strings.HasPrefix(name, "feature/")
}

// pruneMergedFeatureBranches sweeps remote branches whose corresponding PR
// is merged but the branch lingered (older Gitea, atomic-delete race, or
// branches that pre-date this code). Only `feat/*` / `feature/*` heads are
// candidates; never touches dev/main.
//
// Cheap: at most one pass per PM tick per repo, bounded by ListClosedPRs.
func (a *PMAgent) pruneMergedFeatureBranches(ctx context.Context, repo string) {
	prs, err := a.Gitea.ListClosedPRs(repo)
	if err != nil {
		tlog.Warnf(a.Name(), "prune-branches %s: list closed PRs: %v", repo, err)
		return
	}
	pruned := 0
	for _, pr := range prs {
		if !pr.Merged {
			continue
		}
		head := pr.Head.Ref
		if !isDevFeatureBranch(head) {
			continue
		}
		// Skip if the branch is already gone (avoids a useless DELETE round-trip).
		if ok, err := a.Gitea.HasBranch(repo, head); err != nil {
			continue
		} else if !ok {
			continue
		}
		if err := a.Gitea.DeleteBranch(repo, head); err != nil {
			tlog.Warnf(a.Name(), "prune-branches %s: delete %s: %v", repo, head, err)
			continue
		}
		tlog.Infof(a.Name(), "prune-branches %s: deleted %s (PR #%d merged)", repo, head, pr.Number)
		pruned++
	}
	if pruned > 0 {
		tlog.Infof(a.Name(), "prune-branches %s: %d feat/* branches deleted", repo, pruned)
	}
}

// reopenNeedHumanIssues finds any closed issue that still carries
// `need-human` and reopens it (drops `done` if present). need-human's
// purpose is "human attention required" — closed makes it invisible.
// This catches edge cases (older code paths, manual closes, etc.).
func (a *PMAgent) reopenNeedHumanIssues(ctx context.Context, repo string) {
	all, err := a.Gitea.SearchIssuesAllStates(repo, []string{"need-human"}, false)
	if err != nil {
		tlog.Warnf(a.Name(), "reopen-need-human %s: list: %v", repo, err)
		return
	}
	reopened := 0
	for _, is := range all {
		if is.PullRequest != nil || is.State != "closed" {
			continue
		}
		// Drop `done` so the resulting open + need-human state is consistent
		// (open + done would still be visible but semantically odd).
		ids := []int64{}
		for _, l := range is.Labels {
			if l.Name == "done" {
				continue
			}
			ids = append(ids, l.ID)
		}
		if err := a.Gitea.ReplaceLabels(repo, is.Number, ids); err != nil {
			tlog.Warnf(a.Name(), "reopen-need-human %s#%d: relabel: %v", repo, is.Number, err)
			continue
		}
		open := "open"
		if err := a.Gitea.EditIssue(repo, is.Number, gitea.EditIssueReq{State: &open}); err != nil {
			tlog.Warnf(a.Name(), "reopen-need-human %s#%d: reopen: %v", repo, is.Number, err)
			continue
		}
		tlog.Infof(a.Name(), "reopen-need-human %s#%d: was closed with need-human → reopened (dropped done)", repo, is.Number)
		reopened++
	}
	if reopened > 0 {
		tlog.Infof(a.Name(), "reopen-need-human %s: %d issues reopened", repo, reopened)
	}
}

// flagForRebase signals a Dev that their PR has a real conflict with base.
// Implementation reuses the SA review-failed channel: write a synthetic
// review-marker comment keyed to the PR's current head SHA (so Dev's
// collectReviewFeedback picks it up) and apply the `review-failed` label.
// Dev's tickReworkPRs then runs reworkOne, which resets the workspace to
// the latest base and re-implements — i.e. rebases.
//
// Idempotent on a given SHA: once a marker for the current head SHA exists,
// further PM ticks bail out. Once Dev force-pushes a new SHA, the next PM
// tick sees the rebased PR (Mergeable=true) and resumes auto-merge.
// findOpenReleasePR returns the open release PR (head=dev base=main authored
// by this PM agent) for repo, or nil. Used by cutRelease to avoid creating a
// duplicate when the previous one is stuck on a merge conflict.
func (a *PMAgent) findOpenReleasePR(repo string) *gitea.PullRequest {
	prs, err := a.Gitea.ListOpenPRs(repo)
	if err != nil {
		return nil
	}
	for i := range prs {
		p := prs[i]
		if p.Head.Ref == "dev" && p.Base.Ref == "main" && p.User.Login == a.Self.GiteaUser {
			return &p
		}
	}
	return nil
}

// escalateStuckReleasePR labels the epic + the stuck release PR with
// `need-human` and posts an explanatory comment exactly once (idempotent via
// marker). Triggered when cutRelease finds a still-open release PR from a
// prior cycle — typically a dev↔main divergence that no agent can fix
// automatically.
func (a *PMAgent) escalateStuckReleasePR(repo string, epic *gitea.Issue, epicNum int64, pr *gitea.PullRequest) {
	marker := fmt.Sprintf("<!-- teagent-release-stuck repo=%s pr=%d -->", repo, pr.Number)
	cms, _ := a.Gitea.ListComments(repo, pr.Number)
	for _, c := range cms {
		if strings.Contains(c.Body, marker) {
			return // already escalated
		}
	}
	shortSha := pr.Head.Sha
	if len(shortSha) > 8 {
		shortSha = shortSha[:8]
	}
	body := fmt.Sprintf("%s\n\n🛑 **release PR 卡住 — 需人工介入**\n\nPR #%d (`dev`→`main`, head `%s`, mergeable=%v) 是上一轮 release 没合上的残留。PM 不会再开新一轮 release，因为：\n- 每轮都会重写一次 README（LLM 调用），\n- 每次写都会推一笔 commit 到 `dev`，PR head 跟着往前跑，\n- mergeable 状态不变，最后形成死循环（仅烧 token，不解决冲突）。\n\n请人工：\n1. 先把 `main` 的新内容合回 `dev`（如 `git checkout dev && git merge origin/main`），解决冲突后 push。\n2. PR mergeable 变 true 后，PM 下一轮会自动跑 cutRelease 接力（或人工直接 merge 也行）。\n3. 如果是另起一轮 release，先关掉本 PR 再让 PM 重跑。",
		marker, pr.Number, shortSha, pr.Mergeable)
	if _, err := a.Gitea.Comment(repo, pr.Number, body); err != nil {
		tlog.Warnf(a.Name(), "stuck release comment %s#%d: %v", repo, pr.Number, err)
	}
	// Label the PR + epic need-human so it surfaces in human review queues.
	labels, _ := a.Gitea.EnsureLabels(repo)
	humanID := labels["need-human"]
	if humanID != 0 {
		ids := []int64{humanID}
		for _, l := range pr.Labels {
			if l.Name != "need-human" {
				ids = append(ids, l.ID)
			}
		}
		_ = a.Gitea.ReplaceLabels(repo, pr.Number, ids)
		if epic != nil {
			eids := []int64{humanID}
			for _, l := range epic.Labels {
				if l.Name != "need-human" {
					eids = append(eids, l.ID)
				}
			}
			_ = a.Gitea.ReplaceLabels(repo, epicNum, eids)
		}
	}
	tlog.Warnf(a.Name(), "release PR %s#%d stuck (mergeable=%v) → epic %d need-human", repo, pr.Number, pr.Mergeable, epicNum)
}

func (a *PMAgent) flagForRebase(ctx context.Context, repo string, pr gitea.PullRequest) {
	// Release PRs (head=dev → base=main, authored by PM) cannot be fixed by
	// Dev rework: rework re-implements feature work on a feature branch, but
	// a dev↔main divergence requires merging main back into dev (a human or
	// a dedicated flow). Don't push them through review-failed → Dev rework
	// — that just spams the PR with comments while burning Dev LLM cycles
	// on a prompt that doesn't match the situation.
	if pr.Head.Ref == "dev" && pr.Base.Ref == "main" && pr.User.Login == a.Self.GiteaUser {
		// cutRelease's own pre-flight will escalate this PR to need-human;
		// leave the rebase-flag path alone.
		return
	}
	cms, _ := a.Gitea.ListComments(repo, pr.Number)
	for _, c := range cms {
		if strings.HasPrefix(c.Body, gitea.MarkerPrefix) && strings.Contains(c.Body, "sha="+pr.Head.Sha) {
			return // already flagged for this exact SHA
		}
	}
	shortSha := pr.Head.Sha
	if len(shortSha) > 8 {
		shortSha = shortSha[:8]
	}
	body := gitea.MakeReviewMarker(pr.Head.Sha, a.Self.Name, "comment") +
		"\n\n## ⚠️ 与目标分支冲突\n\nPR 头 (`" + shortSha + "`) 与目标分支 `" + pr.Base.Ref +
		"` 存在合并冲突（Gitea 报告 `mergeable=false`）——`" + pr.Base.Ref +
		"` 自本 PR 创建后已合入其它工作。\n\n**请在最新 `" + pr.Base.Ref +
		"` 上重新实现本任务再 force-push**。Dev rework 流程会自动把工作树 reset 到 base 上跑 LLM；新 SHA 推上来后 SA 会重新评审。"
	if _, err := a.Gitea.Comment(repo, pr.Number, body); err != nil {
		tlog.Warnf(a.Name(), "rebase-flag comment %s#%d: %v", repo, pr.Number, err)
		return
	}
	labels, _ := a.Gitea.EnsureLabels(repo)
	ids := []int64{}
	hasReviewFailed := false
	for _, l := range pr.Labels {
		if l.Name == "need-review" {
			continue
		}
		if l.Name == "review-failed" {
			hasReviewFailed = true
		}
		ids = append(ids, l.ID)
	}
	if !hasReviewFailed {
		if id, ok := labels["review-failed"]; ok {
			ids = append(ids, id)
		}
	}
	_ = a.Gitea.ReplaceLabels(repo, pr.Number, ids)
	tlog.Warnf(a.Name(), "flagged %s#%d for rebase (mergeable=false)", repo, pr.Number)
}

// ---------- liveness ----------

// livenessAlert is a single grievance — one reason to think the system has a
// stuck spot. Multiple alerts in a tick are bundled into one sticky update.
//
// Identity is the stable "what's wrong" key used for dedup; Subject and
// Detail are the human-facing rendering and *do* drift (they embed live
// durations that tick up every minute). Without a separate identity, a
// stale issue at "2h10m" produced a different alert hash from "2h11m" a
// minute later, so PM repeatedly re-published the same grievance, spamming
// the sticky and WeCom every tick.
type livenessAlert struct {
	Severity string // "warn" | "alert"
	Identity string // stable key (no live durations) for hash-based dedup
	Subject  string
	Detail   string
}

// livenessCheck inspects:
//
//  1. per-agent heartbeats (state/heartbeat_<name>); stale if older than
//     max(agent.interval × factor, heartbeat_min) — a goroutine that's
//     panicked, deadlocked, or token-blocked stops touching this file.
//  2. per-agent cooldowns; if a cooldown's expiry is more than CooldownStuck
//     away in the future *and* heartbeat is also stale, the LLM cooldown is
//     "permanent" rather than transient.
//  3. queue depth + oldest-issue age for ready-dev / need-review / release-qa;
//     surfaces "all the Devs ignore tasks" or "SA is dead" without needing
//     events from the failing agent itself.
//
// All findings are written to a single sticky issue in the meta repo (one
// issue, body rewritten each tick — Gitea's history shows the alert evolution),
// and pushed to WeCom if the `liveness` notify event is enabled.
//
// stateless: no local persistence beyond the heartbeat/cooldown files Loop
// already manages.
func (a *PMAgent) livenessCheck(ctx context.Context) error {
	if a.Cfg.PM.Liveness.Disabled {
		return nil
	}
	now := time.Now()
	var alerts []livenessAlert

	// --- (1) heartbeats ---
	pmInterval := a.Self.Interval
	if pmInterval == 0 {
		pmInterval = 15 * time.Minute
	}
	floor := a.Cfg.PM.Liveness.HeartbeatMin
	if floor < 2*pmInterval {
		// Always give at least 2 PM tick cycles before flagging a heartbeat;
		// the heartbeat_min config value is honored when it's larger.
		floor = 2 * pmInterval
	}
	factor := a.Cfg.PM.Liveness.HeartbeatFactor
	for _, ag := range a.Cfg.Agents {
		if ag.Name == a.Self.Name {
			continue // skip self — if we're running, our heartbeat is fresh
		}
		threshold := time.Duration(factor) * ag.Interval
		if threshold < floor {
			threshold = floor
		}
		hb := readHeartbeat(a.Cfg.StateDir, ag.Name)
		if hb.IsZero() {
			alerts = append(alerts, livenessAlert{
				Severity: "warn",
				Identity: "no-heartbeat:" + ag.Name,
				Subject:  fmt.Sprintf("agent `%s` 还没有 heartbeat", ag.Name),
				Detail:   "可能从未启动 / 启动失败 / state 目录权限问题。",
			})
			continue
		}
		age := now.Sub(hb)
		if age > threshold {
			alerts = append(alerts, livenessAlert{
				Severity: "alert",
				Identity: "stale-heartbeat:" + ag.Name,
				Subject:  fmt.Sprintf("agent `%s` heartbeat 已 %s 未更新", ag.Name, fmtDur(age)),
				Detail:   fmt.Sprintf("阈值 %s（interval=%s × factor=%d，floor=%s）。可能 panic / 死锁 / token 失效。查 logs/<date>.log 中 `[%s]` 的最后一条。", fmtDur(threshold), ag.Interval, factor, fmtDur(floor), ag.Name),
			})
		}
	}

	// --- (2) cooldowns ---
	cdStuck := a.Cfg.PM.Liveness.CooldownStuck
	for _, ag := range a.Cfg.Agents {
		if ag.Name == a.Self.Name {
			continue
		}
		cd := readCooldown(a.Cfg.StateDir, ag.Name)
		if cd.IsZero() {
			continue
		}
		// "stuck" = cooldown is currently active AND its remaining duration
		// indicates the LLM has been broken for at least cdStuck.
		if cd.After(now) {
			elapsed := now.Sub(cd.Add(-time.Duration(a.Cfg.LLM.CooldownSeconds) * time.Second))
			if elapsed > cdStuck || time.Until(cd) > cdStuck {
				alerts = append(alerts, livenessAlert{
					Severity: "alert",
					Identity: "stuck-cooldown:" + ag.Name,
					Subject:  fmt.Sprintf("agent `%s` cooldown 持续超过 %s", ag.Name, fmtDur(cdStuck)),
					Detail:   fmt.Sprintf("cooldown 直到 %s。LLM 反复失败：检查 prompt schema 不匹配 / claude 无法登录 / 网络。`rm state/cooldown_%s` 强制重试。", cd.Format(time.RFC3339), ag.Name),
				})
			}
		}
	}

	// --- (3) queue depth + age ---
	type queueRule struct {
		label    string
		role     string // for the "who's on duty" message
		maxCount int
		maxAge   time.Duration
	}
	rules := []queueRule{
		{"ready-dev", "Dev", a.Cfg.PM.Liveness.ReadyDevMaxCount, a.Cfg.PM.Liveness.ReadyDevMaxAge},
		{"need-review", "SA", a.Cfg.PM.Liveness.NeedReviewMaxCount, a.Cfg.PM.Liveness.NeedReviewMaxAge},
		{"release-qa", "QA", a.Cfg.PM.Liveness.ReleaseQAMaxCount, a.Cfg.PM.Liveness.ReleaseQAMaxAge},
	}
	for _, repo := range a.ActiveRepos() {
		if a.IsMetaRepo(repo) {
			continue
		}
		for _, r := range rules {
			issues, err := a.Gitea.SearchIssuesByLabel(repo, []string{r.label}, true)
			if err != nil {
				continue
			}
			if r.maxCount > 0 && len(issues) > r.maxCount {
				alerts = append(alerts, livenessAlert{
					Severity: "warn",
					Identity: fmt.Sprintf("queue-deep:%s:%s", r.label, repo),
					Subject:  fmt.Sprintf("`%s` 队列在 %s 堆了 %d 条（>%d）", r.label, repo, len(issues), r.maxCount),
					Detail:   fmt.Sprintf("可能没有 %s agent 在工作。看 logs/ 中相关角色的 tick 是否正常。", r.role),
				})
			}
			oldest := time.Time{}
			for _, is := range issues {
				if oldest.IsZero() || is.UpdatedAt.Before(oldest) {
					oldest = is.UpdatedAt
				}
			}
			if !oldest.IsZero() && r.maxAge > 0 && now.Sub(oldest) > r.maxAge {
				alerts = append(alerts, livenessAlert{
					Severity: "warn",
					Identity: fmt.Sprintf("stale-issue:%s:%s", r.label, repo),
					Subject:  fmt.Sprintf("`%s` 在 %s 最老 issue 已 %s 未动", r.label, repo, fmtDur(now.Sub(oldest))),
					Detail:   fmt.Sprintf("阈值 %s。%s agent 可能没在做事。", fmtDur(r.maxAge), r.role),
				})
			}
		}
	}

	if len(alerts) == 0 {
		// Healthy — clear any prior alert sticky body but don't spam.
		a.clearLivenessSticky(ctx)
		return nil
	}
	return a.publishLiveness(ctx, alerts)
}

// fmtDur prints a Duration with hour/minute granularity (no nanos).
func fmtDur(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 48*time.Hour {
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// publishLiveness writes/updates the liveness sticky issue and notifies WeCom.
//
// Self-loop guard: every Comment fires an issue_comment webhook → wakes PM →
// next tick re-runs livenessCheck → re-publishes → comment → loop. The body
// edit (issues action=edited) is webhook-ignored and safe to do every tick;
// the comment + notify path is gated on alert content actually changing.
// We hash the alert tuple, embed the hash in a marker, and short-circuit
// when the latest snapshot in the sticky already carries the same hash.
func (a *PMAgent) publishLiveness(ctx context.Context, alerts []livenessAlert) error {
	sticky, err := a.findOrCreateLivenessSticky()
	if err != nil {
		return err
	}
	body := a.renderLivenessBody(alerts)
	hash := alertsHash(alerts)
	// Always refresh body (cheap, doesn't loop).
	if err := a.Gitea.EditIssue(a.Cfg.MetaRepo, sticky.Number, gitea.EditIssueReq{Body: &body}); err != nil {
		return err
	}
	// Skip comment + notify if alerts haven't changed since last snapshot.
	cmts, _ := a.Gitea.ListComments(a.Cfg.MetaRepo, sticky.Number)
	needle := "liveness-hash=" + hash
	for _, c := range cmts {
		if strings.Contains(c.Body, needle) {
			return nil // same set already recorded — break the wake loop
		}
	}
	snap := fmt.Sprintf("%s\n\n<!-- liveness-hash=%s -->\n%d 条告警 @ %s\n\n%s",
		gitea.MakeMarker(fmt.Sprintf("liveness-%s", time.Now().Format("20060102T150405")), a.Self.Name),
		hash,
		len(alerts), time.Now().Format("2006-01-02 15:04"),
		body)
	_, _ = a.Gitea.Comment(a.Cfg.MetaRepo, sticky.Number, snap)
	a.notify(ctx, "liveness",
		fmt.Sprintf("teagent liveness：%d 条告警", len(alerts)),
		body+"\n\n"+a.issueLink(a.Cfg.MetaRepo, sticky.Number))
	tlog.Warnf(a.Name(), "liveness: %d alerts (hash=%s) -> %s#%d",
		len(alerts), hash, a.Cfg.MetaRepo, sticky.Number)
	return nil
}

// alertsHash returns a 12-char hex digest of the alert set. Used to skip
// repeat comments + notifications when livenessCheck keeps re-detecting
// the same problems each tick.
//
// Hash inputs are (Severity, Identity) only — *not* Subject/Detail, which
// embed live durations like "2h10m" that tick every minute and would
// otherwise defeat the dedup. Identity is the structural "what" (e.g.
// "stale-issue:need-review:test/sandbox") that stays constant while the
// problem persists; the hash only changes when problems are added or
// resolved.
func alertsHash(alerts []livenessAlert) string {
	h := sha256.New()
	for _, al := range alerts {
		h.Write([]byte(al.Severity))
		h.Write([]byte{0})
		h.Write([]byte(al.Identity))
		h.Write([]byte{1})
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func (a *PMAgent) renderLivenessBody(alerts []livenessAlert) string {
	var b strings.Builder
	b.WriteString("# teagent liveness 告警\n\n_由 PM `")
	b.WriteString(a.Self.Name)
	b.WriteString("` 自动维护。每个 PM tick 重写本 issue body；评论是历史快照。_\n\n")
	for _, al := range alerts {
		fmt.Fprintf(&b, "## [%s] %s\n\n%s\n\n", al.Severity, al.Subject, al.Detail)
	}
	return b.String()
}

func (a *PMAgent) findOrCreateLivenessSticky() (*gitea.Issue, error) {
	const stickyTitle = "[teagent] liveness alert"
	if is, err := a.Gitea.FindOpenIssueByTitle(a.Cfg.MetaRepo, stickyTitle); err == nil && is != nil {
		return is, nil
	}
	// Ensure the dedicated label exists before creating.
	id, ok, _ := a.Gitea.LabelIDByName(a.Cfg.MetaRepo, "liveness-alert")
	if !ok {
		nl, err := a.Gitea.CreateLabel(a.Cfg.MetaRepo, gitea.CreateLabelReq{Name: "liveness-alert", Color: "#b60205", Description: "teagent liveness sticky"})
		if err != nil {
			return nil, err
		}
		id = nl.ID
	}
	managed, _, _ := a.Gitea.LabelIDByName(a.Cfg.MetaRepo, "teagent-managed")
	ids := []int64{id}
	if managed != 0 {
		ids = append(ids, managed)
	}
	return a.Gitea.CreateIssue(a.Cfg.MetaRepo, gitea.CreateIssueReq{
		Title:  stickyTitle,
		Body:   "_(空 — 系统健康。PM 检测到问题时会重写这条 issue 的 body。)_\n",
		Labels: ids,
	})
}

func (a *PMAgent) clearLivenessSticky(ctx context.Context) {
	is, err := a.Gitea.FindOpenIssueByTitle(a.Cfg.MetaRepo, "[teagent] liveness alert")
	if err != nil || is == nil {
		return
	}
	healthy := "_(空 — 系统健康，最近一次检查 " + time.Now().Format("2006-01-02 15:04") + ")_\n"
	if is.Body != healthy {
		_ = a.Gitea.EditIssue(a.Cfg.MetaRepo, is.Number, gitea.EditIssueReq{Body: &healthy})
	}
}

// silence unused imports while keeping the file self-contained
var _ = git.New
