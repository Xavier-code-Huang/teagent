package gitea

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client is a thin Gitea REST wrapper. Each agent has its own Client with its own token.
type Client struct {
	base  string // e.g. https://host/gitea (no trailing /api/v1)
	user  string // gitea username (for self-checks / assignment)
	token string
	http  *http.Client
}

func New(base, user, token string) *Client {
	return &Client{
		base:  strings.TrimRight(base, "/"),
		user:  user,
		token: token,
		http:  &http.Client{Timeout: 60 * time.Second},
	}
}

func (c *Client) User() string { return c.user }

func (c *Client) apiURL(p string) string {
	return c.base + "/api/v1" + p
}

func (c *Client) do(method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.apiURL(path), rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("gitea %s %s: %d %s", method, path, resp.StatusCode, truncate(string(data), 300))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("gitea %s %s: decode: %w", method, path, err)
		}
	}
	return nil
}

// doRaw is like do but writes the body bytes into *out (must be *[]byte).
func (c *Client) doRaw(method, path string, out *[]byte) error {
	req, err := http.NewRequest(method, c.apiURL(path), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("gitea %s %s: %d %s", method, path, resp.StatusCode, truncate(string(data), 200))
	}
	*out = data
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(+" + fmt.Sprint(len(s)-n) + "B)"
}

// --- Models (subset of Gitea's response shape) ---

type Label struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Color string `json:"color"`
}

type User struct {
	ID       int64  `json:"id"`
	Login    string `json:"login"`
	FullName string `json:"full_name"`
	Email    string `json:"email"`
}

type Issue struct {
	ID        int64    `json:"id"`
	Number    int64    `json:"number"`
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	State     string   `json:"state"`
	Labels    []Label  `json:"labels"`
	Assignee  *User    `json:"assignee"`
	Assignees []User   `json:"assignees"`
	Repo      RepoRef  `json:"repository"`
	HTMLURL   string   `json:"html_url"`
	UpdatedAt time.Time `json:"updated_at"`
	PullRequest *struct{} `json:"pull_request"`
}

type RepoRef struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
}

type Comment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
	User User   `json:"user"`
}

type PullRequest struct {
	ID        int64  `json:"id"`
	Number    int64  `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	HTMLURL   string `json:"html_url"`
	Mergeable bool   `json:"mergeable"`
	Head      struct {
		Ref string `json:"ref"`
		Sha string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
			CloneURL string `json:"clone_url"`
			SSHURL   string `json:"ssh_url"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Sha  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
			CloneURL string `json:"clone_url"`
			SSHURL   string `json:"ssh_url"`
		} `json:"repo"`
	} `json:"base"`
	User     User       `json:"user"`
	Labels   []Label    `json:"labels"`
	Commits  int64      `json:"commits"`
	Merged   bool       `json:"merged"`
	MergedAt *time.Time `json:"merged_at"`
}

// --- Whoami ---

func (c *Client) Whoami() (*User, error) {
	var u User
	if err := c.do("GET", "/user", nil, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// --- Issues ---

// FindOpenIssueByTitle scans open issues in repo and returns the first whose
// title matches exactly. Used for sticky-issue lookups where label-based
// search is unreliable (label catalog can drift, names may duplicate).
func (c *Client) FindOpenIssueByTitle(repo, title string) (*Issue, error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("type", "issues")
	q.Set("limit", "50")
	var res []Issue
	if err := c.do("GET", "/repos/"+repo+"/issues?"+q.Encode(), nil, &res); err != nil {
		return nil, err
	}
	for i := range res {
		if res[i].Title == title {
			return &res[i], nil
		}
	}
	return nil, nil
}

// SearchIssuesByLabel returns open issues in the given repo carrying any of
// the given label names. Set pulls=false to exclude PRs.
//
// Gitea 1.25.5's `labels=` query parameter is **silently broken**: it
// returns every open issue regardless of the value (verified with bogus
// IDs like labels=99999 returning the same list as no filter). Because
// upstream behavior is unreliable, the labels= hint is best-effort — the
// authoritative filter is applied in Go after the response lands. We pass
// the resolved IDs anyway so a future fixed Gitea narrows the result,
// keeping our post-filter cheap.
func (c *Client) SearchIssuesByLabel(repo string, labels []string, includePulls bool) ([]Issue, error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("type", "issues")
	if includePulls {
		q.Set("type", "all")
	}
	if len(labels) > 0 {
		ids, err := c.resolveLabelNames(repo, labels)
		if err != nil {
			return nil, err
		}
		if len(ids) > 0 {
			parts := make([]string, len(ids))
			for i, id := range ids {
				parts[i] = strconv.FormatInt(id, 10)
			}
			q.Set("labels", strings.Join(parts, ","))
		}
		// If no IDs resolved we still query — Gitea ignores the filter
		// anyway. The Go-side post-filter below will return empty.
	}
	q.Set("limit", "50")
	var raw []Issue
	if err := c.do("GET", "/repos/"+repo+"/issues?"+q.Encode(), nil, &raw); err != nil {
		return nil, err
	}
	if len(labels) == 0 {
		return raw, nil
	}
	// Authoritative post-filter. Gitea's labels= filter cannot be trusted
	// (1.25.5 silently ignores it; older versions silently fail on dupes).
	// Issue.Labels is populated server-side, so name matching here is
	// reliable.
	want := make(map[string]bool, len(labels))
	for _, n := range labels {
		want[n] = true
	}
	out := raw[:0]
	for _, is := range raw {
		for _, l := range is.Labels {
			if want[l.Name] {
				out = append(out, is)
				break
			}
		}
	}
	return out, nil
}

// SearchIssuesAllStates is like SearchIssuesByLabel but queries state=all.
// Used when callers must consider both open and closed issues (e.g. PM
// looking up the latest release-qa for an epic across cycles).
func (c *Client) SearchIssuesAllStates(repo string, labels []string, includePulls bool) ([]Issue, error) {
	q := url.Values{}
	q.Set("state", "all")
	q.Set("type", "issues")
	if includePulls {
		q.Set("type", "all")
	}
	if len(labels) > 0 {
		ids, err := c.resolveLabelNames(repo, labels)
		if err != nil {
			return nil, err
		}
		if len(ids) > 0 {
			parts := make([]string, len(ids))
			for i, id := range ids {
				parts[i] = strconv.FormatInt(id, 10)
			}
			q.Set("labels", strings.Join(parts, ","))
		}
	}
	q.Set("limit", "50")
	var raw []Issue
	if err := c.do("GET", "/repos/"+repo+"/issues?"+q.Encode(), nil, &raw); err != nil {
		return nil, err
	}
	if len(labels) == 0 {
		return raw, nil
	}
	want := make(map[string]bool, len(labels))
	for _, n := range labels {
		want[n] = true
	}
	out := raw[:0]
	for _, is := range raw {
		for _, l := range is.Labels {
			if want[l.Name] {
				out = append(out, is)
				break
			}
		}
	}
	return out, nil
}

// resolveLabelNames returns all label IDs in repo whose names match any of
// `wanted`. Multiple IDs per name (duplicates from concurrent EnsureLabels)
// are all included so the caller's filter sees issues tagged with any of
// the dupes.
func (c *Client) resolveLabelNames(repo string, wanted []string) ([]int64, error) {
	have, err := c.ListLabels(repo)
	if err != nil {
		return nil, err
	}
	want := make(map[string]bool, len(wanted))
	for _, n := range wanted {
		want[n] = true
	}
	var out []int64
	for _, l := range have {
		if want[l.Name] {
			out = append(out, l.ID)
		}
	}
	return out, nil
}

func (c *Client) GetIssue(repo string, num int64) (*Issue, error) {
	var i Issue
	if err := c.do("GET", fmt.Sprintf("/repos/%s/issues/%d", repo, num), nil, &i); err != nil {
		return nil, err
	}
	return &i, nil
}

type CreateIssueReq struct {
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Labels   []int64  `json:"labels,omitempty"`
	Assignee string   `json:"assignee,omitempty"`
}

func (c *Client) CreateIssue(repo string, req CreateIssueReq) (*Issue, error) {
	var i Issue
	if err := c.do("POST", "/repos/"+repo+"/issues", req, &i); err != nil {
		return nil, err
	}
	return &i, nil
}

type EditIssueReq struct {
	Title     *string  `json:"title,omitempty"`
	Body      *string  `json:"body,omitempty"`
	State     *string  `json:"state,omitempty"`
	Assignees *[]string `json:"assignees,omitempty"`
}

func (c *Client) EditIssue(repo string, num int64, req EditIssueReq) error {
	return c.do("PATCH", fmt.Sprintf("/repos/%s/issues/%d", repo, num), req, nil)
}

func (c *Client) Comment(repo string, num int64, body string) (*Comment, error) {
	var cm Comment
	if err := c.do("POST", fmt.Sprintf("/repos/%s/issues/%d/comments", repo, num), map[string]string{"body": body}, &cm); err != nil {
		return nil, err
	}
	return &cm, nil
}

func (c *Client) ListComments(repo string, num int64) ([]Comment, error) {
	var res []Comment
	if err := c.do("GET", fmt.Sprintf("/repos/%s/issues/%d/comments", repo, num), nil, &res); err != nil {
		return nil, err
	}
	return res, nil
}

// --- Labels ---

func (c *Client) ListLabels(repo string) ([]Label, error) {
	var res []Label
	if err := c.do("GET", "/repos/"+repo+"/labels?limit=100", nil, &res); err != nil {
		return nil, err
	}
	return res, nil
}

type CreateLabelReq struct {
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description,omitempty"`
}

func (c *Client) CreateLabel(repo string, req CreateLabelReq) (*Label, error) {
	var l Label
	if err := c.do("POST", "/repos/"+repo+"/labels", req, &l); err != nil {
		return nil, err
	}
	return &l, nil
}

func (c *Client) AddLabels(repo string, num int64, labelIDs []int64) error {
	return c.do("POST", fmt.Sprintf("/repos/%s/issues/%d/labels", repo, num), map[string][]int64{"labels": labelIDs}, nil)
}

func (c *Client) ReplaceLabels(repo string, num int64, labelIDs []int64) error {
	return c.do("PUT", fmt.Sprintf("/repos/%s/issues/%d/labels", repo, num), map[string][]int64{"labels": labelIDs}, nil)
}

func (c *Client) RemoveLabel(repo string, num int64, labelID int64) error {
	return c.do("DELETE", fmt.Sprintf("/repos/%s/issues/%d/labels/%d", repo, num, labelID), nil, nil)
}

// --- Pull Requests ---

func (c *Client) ListOpenPRs(repo string) ([]PullRequest, error) {
	var res []PullRequest
	if err := c.do("GET", "/repos/"+repo+"/pulls?state=open&limit=50", nil, &res); err != nil {
		return nil, err
	}
	return res, nil
}

// ListClosedPRs returns the most recently closed PRs (some merged, some not).
// Sorted by Gitea default (newest first); limit 50 per page.
func (c *Client) ListClosedPRs(repo string) ([]PullRequest, error) {
	var res []PullRequest
	if err := c.do("GET", "/repos/"+repo+"/pulls?state=closed&limit=50&sort=newest", nil, &res); err != nil {
		return nil, err
	}
	return res, nil
}

func (c *Client) GetPR(repo string, num int64) (*PullRequest, error) {
	var p PullRequest
	if err := c.do("GET", fmt.Sprintf("/repos/%s/pulls/%d", repo, num), nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

type CreatePRReq struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Head  string `json:"head"`
	Base  string `json:"base"`
}

func (c *Client) CreatePR(repo string, req CreatePRReq) (*PullRequest, error) {
	var p PullRequest
	if err := c.do("POST", "/repos/"+repo+"/pulls", req, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// PRReview is a subset of Gitea's review object.
type PRReview struct {
	ID          int64     `json:"id"`
	User        User      `json:"user"`
	Body        string    `json:"body"`
	State       string    `json:"state"` // APPROVED | REQUEST_CHANGES | COMMENT | PENDING
	Stale       bool      `json:"stale"`
	SubmittedAt time.Time `json:"submitted_at"`
}

func (c *Client) ListPRReviews(repo string, num int64) ([]PRReview, error) {
	var res []PRReview
	if err := c.do("GET", fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, num), nil, &res); err != nil {
		return nil, err
	}
	return res, nil
}

// MergePROpts controls merge behavior. Method defaults to "merge" when empty.
// DeleteBranchAfterMerge tells Gitea to delete the head branch on success —
// safe for feat/* branches but **never** for dev/main (caller's job to gate).
type MergePROpts struct {
	Method                 string
	Message                string
	DeleteBranchAfterMerge bool
}

// MergePR merges a PR. method ∈ {"merge","rebase","rebase-merge","squash"}.
// Default "merge" preserves the (squashed-by-author) single commit.
//
// Gitea 1.20+ accepts `delete_branch_after_merge: true` in the merge body
// to atomically prune the head branch (saves a follow-up DELETE round-trip
// and keeps "merged but branch lingers" race window from existing).
func (c *Client) MergePR(repo string, num int64, opts MergePROpts) error {
	method := opts.Method
	if method == "" {
		method = "merge"
	}
	body := map[string]any{"Do": method}
	if opts.Message != "" {
		body["MergeMessageField"] = opts.Message
	}
	if opts.DeleteBranchAfterMerge {
		body["delete_branch_after_merge"] = true
	}
	return c.do("POST", fmt.Sprintf("/repos/%s/pulls/%d/merge", repo, num), body, nil)
}

// DeleteBranch removes a branch from the remote. Used as a sweeper for
// branches that survived a non-atomic merge (e.g. older Gitea releases,
// retries that rejoined after the merge, etc.). 404 is treated as success
// — branch already gone is fine.
func (c *Client) DeleteBranch(repo, branch string) error {
	err := c.do("DELETE", fmt.Sprintf("/repos/%s/branches/%s", repo, escapePath(branch)), nil, nil)
	if err == nil {
		return nil
	}
	if isNotFound(err) {
		return nil
	}
	return err
}

// CreatePRReview posts an APPROVED or COMMENT review on a PR.
// event ∈ {"APPROVED", "COMMENT", "REQUEST_CHANGES"}
func (c *Client) CreatePRReview(repo string, num int64, event, body string) error {
	return c.do("POST", fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, num),
		map[string]string{"event": event, "body": body}, nil)
}

// CommitStatus from /repos/{slug}/commits/{sha}/status
type CombinedStatus struct {
	State    string `json:"state"`
	Statuses []struct {
		State   string `json:"state"`
		Context string `json:"context"`
	} `json:"statuses"`
}

func (c *Client) CombinedCommitStatus(repo, sha string) (*CombinedStatus, error) {
	var s CombinedStatus
	if err := c.do("GET", fmt.Sprintf("/repos/%s/commits/%s/status", repo, sha), nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}
