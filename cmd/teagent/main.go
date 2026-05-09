package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"teagent/internal/agent"
	"teagent/internal/config"
	"teagent/internal/gitea"
	tlog "teagent/internal/log"
	"teagent/internal/netcheck"
	"teagent/internal/webhook"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "run":
		runCmd(os.Args[2:])
	case "doctor":
		doctorCmd(os.Args[2:])
	case "seed-meta":
		seedMetaCmd(os.Args[2:])
	case "meta-readme-refresh":
		metaReadmeRefreshCmd(os.Args[2:])
	case "inbox":
		inboxCmd(os.Args[2:])
	case "label":
		labelCmd(os.Args[2:])
	case "notify-test":
		notifyTestCmd(os.Args[2:])
	case "patch-ci":
		patchCICmd(os.Args[2:])
	case "webhook-install":
		webhookInstallCmd(os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `teagent — multi-agent collaboration daemon

Usage:
  teagent run       --config <path> [--once] [--once-role pm|sa|dev|qa]
  teagent doctor    --config <path>
  teagent seed-meta --config <path>                 # populate meta_repo skeleton (idempotent; skips existing files)
  teagent meta-readme-refresh --config <path>       # force-overwrite meta_repo's README.md with the current built-in template
  teagent inbox     --config <path> --title T --body B    # post a test inbox issue
  teagent label     --config <path> --repo R --num N --add LABEL  # add a label
  teagent notify-test --config <path>                               # ping the WeCom webhook
  teagent patch-ci    --config <path> [--repo R] [--branch dev]    # rewrite .gitea/workflows/ci.yml in managed repos to the current built-in skeleton
  teagent webhook-install --config <path> --url URL                # ensure a Gitea webhook on every managed repo posts to URL

`)
}

func runCmd(argv []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("config", "config/teagent.yaml", "config file")
	once := fs.Bool("once", false, "run a single tick for each agent and exit")
	onceRole := fs.String("once-role", "", "with --once: only this role")
	_ = fs.Parse(argv)

	cfg, err := config.Load(*cfgPath)
	must(err)
	must(tlog.Init(cfg.LogsDir))
	must(os.MkdirAll(cfg.StateDir, 0o755))
	must(os.MkdirAll(cfg.ReposDir, 0o755))

	if !*once {
		if err := acquireLock(filepath.Join(cfg.StateDir, "run.lock")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	mgr, err := agent.NewManager(cfg)
	must(err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr.BootstrapRefresh(ctx)

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		s := <-sigs
		tlog.Infof("main", "received %s, shutting down", s)
		cancel()
	}()

	tlog.Infof("main", "teagent starting (%d agents, %d repos)", len(cfg.Agents), len(cfg.ManagedRepos))
	if *once {
		mgr.RunOnce(ctx, *onceRole)
		return
	}

	// Network health probe — agents skip ticks (no LLM exec, no cooldown
	// burn) when this host can't reach the LLM upstream. claude.ai is the
	// public face of the same network path used by api.anthropic.com.
	netProbe := netcheck.New("https://claude.ai", time.Minute, 10*time.Second)
	go netProbe.Run(ctx)
	mgr.SetNetOK(netProbe.OK)

	if cfg.Webhook.Enabled {
		secret := os.Getenv(cfg.Webhook.SecretEnv)
		if secret == "" {
			tlog.Errorf("main", "webhook enabled but env %s is empty — refusing to start naked HTTP listener", cfg.Webhook.SecretEnv)
			os.Exit(1)
		}
		srv := webhook.New(mgr, cfg.Webhook.Listen, cfg.Webhook.Path, secret, cfg.MetaRepo).
			WithStatus(
				newStatusDeps(mgr, cfg),
				webhook.StatusConfig{StateDir: cfg.StateDir, LogDir: cfg.LogsDir, MetaRepo: cfg.MetaRepo},
			)
		go func() {
			if err := srv.Run(ctx); err != nil && !webhook.IsServerClosed(err) {
				tlog.Errorf("webhook", "server: %v", err)
			}
		}()
	}

	mgr.Run(ctx)
}

// statusDeps adapts *agent.Manager to webhook.StatusDeps. Manager hands
// out Agent interfaces (Name/Role only); intervals + LLM choice live in
// the config, so we look them up by name here.
type statusDeps struct {
	mgr *agent.Manager
	cfg *config.Config
}

func newStatusDeps(mgr *agent.Manager, cfg *config.Config) *statusDeps {
	return &statusDeps{mgr: mgr, cfg: cfg}
}

func (s *statusDeps) WakeRole(role string) { s.mgr.WakeRole(role) }
func (s *statusDeps) ActiveRepos() []string { return s.mgr.ActiveRepos() }
func (s *statusDeps) Agents() []webhook.AgentInfo {
	cfgByName := map[string]*config.Agent{}
	for i := range s.cfg.Agents {
		cfgByName[s.cfg.Agents[i].Name] = &s.cfg.Agents[i]
	}
	out := make([]webhook.AgentInfo, 0, len(s.mgr.Agents()))
	for _, a := range s.mgr.Agents() {
		info := webhook.AgentInfo{Name: a.Name(), Role: a.Role()}
		if c, ok := cfgByName[a.Name()]; ok {
			info.Interval = c.Interval
			info.LLM = c.LLM
		}
		out = append(out, info)
	}
	return out
}

func doctorCmd(argv []string) {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	cfgPath := fs.String("config", "config/teagent.yaml", "config file")
	_ = fs.Parse(argv)

	cfg, err := config.Load(*cfgPath)
	must(err)
	_ = tlog.Init(cfg.LogsDir)

	fmt.Printf("Project root: %s\n", cfg.Root)
	fmt.Printf("Gitea URL:    %s\n", cfg.Gitea.URL)
	fmt.Printf("Meta repo:    %s\n\n", cfg.MetaRepo)

	for _, bin := range []string{cfg.LLM.ClaudeBin, cfg.LLM.GeminiBin, "git", "rainier"} {
		if p, err := exec.LookPath(bin); err == nil {
			fmt.Printf("  %-10s ✓ %s\n", bin, p)
		} else {
			fmt.Printf("  %-10s ✗ not found\n", bin)
		}
	}
	fmt.Println()
	for i := range cfg.Agents {
		a := &cfg.Agents[i]
		fmt.Printf("Agent %s (role=%s, llm=%s, interval=%s)\n", a.Name, a.Role, a.LLM, a.Interval)
		// SSH key check first — independent of token availability so missing
		// tokens don't hide a missing key (and key generation works even
		// before tokens are issued).
		if a.Role == "dev" {
			if a.GitSSHKey == "" {
				fmt.Printf("  ssh_key: (none configured — set git_ssh_key in yaml)\n")
			} else if _, err := os.Stat(a.GitSSHKey); err != nil {
				if pub, err := ensureSSHKey(a.GitSSHKey, "teagent "+a.Name); err != nil {
					fmt.Printf("  ssh_key: ✗ %s — %v\n", a.GitSSHKey, err)
				} else {
					fmt.Printf("  ssh_key: ✚ generated %s\n", a.GitSSHKey)
					fmt.Printf("    paste this pubkey into Gitea (Settings → SSH Keys for %s):\n      %s\n", a.GiteaUser, pub)
				}
			} else {
				fmt.Printf("  ssh_key: ✓ %s\n", a.GitSSHKey)
			}
		}
		token, err := a.Token()
		if err != nil {
			fmt.Printf("  token: ✗ %v\n", err)
			continue
		}
		gc := gitea.New(cfg.Gitea.URL, a.GiteaUser, token)
		u, err := gc.Whoami()
		if err != nil {
			fmt.Printf("  whoami: ✗ %v\n", err)
			continue
		}
		fmt.Printf("  whoami: ✓ %s (id=%d)\n", u.Login, u.ID)
	}

	// Manager-level checks (memory + active repos).
	mgr, err := agent.NewManager(cfg)
	if err != nil {
		fmt.Printf("\nmanager: ✗ %v\n", err)
		return
	}
	ctx := context.Background()
	mgr.BootstrapRefresh(ctx)
	fmt.Println()
	fmt.Printf("Active repos: %v\n", mgr.ActiveRepos())
	fmt.Println("Memory:")
	for name, n := range mgr.Memory().Sizes() {
		fmt.Printf("  %-12s %d bytes\n", name, n)
	}
	fmt.Println()
	fmt.Println("Heartbeats:")
	for _, ag := range cfg.Agents {
		hbPath := filepath.Join(cfg.StateDir, "heartbeat_"+ag.Name)
		if st, err := os.Stat(hbPath); err == nil {
			fmt.Printf("  %-12s %s ago\n", ag.Name, time.Since(st.ModTime()).Truncate(time.Second))
		} else {
			fmt.Printf("  %-12s (no heartbeat yet)\n", ag.Name)
		}
		cdPath := filepath.Join(cfg.StateDir, "cooldown_"+ag.Name)
		if st, err := os.Stat(cdPath); err == nil {
			fmt.Printf("  %-12s   cooldown file: %s old\n", "", time.Since(st.ModTime()).Truncate(time.Second))
		}
	}
	fmt.Println()
	n := mgr.Notify()
	fmt.Printf("Notifier: %s (enabled=%v)\n", n.Name(), n.Enabled())
	if cfg.Notify.Type != "" {
		fmt.Printf("  events: %v\n", cfg.Notify.Events)
		fmt.Printf("  webhook env: %s\n", cfg.Notify.WecomURLEnv)
	}
}

// seedMetaCmd populates the meta repo with skeleton files using the PM token.
// Idempotent: existing files are left alone.
func seedMetaCmd(argv []string) {
	fs := flag.NewFlagSet("seed-meta", flag.ExitOnError)
	cfgPath := fs.String("config", "config/teagent.yaml", "config file")
	_ = fs.Parse(argv)

	cfg, err := config.Load(*cfgPath)
	must(err)
	_ = tlog.Init(cfg.LogsDir)

	var pm *config.Agent
	for i := range cfg.Agents {
		if cfg.Agents[i].Role == "pm" {
			pm = &cfg.Agents[i]
			break
		}
	}
	if pm == nil {
		fmt.Fprintln(os.Stderr, "no PM agent in config")
		os.Exit(1)
	}
	tok, err := pm.Token()
	must(err)
	gc := gitea.New(cfg.Gitea.URL, pm.GiteaUser, tok)
	if u, err := gc.Whoami(); err != nil {
		fmt.Fprintf(os.Stderr, "PM whoami failed: %v\n", err)
		os.Exit(1)
	} else {
		fmt.Printf("PM user: %s\n", u.Login)
	}

	// Build the desired skeleton, preserve declaration order so the printed
	// log reads top-down (managed-repos.yaml → README.md → agents → roles).
	type seedFile struct {
		path    string
		content []byte
	}
	var files []seedFile
	files = append(files,
		seedFile{"managed-repos.yaml", []byte("repos: []\n")},
		seedFile{"README.md", []byte(metaRepoReadme(cfg.MetaRepo))},
	)
	for _, a := range cfg.Agents {
		files = append(files, seedFile{
			"agents/" + a.Name + ".md",
			[]byte("# memory for agent " + a.Name + "\n\n_(empty — PM will append lessons after escalations)_\n"),
		})
	}
	roles := map[string]bool{}
	var roleOrder []string
	for _, a := range cfg.Agents {
		if !roles[a.Role] {
			roles[a.Role] = true
			roleOrder = append(roleOrder, a.Role)
		}
	}
	for _, r := range roleOrder {
		files = append(files, seedFile{
			"roles/" + r + ".md",
			[]byte("# role " + r + " guidelines\n\n_(empty)_\n"),
		})
	}

	// Filter out files that already exist — seed must be idempotent.
	var ops []gitea.FileOp
	for _, f := range files {
		if meta, _ := gc.GetFileMeta(cfg.MetaRepo, "", f.path); meta != nil {
			fmt.Printf("  %-40s exists, skip\n", f.path)
			continue
		}
		ops = append(ops, gitea.NewFileOp(f.path, f.content))
		fmt.Printf("  %-40s queued\n", f.path)
	}
	if len(ops) == 0 {
		fmt.Println("nothing to seed.")
		return
	}
	// One batched commit — was N PutFile calls / N commits before.
	if err := gc.PutFiles(cfg.MetaRepo, "", "chore: seed teagent meta", ops); err != nil {
		fmt.Fprintf(os.Stderr, "✗ batch seed failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("done — %d file(s) in one commit.\n", len(ops))
}

// metaReadmeRefreshCmd force-overwrites the meta repo's README.md with the
// current built-in metaRepoReadme() output. Use after upgrading teagent so
// existing meta repos pick up state-machine / role-doc updates that
// `seed-meta` would otherwise skip (it's idempotent and won't overwrite).
//
// Only README.md is touched — agents/*.md memory and managed-repos.yaml are
// always left alone.
func metaReadmeRefreshCmd(argv []string) {
	fs := flag.NewFlagSet("meta-readme-refresh", flag.ExitOnError)
	cfgPath := fs.String("config", "config/teagent.yaml", "config file")
	_ = fs.Parse(argv)

	cfg, err := config.Load(*cfgPath)
	must(err)
	_ = tlog.Init(cfg.LogsDir)

	var pm *config.Agent
	for i := range cfg.Agents {
		if cfg.Agents[i].Role == "pm" {
			pm = &cfg.Agents[i]
			break
		}
	}
	if pm == nil {
		fmt.Fprintln(os.Stderr, "no PM agent in config")
		os.Exit(1)
	}
	tok, err := pm.Token()
	must(err)
	gc := gitea.New(cfg.Gitea.URL, pm.GiteaUser, tok)
	if _, err := gc.Whoami(); err != nil {
		fmt.Fprintf(os.Stderr, "PM whoami failed: %v\n", err)
		os.Exit(1)
	}

	want := []byte(metaRepoReadme(cfg.MetaRepo))
	cur, _ := gc.GetRawFile(cfg.MetaRepo, "", "README.md")
	if string(cur) == string(want) {
		fmt.Println("README.md already current — nothing to do.")
		return
	}
	msg := "docs(meta): refresh README from teagent built-in template"
	// PutFile (singular) handles create-vs-update transparently by fetching
	// the current sha; PutFiles' batch API requires us to pre-pick "create"
	// or "update" and 422s if the wrong one is used.
	if err := gc.PutFile(cfg.MetaRepo, "", "README.md", msg, want); err != nil {
		fmt.Fprintf(os.Stderr, "✗ refresh failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("✓ %s/README.md updated (%d bytes)\n", cfg.MetaRepo, len(want))
}

// inboxCmd posts a synthetic inbox issue (used by smoke.sh).
func inboxCmd(argv []string) {
	fs := flag.NewFlagSet("inbox", flag.ExitOnError)
	cfgPath := fs.String("config", "config/teagent.yaml", "config file")
	title := fs.String("title", "", "issue title")
	body := fs.String("body", "", "issue body")
	_ = fs.Parse(argv)
	if *title == "" || *body == "" {
		fmt.Fprintln(os.Stderr, "--title and --body required")
		os.Exit(2)
	}
	cfg, err := config.Load(*cfgPath)
	must(err)
	var pm *config.Agent
	for i := range cfg.Agents {
		if cfg.Agents[i].Role == "pm" {
			pm = &cfg.Agents[i]
			break
		}
	}
	tok, err := pm.Token()
	must(err)
	gc := gitea.New(cfg.Gitea.URL, pm.GiteaUser, tok)
	is, err := gc.CreateIssue(cfg.MetaRepo, gitea.CreateIssueReq{Title: *title, Body: *body})
	must(err)
	fmt.Printf("inbox issue: %s#%d (%s)\n", cfg.MetaRepo, is.Number, is.HTMLURL)
}

// labelCmd adds (or replaces single label) on an issue.
func labelCmd(argv []string) {
	fs := flag.NewFlagSet("label", flag.ExitOnError)
	cfgPath := fs.String("config", "config/teagent.yaml", "config file")
	repo := fs.String("repo", "", "owner/name")
	num := fs.Int64("num", 0, "issue number")
	add := fs.String("add", "", "label name to add (created if missing)")
	_ = fs.Parse(argv)
	if *repo == "" || *num == 0 || *add == "" {
		fmt.Fprintln(os.Stderr, "--repo, --num, --add required")
		os.Exit(2)
	}
	cfg, err := config.Load(*cfgPath)
	must(err)
	var pm *config.Agent
	for i := range cfg.Agents {
		if cfg.Agents[i].Role == "pm" {
			pm = &cfg.Agents[i]
			break
		}
	}
	tok, err := pm.Token()
	must(err)
	gc := gitea.New(cfg.Gitea.URL, pm.GiteaUser, tok)
	id, ok, err := gc.LabelIDByName(*repo, *add)
	must(err)
	if !ok {
		nl, err := gc.CreateLabel(*repo, gitea.CreateLabelReq{Name: *add, Color: "#cccccc"})
		must(err)
		id = nl.ID
	}
	must(gc.AddLabels(*repo, *num, []int64{id}))
	fmt.Printf("added label %s to %s#%d\n", *add, *repo, *num)
}

// notifyTestCmd sends a test message via the configured notifier.
func notifyTestCmd(argv []string) {
	fs := flag.NewFlagSet("notify-test", flag.ExitOnError)
	cfgPath := fs.String("config", "config/teagent.yaml", "config file")
	_ = fs.Parse(argv)
	cfg, err := config.Load(*cfgPath)
	must(err)
	mgr, err := agent.NewManager(cfg)
	must(err)
	n := mgr.Notify()
	fmt.Printf("notifier: %s (enabled=%v)\n", n.Name(), n.Enabled())
	if !n.Enabled() {
		fmt.Println("nothing to do — notifier is disabled.")
		return
	}
	body := fmt.Sprintf("teagent notify-test 来自 `%s`，时间 %s。如果你看到这条说明通道是通的。",
		cfg.MetaRepo, time.Now().Format("2006-01-02 15:04:05"))
	if err := n.Send(context.Background(), "teagent 通知通道自检", body); err != nil {
		fmt.Fprintf(os.Stderr, "send: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("✓ sent")
}

// patchCICmd rewrites .gitea/workflows/ci.yml in every managed repo to the
// in-binary skeleton (agent.CISkeleton). One-shot maintenance helper for when
// the skeleton itself changes (e.g. checkout-action subpath fix).
//
//   teagent patch-ci --config <path>                  # all managed repos, dev branch
//   teagent patch-ci --config <path> --repo owner/x   # a single repo
//   teagent patch-ci --config <path> --branch main    # different branch
func patchCICmd(argv []string) {
	fs := flag.NewFlagSet("patch-ci", flag.ExitOnError)
	cfgPath := fs.String("config", "config/teagent.yaml", "config file")
	onlyRepo := fs.String("repo", "", "limit to one repo (owner/name); default = every managed repo")
	branch := fs.String("branch", "dev", "branch to write the file on")
	_ = fs.Parse(argv)

	cfg, err := config.Load(*cfgPath)
	must(err)

	var pm *config.Agent
	for i := range cfg.Agents {
		if cfg.Agents[i].Role == "pm" {
			pm = &cfg.Agents[i]
			break
		}
	}
	if pm == nil {
		fmt.Fprintln(os.Stderr, "no PM agent in config — patch-ci needs PM token to write to managed repos")
		os.Exit(2)
	}
	tok, err := pm.Token()
	must(err)
	gc := gitea.New(cfg.Gitea.URL, pm.GiteaUser, tok)

	// Determine target repos.
	var targets []string
	if *onlyRepo != "" {
		targets = []string{*onlyRepo}
	} else {
		// Read managed-repos.yaml from meta repo (same path PM uses).
		raw, err := gc.GetRawFile(cfg.MetaRepo, "", "managed-repos.yaml")
		must(err)
		if raw == nil {
			fmt.Fprintln(os.Stderr, "managed-repos.yaml missing in meta repo — nothing to patch")
			return
		}
		// Lightweight parse: lines starting with "- " are repo slugs.
		for _, line := range strings.Split(string(raw), "\n") {
			t := strings.TrimSpace(line)
			if !strings.HasPrefix(t, "- ") {
				continue
			}
			t = strings.TrimSpace(strings.TrimPrefix(t, "- "))
			t = strings.Trim(t, "\"'")
			if t == "" || t == cfg.MetaRepo {
				continue
			}
			targets = append(targets, t)
		}
	}
	if len(targets) == 0 {
		fmt.Println("no target repos.")
		return
	}

	body := []byte(agent.CISkeleton)
	for _, repo := range targets {
		err := gc.PutFile(repo, *branch, ".gitea/workflows/ci.yml",
			"ci: refresh teagent skeleton workflow", body)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  ✗ %s: %v\n", repo, err)
			continue
		}
		fmt.Printf("  ✓ %s @ %s\n", repo, *branch)
	}
}

// webhookInstallCmd ensures every managed repo has a Gitea webhook pointing at
// teagent. Uses the PM token (org-write). Idempotent: existing hooks matching
// the URL are patched in place if events/secret/content-type drifted.
func webhookInstallCmd(argv []string) {
	fs := flag.NewFlagSet("webhook-install", flag.ExitOnError)
	cfgPath := fs.String("config", "config/teagent.yaml", "config file")
	hookURL := fs.String("url", "", "public URL teagent receives webhooks at, e.g. https://host/gitea/webhook")
	_ = fs.Parse(argv)
	if *hookURL == "" {
		fmt.Fprintln(os.Stderr, "--url required (the externally reachable URL of the teagent webhook listener)")
		os.Exit(2)
	}
	cfg, err := config.Load(*cfgPath)
	must(err)
	if !cfg.Webhook.Enabled {
		fmt.Fprintln(os.Stderr, "warning: webhook.enabled is false in config — installing hooks anyway, but agents won't receive them until you flip it on")
	}
	if cfg.Webhook.SecretEnv == "" {
		fmt.Fprintln(os.Stderr, "webhook.secret_env not set in config — webhook secret is required")
		os.Exit(2)
	}
	secret := os.Getenv(cfg.Webhook.SecretEnv)
	if secret == "" {
		fmt.Fprintf(os.Stderr, "env %s is empty\n", cfg.Webhook.SecretEnv)
		os.Exit(2)
	}

	var pm *config.Agent
	for i := range cfg.Agents {
		if cfg.Agents[i].Role == "pm" {
			pm = &cfg.Agents[i]
			break
		}
	}
	if pm == nil {
		fmt.Fprintln(os.Stderr, "no PM agent configured")
		os.Exit(1)
	}
	tok, err := pm.Token()
	must(err)
	gc := gitea.New(cfg.Gitea.URL, pm.GiteaUser, tok)

	// Merge static managed_repos with dynamic managed-repos.yaml in the meta
	// repo, so we cover sandbox / PM-created repos too. This mirrors what
	// Manager.RefreshActiveRepos does at daemon start.
	targets := append([]string{}, cfg.ManagedRepos...)
	if raw, err := gc.GetRawFile(cfg.MetaRepo, "", "managed-repos.yaml"); err == nil && len(raw) > 0 {
		var doc struct {
			Repos []string `yaml:"repos"`
		}
		if err := yaml.Unmarshal(raw, &doc); err == nil {
			for _, r := range doc.Repos {
				r = strings.TrimSpace(r)
				if r == "" || !strings.Contains(r, "/") {
					continue
				}
				if !containsStr(targets, r) {
					targets = append(targets, r)
				}
			}
		} else {
			fmt.Fprintf(os.Stderr, "warning: parse managed-repos.yaml: %v\n", err)
		}
	}

	events := gitea.DefaultWebhookEvents
	for _, repo := range targets {
		if err := gc.EnsureRepoWebhook(repo, *hookURL, secret, events); err != nil {
			fmt.Fprintf(os.Stderr, "  ✗ %s: %v\n", repo, err)
			continue
		}
		fmt.Printf("  ✓ %s\n", repo)
	}
}

func containsStr(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

func acquireLock(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("another teagent is running (lock %s held): %w", path, err)
	}
	// keep f referenced for process lifetime
	go func() { <-make(chan struct{}); _ = f.Close() }()
	return nil
}

func expandUser(p string) string {
	if len(p) > 1 && p[0] == '~' {
		if h, err := os.UserHomeDir(); err == nil {
			return h + p[1:]
		}
	}
	return p
}

// ensureSSHKey creates an ed25519 keypair at path (and path.pub) if missing,
// then returns the trimmed public key body for pasting into Gitea.
func ensureSSHKey(path, comment string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if _, err := os.Stat(path); err == nil {
		// already exists — just return the pub
		b, err := os.ReadFile(path + ".pub")
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	cmd := exec.Command("ssh-keygen", "-t", "ed25519", "-f", path, "-N", "", "-C", comment)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("ssh-keygen: %v: %s", err, strings.TrimSpace(string(out)))
	}
	b, err := os.ReadFile(path + ".pub")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

// metaRepoReadme is the seeded README.md for the meta repo. Acts as the
// landing page for users who walk into this repo cold — explains the agent
// framework, how to file an inbox issue, and where to look next. Kept inline
// rather than embed/loaded from disk because `teagent seed` is the only call
// site and we don't want a runtime FS dependency for bootstrap.
func metaRepoReadme(metaRepo string) string {
	return `# ` + metaRepo + ` — teagent meta repo

这个仓库是 **teagent**（一个本地多 agent 工程协作框架）的"控制台"。所有 agent 的记忆、托管仓清单、跨仓共享的测试环境都落在这里；**用户和 teagent 打交道的入口也在这里——给本仓提 issue 就行**。

---

## 1. 一分钟认知

teagent 是一组各司其职的 agent，靠 **Gitea issue/PR 的 label 状态机**协作，没有进程内 channel：

| 角色 | 干什么 |
|---|---|
| **PM**  | 看 inbox、补字段路由 epic 给 SA（建仓需用户加 ` + "`confirm`" + ` label）、跟踪进度、自动 merge approved PR、epic 全部 sub-issue 关闭后建 ` + "`release-qa`" + `、release-qa 通过后切 release |
| **SA**  | 把 ` + "`need-analysis`" + ` epic **先写 DESIGN.md 到 dev 分支**，发 summary 评论加 ` + "`need-human`" + ` 等用户加 ` + "`confirm`" + ` label 放行，然后再切子任务（` + "`ready-dev`" + `）；评审 ` + "`need-review`" + ` PR；PR 合并后把 sub-issue 直接 ` + "`done`" + ` + 关单 |
| **Dev** | 认领 ` + "`ready-dev`" + ` issue，写代码 → PR；按 SA 反馈 rework |
| **QA**  | 跑 ` + "`release-qa`" + ` 批量验证（对 dev 分支跑全量 qa-plan）；通过 → ` + "`release-qa-passed`" + `；失败 → 开 ` + "`kind/bug`" + ` + ` + "`need-analysis`" + ` 子任务交回 SA |

> 🆕 **DESIGN.md 人工确认 gate**：SA 在切子任务**之前**会把 DESIGN.md 写到目标仓 dev 分支，并在 epic 上贴一条 summary 评论 + 加 ` + "`need-human`" + ` 等你 review。你可以反复在 epic 评论里追加调整意见（"接口路径改成 X / 加一个 Y 段"），SA 自动重写 DESIGN.md 直到你给 epic **加 ` + "`confirm`" + ` label** 才进入切分阶段。这是为了避免 SA 凭空跑偏后再用 N 个子任务的代价回滚。
>
> 🆕 **统一 ` + "`confirm`" + ` label**：原来的 ` + "`pm-confirm`" + ` 已经合并成单一 ` + "`confirm`" + `——PM 建仓确认、SA 切分前确认都用这一个 label，意图一致：用户复核之后明确放行。

事件由 Gitea webhook 实时唤醒；丢 webhook 也只是慢一点（每个 agent 都有 5–30 分钟兜底 tick）。任何角色挂了重启都能从 label 续上，因此**信号源单一、自然幂等**。

---

## 2. 状态机全景图

` + "```mermaid" + `
flowchart TB
    USER([👤 user]):::user --> INBOX[inbox issue<br/>in meta repo]:::inbox
    INBOX --> PM1{PM triage}:::pm
    PM1 -->|需求清晰| EPIC[epic<br/>need-analysis<br/>in target repo]:::epic
    PM1 -->|缺信息| ASK[inbox-needs-info<br/>反问 user]:::wait
    ASK --> USER

    EPIC --> SADESIGN{SA writes<br/>DESIGN.md → dev}:::sa
    SADESIGN --> CONFIRM["epic + need-human<br/>等用户加 confirm"]:::wait
    CONFIRM --> USER2([👤 user]):::user
    USER2 -->|追加调整评论| SADESIGN
    USER2 -->|加 confirm label| SA1{SA split}:::sa
    SA1 --> SUBS["sub-issues<br/>ready-dev / blocked"]:::sub

    SUBS --> DEV{Dev claim}:::dev
    DEV -->|in-dev| PR[PR<br/>need-review]:::pr
    PR --> SA2{SA review}:::sa
    SA2 -->|review-failed| DEV
    SA2 -->|approve| MERGE[PM auto-merge]:::pm
    MERGE --> DONE[sub-issue<br/>done + closed]:::done

    DONE -.->|epic 全部 sub-issue 关闭| RQA{PM ensures<br/>release-qa}:::pm
    RQA --> QA[QA runs aggregate<br/>qa-plan vs dev]:::qa

    QA -->|pass| PASSED[release-qa-passed]:::pass
    PASSED --> CUT[PM cutRelease<br/>dev→main + tag]:::release

    QA -->|fail| BUG["QA files kind/bug<br/>+ need-analysis<br/>(Split from #epic)"]:::bug
    BUG --> SA1

    classDef user   fill:#fff,stroke:#333,stroke-width:2px
    classDef inbox  fill:#fef3c7,stroke:#92400e
    classDef epic   fill:#ddd6fe,stroke:#5b21b6
    classDef sub    fill:#dbeafe,stroke:#1d4ed8
    classDef pr     fill:#fef9c3,stroke:#854d0e
    classDef done   fill:#dcfce7,stroke:#166534
    classDef pass   fill:#bbf7d0,stroke:#15803d
    classDef release fill:#a7f3d0,stroke:#047857,stroke-width:2px
    classDef bug    fill:#fecaca,stroke:#991b1b
    classDef wait   fill:#f3f4f6,stroke:#6b7280
    classDef pm     fill:#bfdbfe,stroke:#1e40af
    classDef sa     fill:#e9d5ff,stroke:#6b21a8
    classDef dev    fill:#bbf7d0,stroke:#15803d
    classDef qa     fill:#fed7aa,stroke:#9a3412
` + "```" + `

如果 Gitea 不渲染 mermaid，看下面的纯文本版（信息一致）：

` + "```" + `
                       USER files inbox issue (meta repo)
                                     │
                                     ▼
                          ┌────────────────────┐
                          │  PM triage         │
                          │  (route / askinfo) │
                          └─────────┬──────────┘
                                    │ 路由到 target repo
                                    ▼
                       epic.label = need-analysis
                                    │
                                    ▼
                       ┌─────────────────────────┐
                       │ SA writes DESIGN.md     │
                       │ to dev branch + posts   │
                       │ summary + need-human    │
                       └────────────┬────────────┘
                                    │
                            ┌───────┴────────┐
                            │                │
                  user 评论调整意见   user 加 confirm label
                            │                │
                            └───┐    ┌───────┘
                                ▼    ▼
                              ┌──────────┐
                              │ SA split │
                              └────┬─────┘
                                   ▼
              sub-issues:  ready-dev / blocked
                                   │
                ┌──────────────────┼──────────────────┐
                │                  │                  │
                ▼                  ▼                  ▼
          Dev claim ─► in-dev ─► PR (need-review) ─► SA review
                                                        │
                                          ┌─────────────┴─────────────┐
                                          │                           │
                                  review-failed                   approve
                                  (Dev rework)                       │
                                                                     ▼
                                                        PM auto-merge → SA promotes
                                                                     │
                                                                     ▼
                                                        sub-issue done + state=closed

         ┄┄┄┄┄┄┄┄┄┄┄ epic 全部 sub-issue 都 closed ┄┄┄┄┄┄┄┄┄┄┄

                          PM 在 target repo 建 release-qa issue
                                     │
                                     ▼
                         QA 拉 dev 分支，跑全量 qa-plan
                                     │
                          ┌──────────┴──────────┐
                          ▼                     ▼
                       PASS                   FAIL
                        │                       │
                        ▼                       ▼
              release-qa-passed       QA 开 kind/bug + need-analysis
                        │             (Split from #epic) → 回到 SA split
                        ▼
                  PM cutRelease
                  (dev → main + tag + Gitea release)
` + "```" + `

label 名 → 谁会被唤醒（webhook 路由表）：

| label | 谁接 |
|---|---|
| ` + "`need-analysis`" + ` / ` + "`kind/bug`" + ` / ` + "`need-redesign`" + ` / ` + "`need-review`" + ` | SA |
| ` + "`ready-dev`" + ` | Dev |
| ` + "`release-qa`" + ` / ` + "`qa-env-setup`" + ` | QA |
| ` + "`release-qa-passed`" + ` / ` + "`release-qa-failed`" + ` / ` + "`env-ready`" + ` / ` + "`need-human`" + ` / ` + "`kind/readme`" + ` | PM |
| ` + "`confirm`" + ` | PM + SA（统一的人工确认放行信号） |

---

## 2. 目录结构

` + "```" + `
.
├── README.md              ← 你正在看
├── managed-repos.yaml     ← teagent 当前托管的工程仓清单（PM 会动态维护）
├── agents/<name>.md       ← 每个 agent 的长期记忆（PM 会在 escalation 后追加）
├── roles/<role>.md        ← 角色级守则（人工可编辑，所有同角色 agent 共享）
└── envs/<env-name>/       ← 跨仓共享的 docker 测试环境
    ├── Dockerfile         ← QA 在 Test=docker 时构建的镜像
    ├── run.sh             ← 容器内执行测试脚本的入口
    └── README.md          ← 这个 env 适用什么场景、装了什么工具链
` + "```" + `

---

## 3. 用户怎么用 teagent —— inbox cookbook

### 3.1 提一条新需求

来本仓 **New Issue**，body 用以下骨架：

` + "```" + `
Repo: <owner/name>           # 目标工程仓；不写 PM 会问你
Branch: main                 # 基线分支
Test: local-gpu              # local-gpu | rainier | docker | external | none
Devices:                     # Test=rainier 时**偏好/过滤条件**，可留空（运行时挑空闲设备），
                             # 或写集群偏好如 "C5"（只在 C5 集群挑，例：要测 NPU）。
                             # **禁止**写具体设备名 "C1A"——rainier 是共享池，写死会被别的项目抢导致 fail
EnvSpec: aosp-build          # Test=docker 必填，对应 envs/<name>/
Acceptance:
  - 一条**可观察**的验收点（"按 X 命令能输出 Y"）
  - 又一条
---
<自由正文：集成思路、关键文件、SDK 调用、注意事项>
` + "```" + `

PM 会在 30 分钟内（或被 webhook 立刻唤醒）读到，缺字段会反问，然后转给 SA。SA 会**先写 DESIGN.md** 让你 review，加 ` + "`confirm`" + ` label 后才切子任务（见下面 §3.5）。

### 3.2 工程仓还不存在？

直接在 inbox 里写明 ` + "`Repo: AI/foo`" + `，**Repo 不存在 PM 会自己创建**（包括初始 README、CI 骨架、必要的 label）——但是 PM 不会立刻动手：会先在 inbox issue 上贴一条 "我打算建仓 ` + "`AI/foo`" + ` ..."的提案评论 + ` + "`inbox-needs-info`" + ` label，等你**给 inbox issue 加 ` + "`confirm`" + ` label** 才真正建仓。这是 ` + "`confirm`" + ` 的 PM 用法（跟下面 §3.5 SA 的 ` + "`confirm`" + ` 是同一个 label，不冲突）。

### 3.3 跟进进度

- **本仓**会有一条置顶的 ` + "`pm-status`" + ` issue，PM 每个 tick 刷新所有进行中任务的状态。
- 想直接看：去**对应工程仓**翻 issue 列表，按 label 过滤即可。
- 想插手：在任意 issue 评论 ` + "`@pm`" + `（或人工改 label）会立刻唤醒对应 agent。

### 3.4 想介入怎么办

- **改方向**：在 epic issue 评论说明，PM/SA 下次 tick 会读到。
- **接管某个 PR**：自己 push 到 PR 分支，` + "`--force-with-lease`" + ` 会让 Dev 那边的下一次 push 失败并优雅放弃。
- **拒绝 SA 的 DESIGN**：DESIGN.md 已经在 dev 分支上，直接在 epic 评论里追加意见（"接口路径改成 X / 加一个 Y 段 / Z 字段不要"），SA 下次 tick 会重写。**不要**急着加 ` + "`confirm`" + ` label——加了之后 SA 就开始切子任务，再返工就贵了。
- **完全停掉一条任务**：把 issue ` + "`state=closed`" + ` 即可，所有 agent 都尊重 closed 状态。

### 3.5 DESIGN.md 人工确认 gate（重要）

SA 接到 ` + "`need-analysis`" + ` epic 后**不会**立刻切子任务，而是：

1. SA 把 DESIGN.md 写到目标仓 ` + "`dev`" + ` 分支（含模块接口签名、UI 控件 id / 颜色 / 文案、非功能性约束）。
2. 在 epic 上贴一条 ` + "`<!-- ai-pr-bot v1 sha=design-summary-N ... -->`" + ` marker 评论，列本轮改了哪些段落、采纳了哪些用户意见。
3. 给 epic 加 ` + "`need-human`" + ` label，然后**停下等你**。

你的两条选择：

- ✅ **认可这版 DESIGN**：去 epic 工单**加 ` + "`confirm`" + ` label**。下次 SA tick 会切子任务并关 epic，进入开发。
- 💬 **想调整**：直接在 epic 评论里写新的需求/约束。SA 看到 marker 之后有新评论会自动重写 DESIGN.md（可以反复多轮）。**不要**手动改 dev 分支的 DESIGN.md——SA 会全文覆盖。

为什么有这个 gate：早期版本 SA 一拿到需求就切 N 个子任务，需求理解偏一点点 → N 个 PR 都白做 → 回滚成本巨大。把"读 DESIGN 一致性"这一步前置到切分前，绝大多数跑偏在这里就能挡住。

### 3.6 release-qa 卡死了怎么办

PM 在所有 sub-issue 都 done 后会自动开 ` + "`release-qa`" + ` 让 QA 跑批量验证。失败 → QA 开 BUG 子任务 → SA 接 → Dev 修 → PM 再开下一轮 release-qa（cycle++）。**每个 epic 默认最多自动跑 5 轮**（` + "`pm.max_release_qa_cycles`" + `），超出后 PM 会：

- 给 epic 加 ` + "`need-human`" + ` 并 reopen
- 在 epic 上贴一条 cap-hit 评论，列出最新失败的 release-qa 链接
- 停下来等你

人工通道（按场景选一条）：

- 你看了 dev 分支觉得过了：去**最新那条 release-qa issue** 加 ` + "`release-qa-passed`" + ` label。PM 下个 tick 直接 cutRelease 出 tag，meta repo 的 inbox issue 自动 close。
- 你想再让 teagent 跑几轮：去 epic 摘掉 ` + "`need-human`" + ` label。PM 下个 tick 会**自动重置 cap 计数**——贴一条 cycle-reset marker，下一轮算 cycle 1，再积 5 轮失败才会再次 escalate。**不需要**手动调 ` + "`pm.max_release_qa_cycles`" + ` 配置，也不需要 reopen 关掉的 issue。
- 根因在 spec / qa-plan 本身：直接改 DESIGN.md / ` + "`tests/qa-plan.md`" + ` 在 dev 分支上，再摘 ` + "`need-human`" + ` 走上面那条路。

---

## 4. 测试环境怎么扩展

teagent QA 默认会跑两类测试：

- ` + "`local-gpu`" + ` — teagent 主机本地（go/python/node/bash + docker + 本地 GPU）
- ` + "`rainier`" + ` — 远端 Android 真机

如果你的项目落不到这两档（比如要 AOSP build / QEMU / 特殊 SDK），SA 切分时会**自动**产出一条 ` + "`kind: qa-env-setup`" + ` 子任务，QA 跑完会把 ` + "`Dockerfile + run.sh + README.md`" + ` 上传，PM 落地到本仓 ` + "`envs/<name>/`" + `，之后所有任务用 ` + "`Test=docker EnvSpec=<name>`" + ` 就能复用。

需要人工准备的环境（专网设备 / 物理烧录），SA 会切 ` + "`kind: human`" + ` 任务给你；做完把 issue 里的产物（ssh 地址、token 环境变量名）贴进评论即可。

---

## 5. 角色守则在哪改

- ` + "`roles/<role>.md`" + ` 是**所有同角色 agent 共享的人工编辑区**。比如全体 Dev 都该遵守的 commit 规范、所有 SA review 时必须检查的清单——写这里。
- ` + "`agents/<name>.md`" + ` 是**单个 agent 的长期记忆**，PM 在 escalation 后追加；人工一般不动。

改完不用重启 teagent，下个 tick 自动加载。

---

## 6. 想读源码 / 自己改

代码仓里看 ` + "`CLAUDE.md`" + `——里面记的是历史踩坑和设计取舍，比 README 信息密度高得多。
`
}
