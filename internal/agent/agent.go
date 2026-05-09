package agent

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"

	"teagent/internal/config"
	"teagent/internal/gitea"
	"teagent/internal/llm"
	tlog "teagent/internal/log"
	"teagent/internal/memory"
	"teagent/internal/notify"
)

// Agent is a long-running role worker.
type Agent interface {
	Name() string
	Role() string
	Tick(ctx context.Context) error
}

// Deps bundles shared services injected into role implementations.
type Deps struct {
	Cfg    *config.Config
	Gitea  *gitea.Client
	LLM    *llm.Runner
	Self   *config.Agent
	Memory *memory.Store
	Notify notify.Notifier
	Mgr    *Manager
}

// ActiveRepos returns the current effective list of repos (bootstrap ∪ dynamic).
// Always includes meta_repo. Snapshot is safe to iterate.
func (d *Deps) ActiveRepos() []string {
	if d.Mgr == nil {
		return d.Cfg.ManagedRepos
	}
	return d.Mgr.ActiveRepos()
}

// IsMetaRepo returns true if r is the configured meta repo.
func (d *Deps) IsMetaRepo(r string) bool { return r == d.Cfg.MetaRepo }

// systemPrompt assembles the agent's stable system prompt: per-agent memory
// (loaded once at startup from meta repo) followed by the shared environment
// description (`prompts/_environment.md`). Both blocks are stable across ticks,
// so the Claude CLI's automatic prompt-cache breakpoint on the system message
// keeps cache hits warm within the cache TTL.
func (d *Deps) systemPrompt() string {
	mem := d.Memory.Get(d.Self.Name)
	env := ""
	if d.LLM != nil {
		env = d.LLM.Environment()
	}
	switch {
	case mem == "" && env == "":
		return ""
	case mem == "":
		return env
	case env == "":
		return mem
	default:
		return mem + "\n\n" + env
	}
}

// HaikuModel is the model id passed via --model for low-complexity callsites
// (short classification, mechanical inference, template fill). Kept as a const
// so all "downgrade to cheap fast model" callsites stay in sync. Update here
// when bumping Haiku versions.
const HaikuModel = "claude-haiku-4-5"

// CallOpts builds an llm.CallOpts pre-populated with the agent's memory + the
// shared environment description as system prompt.
func (d *Deps) CallOpts(stdin string) llm.CallOpts {
	return llm.CallOpts{Stdin: stdin, SystemPrompt: d.systemPrompt()}
}

// CallOptsHaiku is CallOpts + Model=HaikuModel — for short classification /
// template fill callsites where Sonnet/Opus is overkill. Subscription users
// see this as rate-limit relief; usage-billing users save ~19x vs Opus on
// these calls. Use only where a misclassification has small blast radius
// (qa_triage, sa_recover_deps, pm_summary). Don't use on entry points
// (pm_inbox), spec writers (sa_design / sa_split / sa_review), or anything
// that mutates sticky state (memory_update).
func (d *Deps) CallOptsHaiku(stdin string) llm.CallOpts {
	o := d.CallOpts(stdin)
	o.Model = HaikuModel
	return o
}

// CallOptsExt is for callers that need to set more fields (e.g. WorkDir).
//
// Side effect: lazily provisions a per-agent `tea` CLI config under
// `<StateDir>/<agent>/.config/tea/config.yml` and injects
// `XDG_CONFIG_HOME=<StateDir>/<agent>/.config` into opts.Env, so when the
// LLM uses Bash to call `tea actions runs logs`, `tea pr view`, etc., it
// authenticates as the agent's Gitea user automatically. Read-only by
// default; whatever the agent's token can do, tea can do.
func (d *Deps) CallOptsExt(opts llm.CallOpts) llm.CallOpts {
	if opts.SystemPrompt == "" {
		opts.SystemPrompt = d.systemPrompt()
	}
	if xdg, err := d.ensureTeaConfig(); err == nil {
		if opts.Env == nil {
			opts.Env = map[string]string{}
		}
		// Caller-provided value wins.
		if _, ok := opts.Env["XDG_CONFIG_HOME"]; !ok {
			opts.Env["XDG_CONFIG_HOME"] = xdg
		}
	} else {
		tlog.Warnf(d.Self.Name, "tea config setup: %v (LLM will lack tea CLI auth)", err)
	}
	return opts
}

// ensureTeaConfig writes a minimal `tea` CLI config for this agent and returns
// the XDG_CONFIG_HOME directory path (parent of the `tea/` subdir tea looks in).
// Idempotent: rewrites the file each call (cheap; covers token rotation).
func (d *Deps) ensureTeaConfig() (string, error) {
	if d.Cfg == nil || d.Cfg.StateDir == "" || d.Self == nil {
		return "", fmt.Errorf("missing state dir / agent")
	}
	tok, err := d.Self.Token()
	if err != nil {
		return "", fmt.Errorf("agent token: %w", err)
	}
	xdg := filepath.Join(d.Cfg.StateDir, d.Self.Name, ".config")
	teaDir := filepath.Join(xdg, "tea")
	if err := os.MkdirAll(teaDir, 0o700); err != nil {
		return "", err
	}
	cfg := struct {
		Logins []map[string]any `yaml:"logins"`
	}{
		Logins: []map[string]any{{
			"name":     "teagent",
			"url":      strings.TrimRight(d.Cfg.Gitea.URL, "/"),
			"token":    tok,
			"default":  true,
			"insecure": false,
			"user":     d.Self.GiteaUser,
		}},
	}
	body, err := yaml.Marshal(&cfg)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(teaDir, "config.yml"), body, 0o600); err != nil {
		return "", err
	}
	return xdg, nil
}

// ContentHash returns a short stable hash of the concatenated parts. Used by
// hash-gate markers to detect "same input as last tick → skip LLM."
//
// Hyphens-in-names are safe: the hash is hex-encoded fnv64a, so the resulting
// `sha=<hex>` value contains only [0-9a-f] and survives ParseMarkerField.
func ContentHash(parts ...string) string {
	h := fnv.New64a()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return fmt.Sprintf("%016x", h.Sum64())
}

// FilterUserCommentBodies returns comment bodies excluding teagent's own
// marker-bearing comments. Used as part of content-hash inputs so a marker we
// just wrote doesn't change the hash on the next tick.
func FilterUserCommentBodies(comments []gitea.Comment) []string {
	out := make([]string, 0, len(comments))
	for _, c := range comments {
		body := strings.TrimSpace(c.Body)
		if body == "" {
			continue
		}
		if strings.HasPrefix(body, gitea.MarkerPrefix) || strings.HasPrefix(body, "<!-- teagent") {
			continue
		}
		out = append(out, body)
	}
	return out
}

// Loop runs Tick on the configured interval until ctx is canceled.
// If wake is non-nil, a value received on it triggers an immediate tick and
// resets the interval timer (so the next scheduled tick happens `interval`
// after the wake-driven tick, not on the original cadence).
// If netOK is non-nil and returns false, ticks are skipped with a short retry
// instead of running — the goroutine doesn't invoke the agent (no LLM call,
// no cooldown burn) until the network is healthy again.
func Loop(ctx context.Context, a Agent, interval time.Duration, cooldown time.Duration, stateDir string, wake <-chan struct{}, netOK func() bool) {
	tlog.Infof(a.Name(), "starting role=%s interval=%s", a.Role(), interval)
	jitter := time.Duration(int64(interval) / 10)
	if jitter > 0 {
		// Cap jitter so a long interval (e.g. PM 30m → 3m jitter) doesn't
		// strand wake signals for minutes at startup. 30s is plenty to
		// stagger N agents on cold start.
		if jitter > 30*time.Second {
			jitter = 30 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
			// Wake arrived during jitter — skip the rest of the wait and
			// fall through to the initial tick below.
		case <-time.After(jitter):
		}
	}
	// transientBackoff: short retry delays after an ErrCooldownTransient so
	// the agent doesn't have to wait a full (potentially long) interval to
	// retry a flaky LLM JSON parse. Capped — after that we fall through to
	// the normal interval / wake path. Reset on any non-transient outcome.
	transientBackoff := []time.Duration{60 * time.Second, 3 * time.Minute, 10 * time.Minute}
	transientStreak := 0
	tick := func() (retryAfter time.Duration) {
		defer func() {
			if r := recover(); r != nil {
				until := time.Now().Add(cooldown)
				writeCooldown(stateDir, a.Name(), until)
				tlog.Errorf(a.Name(), "PANIC in tick: %v -> cooldown until %s", r, until.Format(time.RFC3339))
				retryAfter = 0
				transientStreak = 0
			}
		}()
		// Heartbeat: stamp at tick start so PM's livenessCheck can age it.
		writeHeartbeat(stateDir, a.Name())
		// Network gate: when the upstream LLM host is unreachable, skip the
		// tick entirely. A 60s short retry handles the recovery transition
		// without writing a cooldown file (this isn't an LLM-side error).
		if netOK != nil && !netOK() {
			tlog.Warnf(a.Name(), "skip tick: network probe down")
			return 60 * time.Second
		}
		if cdUntil := readCooldown(stateDir, a.Name()); !cdUntil.IsZero() && time.Now().Before(cdUntil) {
			tlog.Warnf(a.Name(), "in cooldown until %s, skip", cdUntil.Format(time.RFC3339))
			return 0
		}
		err := a.Tick(ctx)
		if err == nil {
			transientStreak = 0
			return 0
		}
		switch {
		case errors.Is(err, llm.ErrCooldownTransient):
			delay := transientBackoff[len(transientBackoff)-1]
			if transientStreak < len(transientBackoff) {
				delay = transientBackoff[transientStreak]
			}
			transientStreak++
			tlog.Warnf(a.Name(), "transient LLM error (retry in %s, streak=%d): %v", delay, transientStreak, err)
			return delay
		case errors.Is(err, llm.ErrCooldownNetwork):
			until := time.Now().Add(30 * time.Minute)
			writeCooldown(stateDir, a.Name(), until)
			tlog.Errorf(a.Name(), "network/timeout failure -> cooldown until %s", until.Format(time.RFC3339))
		case errors.Is(err, llm.ErrCooldown):
			until := time.Now().Add(cooldown)
			writeCooldown(stateDir, a.Name(), until)
			tlog.Errorf(a.Name(), "LLM failure -> cooldown until %s", until.Format(time.RFC3339))
		default:
			tlog.Errorf(a.Name(), "tick: %v", err)
		}
		transientStreak = 0
		return 0
	}

	// scheduleRetry arms a one-shot timer; nil channel until armed.
	var retryTimer *time.Timer
	var retryC <-chan time.Time
	scheduleRetry := func(d time.Duration) {
		if d <= 0 {
			return
		}
		if retryTimer != nil {
			retryTimer.Stop()
		}
		retryTimer = time.NewTimer(d)
		retryC = retryTimer.C
	}

	scheduleRetry(tick())
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			tlog.Infof(a.Name(), "stopping")
			if retryTimer != nil {
				retryTimer.Stop()
			}
			return
		case <-t.C:
			scheduleRetry(tick())
		case <-retryC:
			retryC = nil
			retryTimer = nil
			tlog.Infof(a.Name(), "retry (transient backoff)")
			scheduleRetry(tick())
		case <-wake:
			tlog.Infof(a.Name(), "wake")
			scheduleRetry(tick())
			// Reset the ticker so the next periodic tick is `interval` from
			// now, not from the last scheduled fire.
			t.Reset(interval)
		}
	}
}

func cooldownPath(stateDir, name string) string {
	return filepath.Join(stateDir, "cooldown_"+name)
}

func readCooldown(stateDir, name string) time.Time {
	b, err := os.ReadFile(cooldownPath(stateDir, name))
	if err != nil {
		return time.Time{}
	}
	ts, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(ts, 0)
}

// Heartbeat: a per-agent unix-timestamp file written at every tick start.
// PM's livenessCheck ages these to detect goroutines that died/hung.
func heartbeatPath(stateDir, name string) string {
	return filepath.Join(stateDir, "heartbeat_"+name)
}

func writeHeartbeat(stateDir, name string) {
	_ = os.MkdirAll(stateDir, 0o755)
	_ = os.WriteFile(heartbeatPath(stateDir, name), []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0o644)
}

func readHeartbeat(stateDir, name string) time.Time {
	b, err := os.ReadFile(heartbeatPath(stateDir, name))
	if err != nil {
		return time.Time{}
	}
	ts, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(ts, 0)
}

func writeCooldown(stateDir, name string, until time.Time) {
	_ = os.MkdirAll(stateDir, 0o755)
	_ = os.WriteFile(cooldownPath(stateDir, name), []byte(strconv.FormatInt(until.Unix(), 10)), 0o644)
}

// Build constructs the agent for the given role.
func Build(d *Deps) (Agent, error) {
	switch d.Self.Role {
	case "pm":
		return &PMAgent{Deps: d}, nil
	case "sa":
		return &SAAgent{Deps: d}, nil
	case "dev":
		return &DevAgent{Deps: d}, nil
	case "qa":
		return &QAAgent{Deps: d}, nil
	}
	return nil, fmt.Errorf("unknown role %q", d.Self.Role)
}

// Manager runs all configured agents and owns shared state (memory + active repo list).
type Manager struct {
	cfg     *config.Config
	agents  []Agent
	memory  *memory.Store
	active  atomic.Value // []string snapshot
	pmGitea *gitea.Client
	notify  notify.Notifier
	wg      sync.WaitGroup
	// wakes: per-agent buffered (cap 1) signal channel. Wake(name) does a
	// non-blocking send so concurrent webhook events coalesce into a single
	// extra tick. Loop selects on this channel alongside its ticker.
	wakes map[string]chan struct{}
	// netOK reports whether the host can reach the LLM upstream. When false,
	// Loop.tick() skips invoking the agent (avoids burning a 30min cooldown
	// per agent for what is really a network outage). Nil = always-OK.
	netOK func() bool
}

// SetNetOK installs a network-health probe — a function returning true when
// the host can reach the LLM upstream. Call this before Run().
func (m *Manager) SetNetOK(fn func() bool) { m.netOK = fn }

func NewManager(cfg *config.Config) (*Manager, error) {
	m := &Manager{cfg: cfg, wakes: map[string]chan struct{}{}}
	m.active.Store(append([]string{}, cfg.ManagedRepos...))

	// Pick the PM agent's gitea client for memory store + dynamic list reads.
	// (PM is privileged: it has org-write access in our setup.)
	var pmAgent *config.Agent
	for i := range cfg.Agents {
		if cfg.Agents[i].Role == "pm" {
			pmAgent = &cfg.Agents[i]
			break
		}
	}
	if pmAgent == nil {
		return nil, fmt.Errorf("at least one PM agent is required (for memory + meta repo access)")
	}
	pmToken, err := pmAgent.Token()
	if err != nil {
		return nil, err
	}
	m.pmGitea = gitea.New(cfg.Gitea.URL, pmAgent.GiteaUser, pmToken)
	m.memory = memory.New(cfg.MetaRepo, m.pmGitea)
	m.notify = buildNotifier(cfg.Notify)

	for i := range cfg.Agents {
		a := &cfg.Agents[i]
		token, err := a.Token()
		if err != nil {
			return nil, err
		}
		gc := gitea.New(cfg.Gitea.URL, a.GiteaUser, token)
		llmRunner, err := llm.New(a, &cfg.LLM, cfg.PromptDir)
		if err != nil {
			return nil, err
		}
		// Only the PM gets the real notifier; everyone else gets Noop so a
		// stray notify call from the wrong role is a silent no-op.
		var n notify.Notifier = notify.Noop{}
		if a.Role == "pm" {
			n = m.notify
		}
		ag, err := Build(&Deps{Cfg: cfg, Gitea: gc, LLM: llmRunner, Self: a, Memory: m.memory, Notify: n, Mgr: m})
		if err != nil {
			return nil, err
		}
		m.agents = append(m.agents, ag)
		m.wakes[a.Name] = make(chan struct{}, 1)
	}
	return m, nil
}

// Wake nudges a single agent (by name) to tick at the next opportunity.
// Non-blocking: if a wake is already pending, the call is silently dropped
// (coalesced — one wake is enough to trigger a tick).
func (m *Manager) Wake(name string) {
	ch, ok := m.wakes[name]
	if !ok {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// WakeRole wakes every agent matching role (pm/sa/dev/qa).
func (m *Manager) WakeRole(role string) {
	for i := range m.cfg.Agents {
		if m.cfg.Agents[i].Role == role {
			m.Wake(m.cfg.Agents[i].Name)
		}
	}
}

// BootstrapRefresh: load memory + dynamic managed_repos at daemon start.
// Errors are logged but not fatal — meta repo / files may not exist yet.
func (m *Manager) BootstrapRefresh(ctx context.Context) {
	if err := m.memory.Refresh(ctx, m.cfg.Agents); err != nil {
		tlog.Warnf("manager", "memory refresh: %v", err)
	}
	if err := m.RefreshActiveRepos(ctx); err != nil {
		tlog.Warnf("manager", "active repos refresh: %v", err)
	}
}

// RefreshActiveRepos re-reads managed-repos.yaml from the meta repo.
func (m *Manager) RefreshActiveRepos(ctx context.Context) error {
	data, err := m.pmGitea.GetRawFile(m.cfg.MetaRepo, "", "managed-repos.yaml")
	if err != nil {
		return err
	}
	dynamic := []string{}
	if len(data) > 0 {
		var doc struct {
			Repos []string `yaml:"repos"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("parse managed-repos.yaml: %w", err)
		}
		dynamic = doc.Repos
	}
	merged := append([]string{}, m.cfg.ManagedRepos...)
	for _, r := range dynamic {
		r = strings.TrimSpace(r)
		if r == "" || !strings.Contains(r, "/") {
			continue
		}
		if !contains(merged, r) {
			merged = append(merged, r)
		}
	}
	if !contains(merged, m.cfg.MetaRepo) {
		merged = append(merged, m.cfg.MetaRepo)
	}
	m.active.Store(merged)
	tlog.Infof("manager", "active_repos: %v", merged)
	return nil
}

// RefreshMemory reloads agent memory from the meta repo.
func (m *Manager) RefreshMemory(ctx context.Context) error {
	return m.memory.Refresh(ctx, m.cfg.Agents)
}

// ActiveRepos returns a snapshot of the current effective repo list.
func (m *Manager) ActiveRepos() []string {
	v := m.active.Load()
	if v == nil {
		return m.cfg.ManagedRepos
	}
	return v.([]string)
}

// Memory exposes the shared memory store (for doctor / debug).
func (m *Manager) Memory() *memory.Store { return m.memory }

// Notify exposes the (PM-only) notifier (for doctor ping).
func (m *Manager) Notify() notify.Notifier { return m.notify }

// buildNotifier constructs the configured notifier or Noop.
func buildNotifier(c config.Notify) notify.Notifier {
	switch c.Type {
	case "":
		return notify.Noop{}
	case "wecom":
		url := os.Getenv(c.WecomURLEnv)
		if url == "" {
			tlog.Warnf("manager", "notify.wecom_url_env=%s is empty; notifications disabled", c.WecomURLEnv)
			return notify.Noop{}
		}
		return notify.NewWecom(url)
	default:
		tlog.Warnf("manager", "unknown notify.type=%q; disabling", c.Type)
		return notify.Noop{}
	}
}

func (m *Manager) Agents() []Agent { return m.agents }

func (m *Manager) Run(ctx context.Context) {
	cooldown := time.Duration(m.cfg.LLM.CooldownSeconds) * time.Second
	for i := range m.agents {
		ag := m.agents[i]
		self := &m.cfg.Agents[i]
		m.wg.Add(1)
		wake := m.wakes[self.Name]
		netOK := m.netOK
		go func() {
			defer m.wg.Done()
			Loop(ctx, ag, self.Interval, cooldown, m.cfg.StateDir, wake, netOK)
		}()
	}
	m.wg.Wait()
}

// RunOnce ticks every agent once.
func (m *Manager) RunOnce(ctx context.Context, role string) {
	for _, ag := range m.agents {
		if role != "" && ag.Role() != role {
			continue
		}
		tlog.Infof(ag.Name(), "tick (once)")
		if err := ag.Tick(ctx); err != nil {
			tlog.Errorf(ag.Name(), "once tick: %v", err)
		}
	}
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}
