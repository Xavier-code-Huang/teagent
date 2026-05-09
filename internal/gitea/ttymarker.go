package gitea

import (
	"fmt"
	"strings"
)

// MarkerPrefix is the HTML comment used by review/automation comments to allow dedup.
// Compatible with giteabot's existing marker.
const MarkerPrefix = "<!-- ai-pr-bot v1"

// MakeMarker returns "<!-- ai-pr-bot v1 sha=<sha> agent=<name> -->".
func MakeMarker(sha, agent string) string {
	return fmt.Sprintf("%s sha=%s agent=%s -->", MarkerPrefix, sha, agent)
}

// MakeReviewMarker is like MakeMarker but also records the decision so future
// ticks can reconcile label state without re-running the LLM.
func MakeReviewMarker(sha, agent, decision string) string {
	return fmt.Sprintf("%s sha=%s agent=%s decision=%s -->", MarkerPrefix, sha, agent, decision)
}

// ParseMarkerField extracts the value of `<prefix><value>` (e.g. `agent=`,
// `decision=`, `design-sha=`) from a marker-bearing string. The value
// terminates at the first whitespace OR the literal `-->` (HTML-comment
// closer).
//
// Important: a bare `-` is NOT a delimiter. Agent names ("test-dev"), env
// names ("aosp-build"), branch slugs ("addition-question-generator") all
// legitimately contain hyphens. Treating `-` as a separator has caused this
// bug **three** times in different parsers (dev claim scan, pm parseKV,
// review-decision scan); centralize here so we never write it a fourth time.
func ParseMarkerField(text, prefix string) string {
	idx := strings.Index(text, prefix)
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(prefix):]
	end := len(rest)
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			end = i
			break
		}
		if c == '-' && i+2 < len(rest) && rest[i+1] == '-' && rest[i+2] == '>' {
			end = i
			break
		}
	}
	return strings.TrimSpace(rest[:end])
}

// FindReviewDecision scans comments for a review marker matching sha and
// returns its **most recent** decision (e.g. "approve" / "comment" /
// "ci-failed"). Empty string means no marker found.
//
// Returning the last (latest) match matters when a SHA accumulates multiple
// markers — e.g. a "ci-failed" notice followed by a real "approve" after CI
// went green. Returning the first match would let the stale ci-failed marker
// shadow the newer verdict and trigger an LLM re-review every tick.
func FindReviewDecision(comments []Comment, sha string) string {
	dec := ""
	for _, c := range comments {
		if !strings.HasPrefix(c.Body, MarkerPrefix) {
			continue
		}
		if !strings.Contains(c.Body, "sha="+sha) {
			continue
		}
		// Backward compat: an early flagForCIFailure used decision=comment
		// for "CI red, skip review" notices. Detect those by body content
		// and reclassify as ci-failed so reviewOne doesn't treat them as a
		// binding verdict and skip the re-review after CI goes green.
		if strings.Contains(c.Body, "CI 未通过，跳过代码评审") ||
			strings.Contains(c.Body, "CI failed, skip review") {
			dec = "ci-failed"
			continue
		}
		if !strings.Contains(c.Body, "decision=") {
			dec = "legacy"
			continue
		}
		dec = ParseMarkerField(c.Body, "decision=")
	}
	return dec
}

// MakeProcessedMarker is a content-hash gate marker — distinct from the
// PR-review marker via `kind=`. Used by agents to record "I already ran the
// LLM on this exact input; skip re-running until inputs change."
//
// Example: `<!-- ai-pr-bot v1 kind=inbox sha=<contentHash> agent=test-pm -->`
func MakeProcessedMarker(kind, sha, agent string) string {
	return fmt.Sprintf("%s kind=%s sha=%s agent=%s -->", MarkerPrefix, kind, sha, agent)
}

// HasProcessedMarker returns true if comments contain a `kind=<kind>`
// processed marker matching contentHash (and agent, when non-empty).
func HasProcessedMarker(comments []Comment, kind, contentHash, agent string) bool {
	for _, c := range comments {
		if !strings.HasPrefix(c.Body, MarkerPrefix) {
			continue
		}
		if ParseMarkerField(c.Body, "kind=") != kind {
			continue
		}
		if ParseMarkerField(c.Body, "sha=") != contentHash {
			continue
		}
		if agent != "" && ParseMarkerField(c.Body, "agent=") != agent {
			continue
		}
		return true
	}
	return false
}

// HasReviewedMarker returns true if comments already contain a marker for this sha.
// agent="" means "any agent".
func HasReviewedMarker(comments []Comment, sha, agent string) bool {
	for _, c := range comments {
		if !strings.HasPrefix(c.Body, MarkerPrefix) {
			continue
		}
		if !strings.Contains(c.Body, "sha="+sha) {
			continue
		}
		if agent == "" || strings.Contains(c.Body, "agent="+agent) {
			return true
		}
	}
	return false
}
