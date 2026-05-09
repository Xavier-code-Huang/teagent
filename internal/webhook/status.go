package webhook

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed status.html
var statusHTML []byte

// StatusDeps is the read-only surface the status page needs from the agent
// manager. *agent.Manager satisfies this naturally.
type StatusDeps interface {
	Agents() []AgentInfo
	ActiveRepos() []string
}

// AgentInfo is a flat view of one agent for the status page (and a
// decoupling layer so internal/webhook does not import internal/agent).
type AgentInfo struct {
	Name     string        `json:"name"`
	Role     string        `json:"role"`
	Interval time.Duration `json:"-"`
	LLM      string        `json:"llm"`
}

// StatusConfig wires filesystem paths and meta info into the status page.
type StatusConfig struct {
	StateDir string
	LogDir   string
	MetaRepo string
}

type agentStatus struct {
	Name          string `json:"name"`
	Role          string `json:"role"`
	IntervalSec   int    `json:"interval_sec"`
	LLM           string `json:"llm"`
	HeartbeatUnix int64  `json:"heartbeat_unix"`  // 0 if missing
	CooldownUntil int64  `json:"cooldown_until"`  // 0 if not in cooldown
	LastLogLine   string `json:"last_log_line"`
	Health        string `json:"health"` // green | yellow | red | unknown
}

type statusResp struct {
	ServerTime  int64         `json:"server_time"`
	MetaRepo    string        `json:"meta_repo"`
	ActiveRepos []string      `json:"active_repos"`
	Agents      []agentStatus `json:"agents"`
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(statusHTML)
}

func (s *Server) handleAPIStatus(w http.ResponseWriter, r *http.Request) {
	if s.statusDeps == nil {
		http.Error(w, "status deps unavailable", http.StatusInternalServerError)
		return
	}
	now := time.Now()
	infos := s.statusDeps.Agents()
	out := statusResp{
		ServerTime:  now.Unix(),
		MetaRepo:    s.statusCfg.MetaRepo,
		ActiveRepos: s.statusDeps.ActiveRepos(),
		Agents:      make([]agentStatus, 0, len(infos)),
	}
	logFile := filepath.Join(s.statusCfg.LogDir, now.Format("2006-01-02")+".log")
	tags := make([]string, 0, len(infos))
	for _, a := range infos {
		tags = append(tags, a.Name)
	}
	lastLines := tailLastLines(logFile, tags)
	for _, a := range infos {
		hb := readHeartbeat(s.statusCfg.StateDir, a.Name)
		cd := readCooldown(s.statusCfg.StateDir, a.Name)
		health := "unknown"
		switch {
		case !cd.IsZero() && now.Before(cd):
			health = "red"
		case hb.IsZero():
			health = "unknown"
		case now.Sub(hb) <= 2*a.Interval+30*time.Second:
			health = "green"
		default:
			health = "yellow"
		}
		out.Agents = append(out.Agents, agentStatus{
			Name:          a.Name,
			Role:          a.Role,
			IntervalSec:   int(a.Interval / time.Second),
			LLM:           a.LLM,
			HeartbeatUnix: tsOrZero(hb),
			CooldownUntil: tsOrZero(cd),
			LastLogLine:   lastLines[a.Name],
			Health:        health,
		})
	}
	writeJSON(w, out)
}

func (s *Server) handleAPILoad(w http.ResponseWriter, r *http.Request) {
	if s.loadStats == nil || s.statusDeps == nil {
		http.Error(w, "status deps unavailable", http.StatusInternalServerError)
		return
	}
	rng := LoadRange(r.URL.Query().Get("range"))
	switch rng {
	case RangeDay, RangeWeek, RangeMonth:
	default:
		rng = RangeDay
	}
	infos := s.statusDeps.Agents()
	tags := make([]string, 0, len(infos))
	for _, a := range infos {
		tags = append(tags, a.Name)
	}
	res := s.loadStats.compute(rng, tags, time.Now())
	writeJSON(w, res)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// readHeartbeat returns the agent's last tick time. The agent loop writes
// the file at every tick start (truncate + write unix seconds), so we use
// the file's content rather than mtime to stay aligned with what the agent
// itself considers "live".
func readHeartbeat(stateDir, name string) time.Time {
	data, err := os.ReadFile(filepath.Join(stateDir, "heartbeat_"+name))
	if err != nil {
		return time.Time{}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || n == 0 {
		return time.Time{}
	}
	return time.Unix(n, 0)
}

func readCooldown(stateDir, name string) time.Time {
	data, err := os.ReadFile(filepath.Join(stateDir, "cooldown_"+name))
	if err != nil {
		return time.Time{}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || n == 0 {
		return time.Time{}
	}
	return time.Unix(n, 0)
}

func tsOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// tailLastLines reads the log file once and returns the last log line for
// each requested tag (truncated to ~240 chars).
func tailLastLines(path string, tags []string) map[string]string {
	out := map[string]string{}
	for _, t := range tags {
		out[t] = ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	// Walk lines bottom-up. Once every tag is filled, stop early.
	lines := strings.Split(string(data), "\n")
	remaining := len(tags)
	for i := len(lines) - 1; i >= 0 && remaining > 0; i-- {
		line := lines[i]
		if len(line) < 21 || line[20] != '[' {
			continue
		}
		close := strings.IndexByte(line[21:], ']')
		if close < 0 {
			continue
		}
		tag := line[21 : 21+close]
		if cur, ok := out[tag]; ok && cur == "" {
			s := line
			if len(s) > 240 {
				s = s[:240] + "…"
			}
			out[tag] = s
			remaining--
		}
	}
	return out
}
