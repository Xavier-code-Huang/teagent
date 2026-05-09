// Package webhook is the inbound HTTP endpoint that turns Gitea events into
// agent wake-ups. It does not perform any business logic — it parses events,
// computes which roles care, and pings Manager.WakeRole. The agent's tick
// closure (in internal/agent) is the only place that touches Gitea state.
//
// Loss is acceptable: every agent still has a fallback time tick, so a missed
// or rejected webhook just delays a transition by one tick.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	tlog "teagent/internal/log"
)

// Waker is the subset of *agent.Manager that webhook needs. Defined as an
// interface so the handler is trivially testable without spinning up agents.
type Waker interface {
	WakeRole(role string)
}

type Server struct {
	mgr        Waker
	addr       string
	path       string
	secret     string
	meta       string // meta repo full_name (owner/name) — affects routing for "issues opened"
	srv        *http.Server
	statusDeps StatusDeps
	statusCfg  StatusConfig
	loadStats  *loadStats
}

func New(mgr Waker, addr, path, secret, metaRepo string) *Server {
	if path == "" {
		path = "/gitea/webhook"
	}
	return &Server{mgr: mgr, addr: addr, path: path, secret: secret, meta: metaRepo}
}

// WithStatus enables the read-only status page at "/" plus the JSON
// endpoints under "/api/". Optional — webhook keeps working without it.
func (s *Server) WithStatus(deps StatusDeps, cfg StatusConfig) *Server {
	s.statusDeps = deps
	s.statusCfg = cfg
	if cfg.LogDir != "" {
		s.loadStats = newLoadStats(cfg.LogDir)
	}
	return s
}

// Run starts the HTTP server and blocks until ctx is canceled. Returns
// http.ErrServerClosed on clean shutdown.
func (s *Server) Run(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc(s.path, s.handle)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	if s.statusDeps != nil {
		mux.HandleFunc("/", s.handleIndex)
		mux.HandleFunc("/api/status", s.handleAPIStatus)
		mux.HandleFunc("/api/load", s.handleAPILoad)
	}
	s.srv = &http.Server{
		Addr:              s.addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	tlog.Infof("webhook", "listening %s path=%s", s.addr, s.path)
	errCh := make(chan error, 1)
	go func() { errCh <- s.srv.ListenAndServe() }()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(shutCtx)
		return http.ErrServerClosed
	case err := <-errCh:
		return err
	}
}

// minimal subsets of Gitea's event payloads — only the fields we route on.
type eventEnvelope struct {
	Action     string `json:"action"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Issue *struct {
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	} `json:"issue"`
	Label *struct {
		Name string `json:"name"`
	} `json:"label"`
	// Status event payload: top-level `state` is "pending"/"success"/
	// "failure"/"error". Used to wake SA on CI completion.
	State string `json:"state"`
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	if !s.verify(r, body) {
		tlog.Warnf("webhook", "bad signature from %s event=%s", r.RemoteAddr, r.Header.Get("X-Gitea-Event"))
		http.Error(w, "signature", http.StatusUnauthorized)
		return
	}
	event := r.Header.Get("X-Gitea-Event")
	roles, why := s.route(event, body)
	for _, role := range roles {
		s.mgr.WakeRole(role)
	}
	tlog.Infof("webhook", "event=%s -> wake=%v (%s)", event, roles, why)
	w.WriteHeader(http.StatusOK)
}

// verify returns true if the request carries a valid HMAC-SHA256 signature
// over the raw body using the configured secret. Empty secret always fails.
func (s *Server) verify(r *http.Request, body []byte) bool {
	if s.secret == "" {
		return false
	}
	got := r.Header.Get("X-Gitea-Signature")
	if got == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(s.secret))
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	// Constant-time compare on bytes of equal length.
	if len(got) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// route returns the roles to wake for this event, plus a short reason string
// (for logs). Unknown events return an empty role list — they're ack'd silently.
func (s *Server) route(event string, body []byte) ([]string, string) {
	var ev eventEnvelope
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, "decode error"
	}
	repo := ev.Repository.FullName

	switch event {
	case "issues":
		// labeled / opened / reopened / edited
		switch ev.Action {
		case "opened", "reopened":
			if repo == s.meta {
				return []string{"pm"}, "issue opened in meta repo -> pm"
			}
			return []string{"sa", "pm"}, "issue opened in managed repo -> sa+pm"
		case "labeled":
			if ev.Label == nil {
				return []string{"pm"}, "labeled (no label payload)"
			}
			roles := rolesForLabel(ev.Label.Name)
			if len(roles) == 0 {
				return nil, "labeled with unknown label " + ev.Label.Name
			}
			return roles, "label=" + ev.Label.Name
		case "label_updated":
			// Gitea fires this when a human (or our agents) adds/removes
			// labels on an existing issue via the UI/API. The payload has
			// no `label` field telling us *which* label changed — only
			// the full current set on `issue.labels`. Best approach:
			// wake every role that owns any of the current labels.
			// Without this branch, manually adding pm-confirm /
			// need-redesign / etc to an open issue silently does nothing
			// until the next periodic role tick.
			if ev.Issue == nil {
				return nil, "label_updated (no issue payload)"
			}
			var roles []string
			for _, l := range ev.Issue.Labels {
				for _, r := range rolesForLabel(l.Name) {
					if !contains(roles, r) {
						roles = append(roles, r)
					}
				}
			}
			if len(roles) == 0 {
				return nil, "label_updated (no routed labels on issue)"
			}
			names := make([]string, 0, len(ev.Issue.Labels))
			for _, l := range ev.Issue.Labels {
				names = append(names, l.Name)
			}
			return roles, "label_updated -> labels=" + strings.Join(names, ",")
		}
		return nil, "issues action " + ev.Action + " ignored"
	case "issue_comment":
		// Wake whichever role currently "owns" the issue (by its labels) plus PM.
		var roles []string
		if ev.Issue != nil {
			for _, l := range ev.Issue.Labels {
				for _, r := range rolesForLabel(l.Name) {
					if !contains(roles, r) {
						roles = append(roles, r)
					}
				}
			}
		}
		if !contains(roles, "pm") {
			roles = append(roles, "pm")
		}
		return roles, "comment on labeled issue"
	case "pull_request":
		switch ev.Action {
		case "opened", "reopened", "synchronized", "edited":
			return []string{"sa", "pm"}, "pr " + ev.Action
		case "closed":
			return []string{"pm"}, "pr closed"
		}
		return nil, "pr action " + ev.Action + " ignored"
	case "pull_request_review", "pull_request_approved", "pull_request_rejected", "pull_request_comment":
		// Gitea splits PR review notifications into three concrete event
		// types (approved/rejected/comment); `pull_request_review` is
		// listed here too because some versions / installer paths use
		// the unified name. All four wake the same roles.
		return []string{"pm", "sa"}, "pr review " + event
	case "push":
		return []string{"pm"}, "push"
	case "status":
		// Commit status changed (Gitea Actions completion is the common
		// trigger). Pending = no-op; success/failure unblock SA review;
		// success additionally lets PM re-evaluate auto-merge.
		switch ev.State {
		case "success":
			return []string{"pm", "sa"}, "status state=success"
		case "failure", "error":
			return []string{"sa"}, "status state=" + ev.State
		}
		return nil, "status state=" + ev.State + " ignored"
	}
	return nil, "event ignored"
}

// rolesForLabel maps a label name to the role(s) that handle it. Mirrors the
// label state machine documented in the role prompts.
func rolesForLabel(label string) []string {
	switch strings.ToLower(label) {
	case "need-analysis":
		return []string{"sa"}
	case "ready-dev":
		return []string{"dev"}
	case "need-review":
		return []string{"sa"}
	case "release-qa":
		return []string{"qa"}
	case "release-qa-passed", "release-qa-failed":
		return []string{"pm"}
	case "kind/bug":
		return []string{"sa"}
	case "qa-env-setup":
		return []string{"qa"}
	case "env-ready":
		return []string{"pm"}
	case "need-human":
		return []string{"pm"}
	case "kind/readme":
		return []string{"pm"}
	case "need-redesign":
		return []string{"sa"}
	case "confirm":
		// Unified user-confirmation signal: PM uses it for inbox build-repo
		// confirm, SA uses it for DESIGN.md confirm-before-split.
		return []string{"pm", "sa"}
	case "approved", "escalation", "inbox-needs-user":
		return []string{"pm"}
	}
	return nil
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

// IsServerClosed lets callers distinguish a clean shutdown from a real error.
func IsServerClosed(err error) bool { return errors.Is(err, http.ErrServerClosed) }
