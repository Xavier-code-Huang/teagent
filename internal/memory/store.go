package memory

import (
	"context"
	"strings"
	"sync"

	"teagent/internal/config"
	"teagent/internal/gitea"
	tlog "teagent/internal/log"
)

// Store holds per-agent long-term memory. The text is fetched from the meta
// repo (e.g. AI/teagent) at startup and after PM rewrites it.
type Store struct {
	mu       sync.RWMutex
	text     map[string]string // agent name -> concatenated agent + role memory
	metaRepo string
	gc       *gitea.Client
}

// New: gc is any client with read access to metaRepo (typically PM's).
func New(metaRepo string, gc *gitea.Client) *Store {
	return &Store{text: map[string]string{}, metaRepo: metaRepo, gc: gc}
}

// Refresh re-fetches memory for each agent from the meta repo.
// Missing files are treated as empty (no error).
func (s *Store) Refresh(ctx context.Context, agents []config.Agent) error {
	out := map[string]string{}
	for _, a := range agents {
		var b strings.Builder
		// agents/<name>.md
		if data, err := s.gc.GetRawFile(s.metaRepo, "", "agents/"+a.Name+".md"); err != nil {
			tlog.Warnf("memory", "fetch agents/%s.md: %v", a.Name, err)
		} else if len(data) > 0 {
			b.WriteString("## Long-term memory for agent ")
			b.WriteString(a.Name)
			b.WriteString("\n\n")
			b.Write(data)
			b.WriteString("\n\n")
		}
		// roles/<role>.md
		if data, err := s.gc.GetRawFile(s.metaRepo, "", "roles/"+a.Role+".md"); err != nil {
			tlog.Warnf("memory", "fetch roles/%s.md: %v", a.Role, err)
		} else if len(data) > 0 {
			b.WriteString("## Role-level guidelines for ")
			b.WriteString(a.Role)
			b.WriteString("\n\n")
			b.Write(data)
			b.WriteString("\n\n")
		}
		text := strings.TrimSpace(b.String())
		out[a.Name] = text
		tlog.Infof("memory", "loaded %s: %d bytes", a.Name, len(text))
	}
	s.mu.Lock()
	s.text = out
	s.mu.Unlock()
	return nil
}

func (s *Store) Get(agent string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.text[agent]
}

// Sizes returns a per-agent byte count snapshot (for doctor output).
func (s *Store) Sizes() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]int, len(s.text))
	for k, v := range s.text {
		out[k] = len(v)
	}
	return out
}
