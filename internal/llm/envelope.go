package llm

import (
	"errors"
	"fmt"
)

// ErrCooldown — a sentinel telling the agent loop to enter cooldown.
//
// Kind sub-sentinels are wrapped *under* ErrCooldown via fmt.Errorf %w, so:
//   errors.Is(err, ErrCooldown)            // true for any LLM cooldown error
//   errors.Is(err, ErrCooldownNetwork)     // only network/timeout
//   errors.Is(err, ErrCooldownTransient)   // only minor parse / decode
//
// Loop maps each kind to a different cooldown duration:
//   ErrCooldownTransient → 0 (retry next tick; minor LLM mistakes)
//   ErrCooldownNetwork   → 30 min   (network / API / proc timeout)
//   ErrCooldown (plain)  → CooldownSeconds (default 1800s; unknown failures)
var (
	ErrCooldown          = errors.New("llm cooldown trigger")
	ErrCooldownTransient = fmt.Errorf("%w: transient", ErrCooldown)
	ErrCooldownNetwork   = fmt.Errorf("%w: network/timeout", ErrCooldown)
)

// ClaudeEnvelope is the JSON shape returned by `claude -p --output-format json`.
// We only care about the bits we actually use; unknown fields are ignored.
type ClaudeEnvelope struct {
	Type    string         `json:"type"`
	IsError bool           `json:"is_error"`
	Subtype string         `json:"subtype"`
	Result  string         `json:"result"`
	Usage   *ClaudeUsage   `json:"usage,omitempty"`
	// not all versions populate the same fields, so keep raw bytes too via Raw
	Raw []byte `json:"-"`
}

// ClaudeUsage captures the token-accounting block. Field names match what the
// Anthropic API reports when --output-format json is used; cache fields are
// nil/zero when caching is unavailable or absent. Only used for telemetry.
type ClaudeUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

func (e *ClaudeEnvelope) Err() error {
	if e == nil {
		return errors.New("nil envelope")
	}
	if e.IsError {
		return fmt.Errorf("claude reported is_error: subtype=%s result=%.200s", e.Subtype, e.Result)
	}
	return nil
}
