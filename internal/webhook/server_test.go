package webhook

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
)

type fakeWaker struct {
	mu    sync.Mutex
	roles []string
}

func (f *fakeWaker) WakeRole(r string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roles = append(f.roles, r)
}
func (f *fakeWaker) sortedRoles() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string{}, f.roles...)
	sort.Strings(out)
	return out
}

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func post(t *testing.T, s *Server, event string, sig string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, s.path, bytes.NewReader(body))
	r.Header.Set("X-Gitea-Event", event)
	if sig != "" {
		r.Header.Set("X-Gitea-Signature", sig)
	}
	w := httptest.NewRecorder()
	s.handle(w, r)
	return w
}

func TestVerify_BadSig(t *testing.T) {
	w := &fakeWaker{}
	s := New(w, ":0", "/hook", "topsecret", "AI/teagent")
	body := []byte(`{"action":"opened","repository":{"full_name":"AI/teagent"}}`)
	rec := post(t, s, "issues", "deadbeef", body)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	if len(w.roles) != 0 {
		t.Fatalf("no wakes expected on bad sig, got %v", w.roles)
	}
}

func TestRoute_IssueOpenedMeta(t *testing.T) {
	w := &fakeWaker{}
	secret := "s"
	s := New(w, ":0", "/hook", secret, "AI/teagent")
	body := []byte(`{"action":"opened","repository":{"full_name":"AI/teagent"}}`)
	rec := post(t, s, "issues", sign(secret, body), body)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	got := w.sortedRoles()
	want := []string{"pm"}
	if !equal(got, want) {
		t.Fatalf("want %v got %v", want, got)
	}
}

func TestRoute_IssueOpenedManaged(t *testing.T) {
	w := &fakeWaker{}
	secret := "s"
	s := New(w, ":0", "/hook", secret, "AI/teagent")
	body := []byte(`{"action":"opened","repository":{"full_name":"AI/test"}}`)
	post(t, s, "issues", sign(secret, body), body)
	got := w.sortedRoles()
	want := []string{"pm", "sa"}
	if !equal(got, want) {
		t.Fatalf("want %v got %v", want, got)
	}
}

func TestRoute_IssueLabeled(t *testing.T) {
	cases := []struct {
		label string
		want  []string
	}{
		{"need-analysis", []string{"sa"}},
		{"ready-dev", []string{"dev"}},
		{"need-review", []string{"sa"}},
		{"release-qa", []string{"qa"}},
		{"release-qa-passed", []string{"pm"}},
		{"kind/bug", []string{"sa"}},
		{"escalation", []string{"pm"}},
	}
	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			w := &fakeWaker{}
			secret := "s"
			s := New(w, ":0", "/hook", secret, "AI/teagent")
			body := []byte(`{"action":"labeled","repository":{"full_name":"AI/test"},"label":{"name":"` + c.label + `"}}`)
			post(t, s, "issues", sign(secret, body), body)
			got := w.sortedRoles()
			if !equal(got, c.want) {
				t.Fatalf("label=%s want %v got %v", c.label, c.want, got)
			}
		})
	}
}

func TestRoute_PullRequestOpened(t *testing.T) {
	w := &fakeWaker{}
	secret := "s"
	s := New(w, ":0", "/hook", secret, "AI/teagent")
	body := []byte(`{"action":"opened","repository":{"full_name":"AI/test"}}`)
	post(t, s, "pull_request", sign(secret, body), body)
	got := w.sortedRoles()
	want := []string{"pm", "sa"}
	if !equal(got, want) {
		t.Fatalf("want %v got %v", want, got)
	}
}

func TestRoute_Status(t *testing.T) {
	cases := []struct {
		state string
		want  []string
	}{
		{"pending", nil},
		{"success", []string{"pm", "sa"}},
		{"failure", []string{"sa"}},
		{"error", []string{"sa"}},
	}
	for _, c := range cases {
		t.Run(c.state, func(t *testing.T) {
			w := &fakeWaker{}
			secret := "s"
			s := New(w, ":0", "/hook", secret, "AI/teagent")
			body := []byte(`{"state":"` + c.state + `","repository":{"full_name":"AI/test"}}`)
			rec := post(t, s, "status", sign(secret, body), body)
			if rec.Code != 200 {
				t.Fatalf("expected 200, got %d", rec.Code)
			}
			got := w.sortedRoles()
			if len(c.want) == 0 {
				if len(got) != 0 {
					t.Fatalf("state=%s: expected no wake, got %v", c.state, got)
				}
				return
			}
			if !equal(got, c.want) {
				t.Fatalf("state=%s: want %v got %v", c.state, c.want, got)
			}
		})
	}
}

func TestRoute_UnknownEventIgnored(t *testing.T) {
	w := &fakeWaker{}
	secret := "s"
	s := New(w, ":0", "/hook", secret, "AI/teagent")
	body := []byte(`{}`)
	rec := post(t, s, "release", sign(secret, body), body)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if len(w.roles) != 0 {
		t.Fatalf("no wakes expected, got %v", w.roles)
	}
}

func TestVerify_EmptySecretRejects(t *testing.T) {
	w := &fakeWaker{}
	s := New(w, ":0", "/hook", "", "AI/teagent")
	body := []byte(`{}`)
	rec := post(t, s, "issues", sign("anything", body), body)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with empty secret, got %d", rec.Code)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
