package git

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Workspace is a per-agent local checkout area: <root>/<agent>/<owner>/<repo>.
type Workspace struct {
	Root     string // e.g. .../repos
	Agent    string
	SSHKey   string // path to ssh private key; "" means fall back to HTTPSToken
	Author   string // "Name <email>"
	SSHHost  string // gitea ssh host, used for SSH URL
	// HTTPS fallback (read-only-friendly): when SSHKey is empty and HTTPSURL+
	// HTTPSToken are set, clone via https://<user>:<token>@host/owner/repo.git.
	// Used by SA/QA — they don't push, so no need to provision an SSH key.
	HTTPSURL   string // e.g. https://gitea.example.com (no trailing slash)
	HTTPSUser  string // gitea username
	HTTPSToken string // gitea API token
}

func New(root, agent, sshKey, author, sshHost string) *Workspace {
	return &Workspace{Root: root, Agent: agent, SSHKey: sshKey, Author: author, SSHHost: sshHost}
}

// RepoDir returns the local checkout path for owner/name.
func (w *Workspace) RepoDir(repo string) string {
	parts := strings.SplitN(repo, "/", 2)
	owner, name := parts[0], parts[1]
	return filepath.Join(w.Root, w.Agent, owner, name)
}

// SSHURL returns build@<host>:<owner>/<name>.git
func (w *Workspace) SSHURL(repo string) string {
	host := w.SSHHost
	if host == "" {
		host = "git"
	}
	return "build@" + host + ":" + repo + ".git"
}

// cloneURL picks SSH or HTTPS based on what's been configured. SSH wins
// whenever a key is set (dev pushes); otherwise fall back to HTTPS+token
// (SA/QA, read-only).
func (w *Workspace) cloneURL(repo string) string {
	if w.SSHKey == "" && w.HTTPSURL != "" && w.HTTPSToken != "" {
		// strip scheme://
		u := w.HTTPSURL
		scheme := "https://"
		if strings.HasPrefix(u, "http://") {
			scheme = "http://"
			u = strings.TrimPrefix(u, "http://")
		} else {
			u = strings.TrimPrefix(u, "https://")
		}
		u = strings.TrimRight(u, "/")
		return scheme + w.HTTPSUser + ":" + w.HTTPSToken + "@" + u + "/" + repo + ".git"
	}
	return w.SSHURL(repo)
}

func (w *Workspace) gitEnv() []string {
	env := os.Environ()
	if w.SSHKey != "" {
		env = append(env, "GIT_SSH_COMMAND=ssh -i "+w.SSHKey+" -o StrictHostKeyChecking=accept-new -o IdentitiesOnly=yes")
	}
	if w.Author != "" {
		// "Name <email>"
		// crude split
		open := strings.Index(w.Author, "<")
		close := strings.Index(w.Author, ">")
		if open > 0 && close > open {
			name := strings.TrimSpace(w.Author[:open])
			email := strings.TrimSpace(w.Author[open+1 : close])
			env = append(env,
				"GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email,
				"GIT_COMMITTER_NAME="+name, "GIT_COMMITTER_EMAIL="+email,
			)
		}
	}
	return env
}

func (w *Workspace) run(ctx context.Context, dir string, args ...string) (string, error) {
	c, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(c, "git", args...)
	cmd.Dir = dir
	cmd.Env = w.gitEnv()
	var so, se bytes.Buffer
	cmd.Stdout = &so
	cmd.Stderr = &se
	if err := cmd.Run(); err != nil {
		return so.String(), fmt.Errorf("git %s (cwd=%s): %v: %s", strings.Join(args, " "), dir, err, se.String())
	}
	return so.String(), nil
}

// EnsureClone makes sure repo is cloned and base branch is up-to-date. Returns repo dir.
func (w *Workspace) EnsureClone(ctx context.Context, repo, base string) (string, error) {
	dir := w.RepoDir(repo)
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return "", err
		}
		if _, err := w.run(ctx, filepath.Dir(dir), "clone", w.cloneURL(repo), filepath.Base(dir)); err != nil {
			return "", err
		}
	} else {
		if _, err := w.run(ctx, dir, "fetch", "--prune", "origin"); err != nil {
			return "", err
		}
	}
	if base != "" {
		if _, err := w.run(ctx, dir, "checkout", base); err != nil {
			return "", err
		}
		if _, err := w.run(ctx, dir, "reset", "--hard", "origin/"+base); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// CheckoutPRHead fetches the PR head sha into a detached HEAD checkout.
func (w *Workspace) CheckoutPRHead(ctx context.Context, repo, headRef, headSha string) (string, error) {
	dir, err := w.EnsureClone(ctx, repo, "")
	if err != nil {
		return "", err
	}
	if _, err := w.run(ctx, dir, "fetch", "origin", "+refs/pull/*/head:refs/remotes/origin/pr/*"); err != nil {
		// Some Gitea versions expose PR refs differently; fall back to branch fetch.
		if _, err2 := w.run(ctx, dir, "fetch", "origin", headRef); err2 != nil {
			return "", err
		}
	}
	if _, err := w.run(ctx, dir, "checkout", "--detach", headSha); err != nil {
		return "", err
	}
	return dir, nil
}

// Diff returns `git diff base...HEAD`.
func (w *Workspace) Diff(ctx context.Context, dir, base string) (string, error) {
	return w.run(ctx, dir, "diff", base+"...HEAD")
}

// Log returns `git log base..HEAD --pretty=...`.
func (w *Workspace) Log(ctx context.Context, dir, base, format string) (string, error) {
	if format == "" {
		format = "%H%n%an <%ae>%n%s%n%b%n----"
	}
	return w.run(ctx, dir, "log", base+"..HEAD", "--pretty=format:"+format)
}

// CreateBranch from base, checks it out.
func (w *Workspace) CreateBranch(ctx context.Context, dir, branch, base string) error {
	_, err := w.run(ctx, dir, "checkout", "-B", branch, base)
	return err
}

// CommitAll stages and commits with the given message. Returns false if nothing to commit.
func (w *Workspace) CommitAll(ctx context.Context, dir, msg string) (bool, error) {
	if _, err := w.run(ctx, dir, "add", "-A"); err != nil {
		return false, err
	}
	// detect dirty
	out, err := w.run(ctx, dir, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(out) == "" {
		return false, nil
	}
	if _, err := w.run(ctx, dir, "commit", "-m", msg); err != nil {
		return false, err
	}
	return true, nil
}

// Push pushes branch to origin (force-with-lease for safety).
//
// Pre-fetches the remote branch so `--force-with-lease` compares against the
// real current ref, not a stale `refs/remotes/origin/<branch>` cached from a
// previous tick. Without this, the same Dev's consecutive reworks fail with
// "stale info" because nothing in the workflow had refreshed the lease ref
// since the last push. A genuine two-Dev race still loses the lease check
// safely — that's the documented "competition loser gives up" semantics.
//
// Fetch errors (branch absent on remote yet, transient net glitch) are
// non-fatal: push proceeds with whatever the local cache has.
func (w *Workspace) Push(ctx context.Context, dir, branch string) error {
	_, _ = w.run(ctx, dir, "fetch", "origin", branch)
	_, err := w.run(ctx, dir, "push", "--force-with-lease", "origin", branch)
	return err
}

// PinBranch defensively re-pins HEAD onto `branch` (created from `base` if
// missing), preserving any uncommitted working-tree edits. Use this after
// running an LLM that may have done unauthorized `git checkout -b` or
// `git branch` — Claude (with bypassPermissions) can switch branches even
// though the prompt forbids it, leaving HEAD on a renegade ref that the
// subsequent push targets the wrong name. With PinBranch we always commit
// the LLM's working-tree state to the right branch.
//
// Returns the previous branch name (empty if it was already `branch` or
// detached) so the caller can log a warning when the LLM violated the rule.
//
// Trade-off: if the LLM did commit on a side branch, those commits are
// lost (only file-level working-tree edits carry forward). Acceptable
// because the prompt forbids commits; this is belt-and-suspenders.
func (w *Workspace) PinBranch(ctx context.Context, dir, branch, base string) (prevBranch string, err error) {
	out, _ := w.run(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	cur := strings.TrimSpace(out)
	if cur == branch {
		cur = ""
	}

	// Stash uncommitted + untracked so checkout -B doesn't refuse on conflict
	// or lose untracked files.
	stashed := false
	if so, err := w.run(ctx, dir, "stash", "push", "--include-untracked", "-m", "teagent-pin-branch"); err == nil {
		if !strings.Contains(so, "No local changes to save") {
			stashed = true
		}
	}
	if _, err := w.run(ctx, dir, "checkout", "-B", branch, base); err != nil {
		if stashed {
			_, _ = w.run(ctx, dir, "stash", "pop")
		}
		return cur, err
	}
	if stashed {
		if _, err := w.run(ctx, dir, "stash", "pop"); err != nil {
			return cur, err
		}
	}
	return cur, nil
}

// CurrentSHA returns HEAD sha of dir.
func (w *Workspace) CurrentSHA(ctx context.Context, dir string) (string, error) {
	out, err := w.run(ctx, dir, "rev-parse", "HEAD")
	return strings.TrimSpace(out), err
}
