package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"teagent/internal/config"
	tlog "teagent/internal/log"
)

// Runner wraps claude/gemini CLI invocation for a single agent.
type Runner struct {
	agent     *config.Agent
	llmCfg    *config.LLM
	promptDir string

	envOnce sync.Once
	envText string
}

func New(agent *config.Agent, llmCfg *config.LLM, promptDir string) (*Runner, error) {
	if _, err := exec.LookPath(claudeBin(llmCfg, agent)); err != nil && agent.LLM == "claude" {
		return nil, fmt.Errorf("agent %s: claude binary not found: %w", agent.Name, err)
	}
	return &Runner{agent: agent, llmCfg: llmCfg, promptDir: promptDir}, nil
}

func claudeBin(c *config.LLM, a *config.Agent) string {
	if a.LLM == "gemini" {
		return c.GeminiBin
	}
	return c.ClaudeBin
}

// LoadPrompt reads prompts/<name>.md, optionally substituting {{key}} tokens from vars.
//
// `{{ENVIRONMENT}}` is stripped from the user prompt: callers inject the
// shared `_environment.md` content into the system prompt instead (see
// Deps.CallOpts in internal/agent/agent.go), so it benefits from Anthropic
// prompt caching across calls. Caller-supplied vars still win over reserved
// keys.
func (r *Runner) LoadPrompt(name string, vars map[string]string) (string, error) {
	p := filepath.Join(r.promptDir, name+".md")
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	out := strings.ReplaceAll(string(b), "{{ENVIRONMENT}}", "")
	for k, v := range vars {
		out = strings.ReplaceAll(out, "{{"+k+"}}", v)
	}
	return out, nil
}

// Environment returns the trimmed contents of prompts/_environment.md, or "" if
// the file is missing. Cached on first read since the file is static at runtime.
func (r *Runner) Environment() string {
	r.envOnce.Do(func() {
		b, err := os.ReadFile(filepath.Join(r.promptDir, "_environment.md"))
		if err == nil {
			r.envText = strings.TrimSpace(string(b))
		}
	})
	return r.envText
}

// CallOpts controls a single LLM run.
type CallOpts struct {
	WorkDir      string            // cd to this dir; safer for code-touching prompts
	OutputFormat string            // "json" | "text" (default "json")
	JSONSchema   string            // optional schema string for --json-schema
	MaxBudget    string            // e.g. "1.50" → --max-budget-usd 1.50
	PermissionMode string          // bypassPermissions | acceptEdits | default | dontAsk
	// Model overrides the claude CLI's default model just for this call. Empty
	// = inherit the user's claude default (typically Opus). Use the per-prompt
	// classification: heavy reasoning / writing → leave empty; short
	// classification / template fill / mechanical inference → set to a Haiku
	// id like "claude-haiku-4-5" to free up rate limit on subscription plans
	// without slowing the heavy callsites.
	Model        string
	ExtraArgs    []string
	Env          map[string]string
	Stdin        string            // user prompt
	SystemPrompt string            // optional --system-prompt
}

// Call runs the configured CLI and returns (rawStdout, envelope, error).
//
// On any failure (non-zero exit, malformed JSON, envelope.is_error), it returns
// ErrCooldown wrapped — callers (the agent loop) translate that into a cooldown.
func (r *Runner) Call(ctx context.Context, opts CallOpts) (string, *ClaudeEnvelope, error) {
	bin := claudeBin(r.llmCfg, r.agent)
	var args []string
	switch r.agent.LLM {
	case "claude", "":
		args = append(args, "-p")
		of := opts.OutputFormat
		if of == "" {
			of = "json"
		}
		args = append(args, "--output-format", of)
		if opts.JSONSchema != "" {
			args = append(args, "--json-schema", opts.JSONSchema)
		}
		if opts.MaxBudget != "" {
			args = append(args, "--max-budget-usd", opts.MaxBudget)
		}
		if opts.PermissionMode != "" {
			args = append(args, "--permission-mode", opts.PermissionMode)
		}
		if opts.Model != "" {
			args = append(args, "--model", opts.Model)
		}
		if opts.SystemPrompt != "" {
			args = append(args, "--append-system-prompt", opts.SystemPrompt)
		}
	case "gemini":
		// gemini CLI auto-detects piped stdin in non-interactive mode.
		// Do NOT pass -p without a value; gemini's -p requires an inline prompt argument.
	}
	args = append(args, opts.ExtraArgs...)

	timeout := time.Duration(r.llmCfg.TimeoutSeconds) * time.Second
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	out, stderr, err := runWithProcessGroup(cctx, bin, args, opts)
	if err != nil {
		tlog.Errorf(r.agent.Name, "claude exec: %v stderr=%.300s", err, stderr)
		return string(out), nil, fmt.Errorf("%w: claude exec: %v", classifyExecErr(err, stderr), err)
	}
	if r.agent.LLM == "gemini" {
		// Treat raw text as result.
		env := &ClaudeEnvelope{Type: "text", Result: string(out), Raw: out}
		return string(out), env, nil
	}
	var env ClaudeEnvelope
	if err := json.Unmarshal(out, &env); err != nil {
		tlog.Errorf(r.agent.Name, "claude json decode: %v body=%.300s", err, string(out))
		return string(out), nil, fmt.Errorf("%w: decode: %v", ErrCooldownTransient, err)
	}
	env.Raw = out
	if e := env.Err(); e != nil {
		tlog.Errorf(r.agent.Name, "claude is_error: %v", e)
		return string(out), &env, fmt.Errorf("%w: %v", classifyEnvelopeErr(e), e)
	}
	if u := env.Usage; u != nil {
		tlog.Infof(r.agent.Name, "claude usage: in=%d out=%d cache_create=%d cache_read=%d",
			u.InputTokens, u.OutputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens)
	}
	return string(out), &env, nil
}

// classifyExecErr picks the cooldown category for a process-level failure.
// Timeouts and SIGKILLs (almost always us tripping the ctx ceiling, or claude
// hung on the network) → ErrCooldownNetwork (30min). Everything else
// (binary not found, bad arg, weird exit) → ErrCooldown (default).
func classifyExecErr(err error, stderr string) error {
	msg := strings.ToLower(err.Error() + " " + stderr)
	if strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "signal: killed") ||
		strings.Contains(msg, "process group sigkill") ||
		strings.Contains(msg, "deadline exceeded") {
		return ErrCooldownNetwork
	}
	return ErrCooldown
}

// classifyEnvelopeErr picks the cooldown category when claude returns
// is_error=true. Rate-limit / network / API messages → ErrCooldownNetwork;
// otherwise generic ErrCooldown.
func classifyEnvelopeErr(e error) error {
	msg := strings.ToLower(e.Error())
	if strings.Contains(msg, "rate") ||
		strings.Contains(msg, "network") ||
		strings.Contains(msg, "connection") ||
		strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "overloaded") ||
		strings.Contains(msg, "503") ||
		strings.Contains(msg, "502") ||
		strings.Contains(msg, "429") {
		return ErrCooldownNetwork
	}
	return ErrCooldown
}

// runWithProcessGroup runs the LLM CLI in its own process group and ensures
// every descendant is reaped — both on a clean direct-child exit and on a
// ctx timeout. This works around a Claude Code quirk: its `Bash` tool
// implementation spawns long-lived polling shells (`until [ -f .exit ]; do
// sleep 5; done`) that inherit the parent's stdout fd. After Claude's main
// process exits cleanly, those grandchildren keep the stdout pipe open,
// causing the standard exec.Cmd.Output() to block until ctx timeout (and
// even then, Go's default SIGKILL only hits the direct child — the orphaned
// pollers get reparented to init and live forever).
//
// Strategy:
//   1. Setpgid=true so all descendants share a new pgid.
//   2. Read stdout/stderr in our own goroutines (don't let exec.Cmd do it,
//      so we control when the reads finish).
//   3. cmd.Process.Wait() waits ONLY for the direct child (regardless of
//      whether grandchildren still hold the pipe).
//   4. On either ctx timeout or direct-child exit, SIGKILL the whole pgid
//      (-pid). That forces all fds closed, our readers drain instantly,
//      and no orphans survive.
func runWithProcessGroup(ctx context.Context, bin string, args []string, opts CallOpts) ([]byte, string, error) {
	cmd := exec.Command(bin, args...)
	cmd.Stdin = strings.NewReader(opts.Stdin)
	if opts.WorkDir != "" {
		cmd.Dir = opts.WorkDir
	}
	cmd.Env = os.Environ()
	for k, v := range opts.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdoutR, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	stderrR, err := cmd.StderrPipe()
	if err != nil {
		return nil, "", err
	}
	if err := cmd.Start(); err != nil {
		return nil, "", err
	}
	pid := cmd.Process.Pid

	var outBuf, errBuf bytes.Buffer
	var rwg sync.WaitGroup
	rwg.Add(2)
	go func() { defer rwg.Done(); _, _ = io.Copy(&outBuf, stdoutR) }()
	go func() { defer rwg.Done(); _, _ = io.Copy(&errBuf, stderrR) }()

	type waitRes struct {
		state *os.ProcessState
		err   error
	}
	waitCh := make(chan waitRes, 1)
	go func() {
		state, err := cmd.Process.Wait()
		waitCh <- waitRes{state, err}
	}()

	timedOut := false
	var wr waitRes
	select {
	case <-ctx.Done():
		timedOut = true
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		wr = <-waitCh
	case wr = <-waitCh:
		// Direct child exited (cleanly or with error). Kill any descendants
		// (background bash pollers etc.) so the stdout pipe closes and our
		// reader goroutines unblock immediately instead of waiting forever.
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	rwg.Wait()

	if timedOut {
		return outBuf.Bytes(), errBuf.String(),
			fmt.Errorf("timeout after %s: process group SIGKILL'd", ctx.Err())
	}
	if wr.err != nil {
		return outBuf.Bytes(), errBuf.String(), wr.err
	}
	if wr.state != nil && !wr.state.Success() {
		return outBuf.Bytes(), errBuf.String(),
			fmt.Errorf("exit %d", wr.state.ExitCode())
	}
	return outBuf.Bytes(), errBuf.String(), nil
}

// CallJSON calls and unmarshals env.Result into v (Result is what claude printed).
// Use this when the LLM returns a structured JSON payload as its `result`.
func (r *Runner) CallJSON(ctx context.Context, opts CallOpts, v any) (*ClaudeEnvelope, error) {
	_, env, err := r.Call(ctx, opts)
	if err != nil {
		return env, err
	}
	res := extractJSON(env.Result)
	if err := json.Unmarshal([]byte(res), v); err != nil {
		tlog.Errorf(r.agent.Name, "result not JSON: %v body=%.300s", err, res)
		return env, fmt.Errorf("%w: result not JSON: %v", ErrCooldownTransient, err)
	}
	return env, nil
}

// extractJSON pulls a JSON object/array out of an LLM result that may include
// prose preamble and/or markdown fences. Strategy:
//  1. If a ```json ... ``` fence exists, return its contents.
//  2. Else if a *bare* ``` ... ``` fence exists (no language tag), return its
//     contents. Code fences with non-json language tags (```bash / ```python
//     / ```kotlin / ...) are NOT matched — those are almost always prose
//     code samples embedded in a non-compliant LLM reply, and capturing
//     them yields garbage that fails json.Unmarshal at the first letter
//     (e.g. "bash\necho ..." → "invalid character 'b'").
//  3. Else slice from the first '{' or '[' to the matching last '}' or ']'.
//  4. Else return the trimmed input (json.Unmarshal will surface the real error).
func extractJSON(raw string) string {
	s := strings.TrimSpace(raw)
	if i := strings.Index(s, "```json"); i >= 0 {
		rest := s[i+len("```json"):]
		if j := strings.Index(rest, "```"); j >= 0 {
			return strings.TrimSpace(rest[:j])
		}
	}
	// Bare ``` only — require the very next char to be whitespace / newline
	// so we don't grab ```bash / ```python / etc.
	for i := 0; ; {
		idx := strings.Index(s[i:], "```")
		if idx < 0 {
			break
		}
		open := i + idx + 3
		if open >= len(s) {
			break
		}
		c := s[open]
		if c == '\n' || c == '\r' || c == ' ' || c == '\t' {
			rest := s[open:]
			if j := strings.Index(rest, "```"); j >= 0 {
				return strings.TrimSpace(rest[:j])
			}
		}
		i = open
	}
	objStart := strings.IndexAny(s, "{[")
	if objStart < 0 {
		return s
	}
	open := s[objStart]
	close := byte('}')
	if open == '[' {
		close = ']'
	}
	if objEnd := strings.LastIndexByte(s, close); objEnd > objStart {
		return s[objStart : objEnd+1]
	}
	return s
}
