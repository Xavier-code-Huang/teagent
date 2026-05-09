package gitea

import "fmt"

// RepoHook is a subset of Gitea's repo webhook payload.
type RepoHook struct {
	ID     int64             `json:"id"`
	Type   string            `json:"type"`
	URL    string            `json:"url"`
	Active bool              `json:"active"`
	Events []string          `json:"events"`
	Config map[string]string `json:"config"`
}

type createHookReq struct {
	Type   string            `json:"type"` // "gitea"
	Config map[string]string `json:"config"`
	Events []string          `json:"events"`
	Active bool              `json:"active"`
}

type editHookReq struct {
	Config map[string]string `json:"config"`
	Events []string          `json:"events"`
	Active bool              `json:"active"`
}

// ListRepoHooks returns the configured webhooks for repo.
func (c *Client) ListRepoHooks(repo string) ([]RepoHook, error) {
	var hooks []RepoHook
	if err := c.do("GET", "/repos/"+repo+"/hooks", nil, &hooks); err != nil {
		return nil, err
	}
	return hooks, nil
}

// DefaultWebhookEvents is the canonical event list teagent agents react to.
// Used by both `teagent webhook-install` (CLI) and PM's auto-install on
// freshly-bootstrapped repos. Adding a new event here means changing one
// place; before this var the two call sites drifted (PM still on an old
// list while CLI had pull_request_approved).
var DefaultWebhookEvents = []string{
	"issues", "issue_comment",
	"pull_request", "pull_request_review",
	"pull_request_approved", "pull_request_rejected", "pull_request_comment",
	"push", "status",
}

// EnsureRepoWebhook makes sure repo has a Gitea-type webhook posting JSON to
// hookURL with the given HMAC secret and events. Existing hooks (matched by
// URL) are PATCHed if any field drifted; missing hooks are created.
//
// Idempotent: safe to call on every PM tick or via the install CLI.
func (c *Client) EnsureRepoWebhook(repo, hookURL, secret string, events []string) error {
	hooks, err := c.ListRepoHooks(repo)
	if err != nil {
		return fmt.Errorf("list hooks: %w", err)
	}
	wantCfg := map[string]string{
		"url":          hookURL,
		"content_type": "json",
		"secret":       secret,
	}
	for _, h := range hooks {
		if h.Config["url"] != hookURL {
			continue
		}
		// Match by URL — patch if anything we care about drifted.
		if hookEqual(h, wantCfg, events) {
			return nil
		}
		return c.do("PATCH", fmt.Sprintf("/repos/%s/hooks/%d", repo, h.ID),
			editHookReq{Config: wantCfg, Events: events, Active: true}, nil)
	}
	return c.do("POST", "/repos/"+repo+"/hooks",
		createHookReq{Type: "gitea", Config: wantCfg, Events: events, Active: true}, nil)
}

func hookEqual(h RepoHook, cfg map[string]string, events []string) bool {
	if !h.Active {
		return false
	}
	for k, v := range cfg {
		if h.Config[k] != v {
			return false
		}
	}
	if len(h.Events) != len(events) {
		return false
	}
	want := map[string]bool{}
	for _, e := range events {
		want[e] = true
	}
	for _, e := range h.Events {
		if !want[e] {
			return false
		}
	}
	return true
}
