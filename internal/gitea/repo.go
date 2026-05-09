package gitea

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
)

// Repo is a subset of Gitea's repository model.
type Repo struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	Description   string `json:"description"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	HTMLURL       string `json:"html_url"`
	SSHURL        string `json:"ssh_url"`
	CloneURL      string `json:"clone_url"`
}

type CreateRepoReq struct {
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	Private       bool   `json:"private"`
	AutoInit      bool   `json:"auto_init,omitempty"`
	DefaultBranch string `json:"default_branch,omitempty"`
	Gitignores    string `json:"gitignores,omitempty"` // e.g. "Go,Python"
	License       string `json:"license,omitempty"`
	Readme        string `json:"readme,omitempty"`
	IssueLabels   string `json:"issue_labels,omitempty"`
}

// CreateOrgRepo creates a new repo under an organization.
// The caller's token must have the appropriate org permissions.
func (c *Client) CreateOrgRepo(org string, req CreateRepoReq) (*Repo, error) {
	var r Repo
	if err := c.do("POST", "/orgs/"+org+"/repos", req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// CreateUserRepo creates a repo under the caller (rare; PM uses CreateOrgRepo).
func (c *Client) CreateUserRepo(req CreateRepoReq) (*Repo, error) {
	var r Repo
	if err := c.do("POST", "/user/repos", req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *Client) GetRepo(repo string) (*Repo, error) {
	var r Repo
	if err := c.do("GET", "/repos/"+repo, nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

type EditRepoReq struct {
	Description   *string `json:"description,omitempty"`
	Website       *string `json:"website,omitempty"`
	DefaultBranch *string `json:"default_branch,omitempty"`
	Private       *bool   `json:"private,omitempty"`
	Archived      *bool   `json:"archived,omitempty"`
}

func (c *Client) EditRepo(repo string, req EditRepoReq) error {
	return c.do("PATCH", "/repos/"+repo, req, nil)
}

// AddCollaborator grants the user permission ("read"/"write"/"admin") on repo.
func (c *Client) AddCollaborator(repo, user, permission string) error {
	body := map[string]string{}
	if permission != "" {
		body["permission"] = permission
	}
	return c.do("PUT", fmt.Sprintf("/repos/%s/collaborators/%s", repo, user), body, nil)
}

type BranchProtectionReq struct {
	BranchName              string   `json:"branch_name"`
	EnablePush              bool     `json:"enable_push"`
	EnablePushWhitelist     bool     `json:"enable_push_whitelist,omitempty"`
	PushWhitelistUsernames  []string `json:"push_whitelist_usernames,omitempty"`
	RequiredApprovals       int64    `json:"required_approvals,omitempty"`
	BlockOnRejectedReviews  bool     `json:"block_on_rejected_reviews,omitempty"`
	BlockOnOfficialReview   bool     `json:"block_on_official_review_requests,omitempty"`
	BlockOnOutdatedBranch   bool     `json:"block_on_outdated_branch,omitempty"`
	DismissStaleApprovals   bool     `json:"dismiss_stale_approvals,omitempty"`
	RequireSignedCommits    bool     `json:"require_signed_commits,omitempty"`
}

func (c *Client) AddBranchProtection(repo string, req BranchProtectionReq) error {
	return c.do("POST", "/repos/"+repo+"/branch_protections", req, nil)
}

// --- Branches & releases ---

type createBranchReq struct {
	NewBranchName string `json:"new_branch_name"`
	OldBranchName string `json:"old_branch_name"`
}

// HasBranch returns true iff the named branch exists on the repo. Useful
// before issuing a Contents API write — the raw-file read endpoint silently
// falls back to the default branch when ref doesn't exist (Gitea 1.25.5
// quirk), so reading a file by ref is *not* a reliable existence test.
func (c *Client) HasBranch(repo, branch string) (bool, error) {
	if err := c.do("GET", "/repos/"+repo+"/branches/"+url.PathEscape(branch), nil, nil); err != nil {
		if isNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// CreateBranch forks newBranch from fromBranch on the server side.
// Used at repo bootstrap to fork `dev` from the auto-init `main`.
func (c *Client) CreateBranch(repo, newBranch, fromBranch string) error {
	return c.do("POST", "/repos/"+repo+"/branches",
		createBranchReq{NewBranchName: newBranch, OldBranchName: fromBranch}, nil)
}

type CreateReleaseReq struct {
	TagName         string `json:"tag_name"`
	TargetCommitish string `json:"target_commitish,omitempty"` // branch or sha
	Name            string `json:"name,omitempty"`
	Body            string `json:"body,omitempty"`
	Draft           bool   `json:"draft,omitempty"`
	Prerelease      bool   `json:"prerelease,omitempty"`
}

type Release struct {
	ID      int64  `json:"id"`
	TagName string `json:"tag_name"`
	Name    string `json:"name"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
}

func (c *Client) CreateRelease(repo string, req CreateReleaseReq) (*Release, error) {
	var r Release
	if err := c.do("POST", "/repos/"+repo+"/releases", req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// ReleaseAsset is the response shape from the release-assets endpoint.
type ReleaseAsset struct {
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// UploadReleaseAsset attaches a binary file to an existing release. Endpoint:
// POST /repos/{owner}/{repo}/releases/{id}/assets?name=<name> (multipart/form-data,
// field "attachment"). Used to ship installable artifacts (APK / AAB / .zip) so
// `releases/...` is more than just source code.
func (c *Client) UploadReleaseAsset(repo string, releaseID int64, name, mime string, data []byte) (*ReleaseAsset, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="attachment"; filename=%q`, name))
	if mime != "" {
		h.Set("Content-Type", mime)
	}
	part, err := w.CreatePart(h)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/repos/%s/releases/%d/assets?name=%s", repo, releaseID, url.QueryEscape(name))
	req, err := http.NewRequest("POST", c.apiURL(path), &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("gitea upload release asset %s: %d %s", path, resp.StatusCode, truncate(string(body), 300))
	}
	var asset ReleaseAsset
	if err := json.Unmarshal(body, &asset); err != nil {
		return nil, fmt.Errorf("gitea upload release asset %s: decode: %w", path, err)
	}
	return &asset, nil
}

// --- Raw file IO (used for managed-repos.yaml + memory files) ---

// GetRawFile returns the file bytes from a branch. ref="" means default branch.
// Returns (nil, nil) for 404.
func (c *Client) GetRawFile(repo, ref, path string) ([]byte, error) {
	q := ""
	if ref != "" {
		q = "?ref=" + url.QueryEscape(ref)
	}
	// raw endpoint streams the literal file
	req := "/repos/" + repo + "/raw/" + escapePath(path) + q
	var raw []byte
	if err := c.doRaw("GET", req, &raw); err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return raw, nil
}

// GetFileMeta fetches the JSON metadata (including sha needed for updates).
type fileMeta struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	SHA     string `json:"sha"`
	Type    string `json:"type"`
	Size    int64  `json:"size"`
}

func (c *Client) GetFileMeta(repo, ref, path string) (*fileMeta, error) {
	q := ""
	if ref != "" {
		q = "?ref=" + url.QueryEscape(ref)
	}
	var m fileMeta
	if err := c.do("GET", "/repos/"+repo+"/contents/"+escapePath(path)+q, nil, &m); err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &m, nil
}

type putFileReq struct {
	Message    string `json:"message"`
	Content    string `json:"content"`     // base64
	BranchName string `json:"branch,omitempty"`
	SHA        string `json:"sha,omitempty"` // for update; omit for create
	Author struct {
		Name  string `json:"name,omitempty"`
		Email string `json:"email,omitempty"`
	} `json:"author,omitempty"`
}

// PutFile creates or updates a file at path. If the file exists, GetFileMeta is
// called to fetch the current sha (Gitea requires sha for updates).
func (c *Client) PutFile(repo, branch, path, message string, content []byte) error {
	if branch == "" {
		branch = "main"
	}
	meta, err := c.GetFileMeta(repo, branch, path)
	if err != nil {
		return err
	}
	body := putFileReq{
		Message:    message,
		Content:    base64.StdEncoding.EncodeToString(content),
		BranchName: branch,
	}
	method := "POST"
	if meta != nil {
		body.SHA = meta.SHA
		method = "PUT"
	}
	return c.do(method, "/repos/"+repo+"/contents/"+escapePath(path), body, nil)
}

// FileOp is one entry in a batch contents change. For a "create" the sha must
// be empty; for "update" it must hold the file's current sha (use GetFileMeta).
type FileOp struct {
	Operation string `json:"operation"` // "create" | "update" | "delete"
	Path      string `json:"path"`
	Content   string `json:"content,omitempty"` // base64; required for create/update
	SHA       string `json:"sha,omitempty"`     // required for update/delete
}

type changeFilesReq struct {
	Branch    string   `json:"branch,omitempty"`
	NewBranch string   `json:"new_branch,omitempty"`
	Message   string   `json:"message"`
	Files     []FileOp `json:"files"`
}

// NewFileOp builds a "create" op (caller-friendly: takes raw bytes, base64-encodes).
func NewFileOp(path string, content []byte) FileOp {
	return FileOp{Operation: "create", Path: path, Content: base64.StdEncoding.EncodeToString(content)}
}

// UpdateFileOp builds an "update" op (sha required from GetFileMeta).
func UpdateFileOp(path string, content []byte, sha string) FileOp {
	return FileOp{Operation: "update", Path: path, Content: base64.StdEncoding.EncodeToString(content), SHA: sha}
}

// PutFiles applies multiple file ops in a single commit via Gitea's batch
// contents API (POST /repos/{repo}/contents, available in Gitea 1.20+).
// No-op (returns nil) when ops is empty.
func (c *Client) PutFiles(repo, branch, message string, ops []FileOp) error {
	if len(ops) == 0 {
		return nil
	}
	if branch == "" {
		branch = "main"
	}
	return c.do("POST", "/repos/"+repo+"/contents",
		changeFilesReq{Branch: branch, Message: message, Files: ops}, nil)
}

// --- helpers ---

func escapePath(p string) string {
	// Gitea accepts URL-escaped path segments; keep slashes literal.
	parts := []byte{}
	last := 0
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			parts = append(parts, []byte(url.PathEscape(p[last:i]))...)
			parts = append(parts, '/')
			last = i + 1
		}
	}
	parts = append(parts, []byte(url.PathEscape(p[last:]))...)
	return string(parts)
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	return containsAny(err.Error(), []string{": 404 ", " 404 "})
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if indexOf(s, sub) >= 0 {
			return true
		}
	}
	return false
}

func indexOf(s, sub string) int {
	n, m := len(s), len(sub)
	if m == 0 {
		return 0
	}
	for i := 0; i+m <= n; i++ {
		if s[i:i+m] == sub {
			return i
		}
	}
	return -1
}
