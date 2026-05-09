package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Gitea struct {
	URL     string `yaml:"url"`
	SSHHost string `yaml:"ssh_host"`
}

type LLM struct {
	ClaudeBin        string `yaml:"claude_bin"`
	GeminiBin        string `yaml:"gemini_bin"`
	CooldownSeconds  int    `yaml:"cooldown_seconds"`
	TimeoutSeconds   int    `yaml:"timeout_seconds"`
}

type Agent struct {
	Name          string        `yaml:"name"`
	Role          string        `yaml:"role"` // pm | sa | dev | qa
	GiteaUser     string        `yaml:"gitea_user"`
	GiteaTokenEnv string        `yaml:"gitea_token_env"`
	GitSSHKey     string        `yaml:"git_ssh_key"`     // dev only
	GitAuthor     string        `yaml:"git_author"`      // "Name <email>"
	Interval      time.Duration `yaml:"interval"`
	LLM           string        `yaml:"llm"` // claude | gemini
	RainierConfig string        `yaml:"rainier_config"` // qa
}

type PMOpts struct {
	AutoCreateRepo          bool          `yaml:"auto_create_repo"`             // if false (default), create_repo needs `pm-confirm` label
	MaxMemoryRewritesPerDay int           `yaml:"max_memory_rewrites_per_day"`  // default 3 per file
	SummaryAt               string        `yaml:"summary_at"`                   // daily wall-clock time HH:MM (server local) for the project report; default "09:30"
	// MaxReleaseQACycles caps how many failed release-qa cycles per epic
	// PM is willing to chain before escalating to need-human. Each cycle
	// is one full QA LLM round (qa_batch_generate + execution + triage +
	// possibly bug filer) — token-expensive. Default 5; set 0 for
	// "unlimited" (not recommended).
	MaxReleaseQACycles int           `yaml:"max_release_qa_cycles"` // default 5
	Liveness           LivenessOpts  `yaml:"liveness"`
}

// LivenessOpts are PM's thresholds for detecting stuck/dead agents and queues.
// All durations may be omitted to take defaults (see Validate).
type LivenessOpts struct {
	Disabled            bool          `yaml:"disabled"`
	HeartbeatMin        time.Duration `yaml:"heartbeat_min"`         // default 30m; floor for max(interval*3, this)
	HeartbeatFactor     int           `yaml:"heartbeat_factor"`      // default 3; threshold = max(interval*factor, heartbeat_min)
	CooldownStuck       time.Duration `yaml:"cooldown_stuck"`        // default 2h; cooldown active that long is "stuck"
	ReadyDevMaxCount    int           `yaml:"ready_dev_max_count"`   // default 5
	ReadyDevMaxAge      time.Duration `yaml:"ready_dev_max_age"`     // default 4h
	NeedReviewMaxCount  int           `yaml:"need_review_max_count"` // default 3
	NeedReviewMaxAge    time.Duration `yaml:"need_review_max_age"`   // default 2h
	ReleaseQAMaxCount   int           `yaml:"release_qa_max_count"`  // default 3
	ReleaseQAMaxAge     time.Duration `yaml:"release_qa_max_age"`    // default 6h
}

// Notify controls the outbound WeCom (or compatible) notification channel.
// Only PM is expected to push notifications — other agents get a Noop notifier.
type Notify struct {
	Type        string   `yaml:"type"`           // "wecom" | "" (disabled)
	WecomURLEnv string   `yaml:"wecom_url_env"`  // env var name holding the webhook URL
	Events      []string `yaml:"events"`         // subset of: inbox_needs_user, escalation, summary, automerge
}

// NotifyEnabled returns true if event e is selected (or default-on for the
// "user-actionable" events when Events is empty).
func (n Notify) NotifyEnabled(e string) bool {
	if n.Type == "" {
		return false
	}
	if len(n.Events) == 0 {
		switch e {
		case "inbox_needs_user", "escalation":
			return true
		}
		return false
	}
	for _, x := range n.Events {
		if x == e {
			return true
		}
	}
	return false
}

// Webhook controls the inbound HTTP endpoint that receives Gitea events and
// uses them to wake agents — letting interval ticks be pure safety nets.
type Webhook struct {
	Enabled   bool   `yaml:"enabled"`     // default false
	Listen    string `yaml:"listen"`      // default ":7080"
	Path      string `yaml:"path"`        // default "/gitea/webhook"
	SecretEnv string `yaml:"secret_env"`  // env var holding the HMAC secret (required when enabled)
	// PublicURL is the externally reachable URL Gitea posts to (e.g.
	// "https://host/gitea/webhook"). When set, PM auto-installs the
	// webhook on every repo it bootstraps so freshly-created repos start
	// receiving events immediately — no manual `teagent webhook-install`
	// needed. Empty preserves the old behavior.
	PublicURL string `yaml:"public_url"`
}

type Config struct {
	Gitea        Gitea    `yaml:"gitea"`
	ManagedRepos []string `yaml:"managed_repos"`
	MetaRepo     string   `yaml:"meta_repo"` // e.g. AI/teagent — inbox + memory + dynamic list
	PM           PMOpts   `yaml:"pm"`
	LLM          LLM      `yaml:"llm"`
	Notify       Notify   `yaml:"notify"`
	Webhook      Webhook  `yaml:"webhook"`
	Agents       []Agent  `yaml:"agents"`

	// Derived absolute paths (project root)
	Root      string `yaml:"-"`
	ReposDir  string `yaml:"-"`
	StateDir  string `yaml:"-"`
	LogsDir   string `yaml:"-"`
	PromptDir string `yaml:"-"`
}

// Load reads the YAML config and resolves derived paths relative to the project root.
// projectRoot defaults to the directory containing the config file's parent.
func Load(path string) (*Config, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	// project root = parent of <config>/..
	c.Root = filepath.Dir(filepath.Dir(abs))
	c.ReposDir = filepath.Join(c.Root, "repos")
	c.StateDir = filepath.Join(c.Root, "state")
	c.LogsDir = filepath.Join(c.Root, "logs")
	c.PromptDir = filepath.Join(c.Root, "prompts")
	cfgDir := filepath.Dir(abs)
	for i := range c.Agents {
		c.Agents[i].GitSSHKey = ResolvePath(c.Agents[i].GitSSHKey, cfgDir)
		c.Agents[i].RainierConfig = ResolvePath(c.Agents[i].RainierConfig, cfgDir)
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// ResolvePath turns a config-supplied path into an absolute one:
//   - empty stays empty
//   - "~/..." expands to $HOME/...
//   - "/..." is taken as-is (already absolute)
//   - everything else is resolved relative to the config file's directory
//     (i.e. side-by-side with teagent.yaml — the natural place for keys/)
func ResolvePath(p, cfgDir string) string {
	if p == "" {
		return ""
	}
	if p[0] == '~' {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[1:])
		}
		return p
	}
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(cfgDir, p)
}

func (c *Config) validate() error {
	if c.Gitea.URL == "" {
		return fmt.Errorf("gitea.url required")
	}
	if c.MetaRepo == "" {
		c.MetaRepo = "AI/teagent"
	}
	if !strings.Contains(c.MetaRepo, "/") {
		return fmt.Errorf("meta_repo %q must be owner/name", c.MetaRepo)
	}
	// Always include meta_repo in managed_repos so labels/clients see it.
	if !contains(c.ManagedRepos, c.MetaRepo) {
		c.ManagedRepos = append(c.ManagedRepos, c.MetaRepo)
	}
	for _, r := range c.ManagedRepos {
		if !strings.Contains(r, "/") {
			return fmt.Errorf("managed_repos entry %q must be owner/name", r)
		}
	}
	if c.PM.MaxReleaseQACycles == 0 {
		c.PM.MaxReleaseQACycles = 5
	}
	if c.PM.MaxMemoryRewritesPerDay == 0 {
		c.PM.MaxMemoryRewritesPerDay = 3
	}
	if strings.TrimSpace(c.PM.SummaryAt) == "" {
		c.PM.SummaryAt = "09:30"
	}
	// Sanity-parse so we fail fast on bad config rather than at first PM tick.
	if _, err := time.Parse("15:04", c.PM.SummaryAt); err != nil {
		return fmt.Errorf("pm.summary_at %q: %v (want HH:MM, e.g. 09:30)", c.PM.SummaryAt, err)
	}
	lv := &c.PM.Liveness
	if lv.HeartbeatMin == 0 {
		lv.HeartbeatMin = 30 * time.Minute
	}
	if lv.HeartbeatFactor == 0 {
		lv.HeartbeatFactor = 3
	}
	if lv.CooldownStuck == 0 {
		lv.CooldownStuck = 2 * time.Hour
	}
	if lv.ReadyDevMaxCount == 0 {
		lv.ReadyDevMaxCount = 5
	}
	if lv.ReadyDevMaxAge == 0 {
		lv.ReadyDevMaxAge = 4 * time.Hour
	}
	if lv.NeedReviewMaxCount == 0 {
		lv.NeedReviewMaxCount = 3
	}
	if lv.NeedReviewMaxAge == 0 {
		lv.NeedReviewMaxAge = 2 * time.Hour
	}
	if lv.ReleaseQAMaxCount == 0 {
		lv.ReleaseQAMaxCount = 3
	}
	if lv.ReleaseQAMaxAge == 0 {
		lv.ReleaseQAMaxAge = 6 * time.Hour
	}
	if c.LLM.ClaudeBin == "" {
		c.LLM.ClaudeBin = "claude"
	}
	if c.LLM.GeminiBin == "" {
		c.LLM.GeminiBin = "gemini"
	}
	if c.LLM.CooldownSeconds == 0 {
		c.LLM.CooldownSeconds = 1800
	}
	if c.LLM.TimeoutSeconds == 0 {
		c.LLM.TimeoutSeconds = 1800
	}
	if c.Webhook.Enabled {
		if c.Webhook.Listen == "" {
			c.Webhook.Listen = ":7080"
		}
		if c.Webhook.Path == "" {
			c.Webhook.Path = "/gitea/webhook"
		}
		if c.Webhook.SecretEnv == "" {
			return fmt.Errorf("webhook.secret_env required when webhook.enabled=true")
		}
	}
	if len(c.Agents) == 0 {
		return fmt.Errorf("at least one agent required")
	}
	seen := map[string]bool{}
	for i := range c.Agents {
		a := &c.Agents[i]
		if a.Name == "" {
			return fmt.Errorf("agent[%d].name required", i)
		}
		if seen[a.Name] {
			return fmt.Errorf("agent name %q duplicated", a.Name)
		}
		seen[a.Name] = true
		switch a.Role {
		case "pm", "sa", "dev", "qa":
		default:
			return fmt.Errorf("agent %s: bad role %q", a.Name, a.Role)
		}
		if a.GiteaTokenEnv == "" {
			return fmt.Errorf("agent %s: gitea_token_env required", a.Name)
		}
		if a.Interval <= 0 {
			a.Interval = defaultInterval(a.Role)
		}
		if a.LLM == "" {
			a.LLM = "claude"
		}
		if a.Role == "dev" {
			if a.GitAuthor == "" {
				return fmt.Errorf("agent %s: git_author required for dev", a.Name)
			}
		}
	}
	return nil
}

// defaultInterval is the safety-net cadence when no explicit interval is set.
// Webhooks (when enabled) drive the actual agent flow — these intervals only
// catch missed events / cold-start, so they can be relatively long.
func defaultInterval(role string) time.Duration {
	switch role {
	case "pm":
		return 30 * time.Minute
	case "sa":
		return 10 * time.Minute
	case "dev":
		return 5 * time.Minute
	case "qa":
		return 15 * time.Minute
	}
	return 5 * time.Minute
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

// Token reads the agent's token from its env var.
func (a *Agent) Token() (string, error) {
	v := os.Getenv(a.GiteaTokenEnv)
	if v == "" {
		return "", fmt.Errorf("env %s not set for agent %s", a.GiteaTokenEnv, a.Name)
	}
	return v, nil
}
