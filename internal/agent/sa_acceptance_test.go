package agent

import "testing"

func TestReplaceAcceptanceBlock(t *testing.T) {
	const body = `Repo: test/foo
Branch: dev
Test: rainier
Devices: C1A
Acceptance:
  - layout 必须有 15 个 id
  - qa-plan 期望改成 15
  - assembleDebug 通过
covers: ui_calculus_layout
---
此处是自由正文
应保留不动`

	const newBlock = `Acceptance:
  - layout 精简到 13 个 id（删掉 calculusQuestionPlaceholder / calculusPlaceholderText）
  - qa-plan 期望保持 13
  - assembleDebug 通过`

	got := replaceAcceptanceBlock(body, newBlock)
	if got == "" {
		t.Fatalf("replaceAcceptanceBlock returned empty (didn't find Acceptance block)")
	}
	if !substr(got, "13 个 id") {
		t.Errorf("new acceptance text missing in result:\n%s", got)
	}
	if substr(got, "15 个 id") {
		t.Errorf("old acceptance text leaked through:\n%s", got)
	}
	if !substr(got, "covers: ui_calculus_layout") {
		t.Errorf("post-acceptance lines lost (covers):\n%s", got)
	}
	if !substr(got, "此处是自由正文") {
		t.Errorf("post-acceptance lines lost (free body):\n%s", got)
	}
	if !substr(got, "Repo: test/foo") {
		t.Errorf("pre-acceptance lines lost:\n%s", got)
	}
}

func TestReplaceAcceptanceBlock_NoBlock(t *testing.T) {
	got := replaceAcceptanceBlock("Repo: foo\nNo acceptance here.\n", "Acceptance:\n  - x")
	if got != "" {
		t.Fatalf("expected empty (no block), got:\n%s", got)
	}
}

func TestReplaceAcceptanceBlock_TrailingBlanks(t *testing.T) {
	body := "Acceptance:\n  - one\n  - two\n\n\nMore:\n  - x"
	out := replaceAcceptanceBlock(body, "Acceptance:\n  - new")
	if !substr(out, "  - new") || substr(out, "  - one") {
		t.Fatalf("unexpected substitution:\n%s", out)
	}
	if !substr(out, "More:") {
		t.Fatalf("post-section dropped:\n%s", out)
	}
}

func substr(s, sub string) bool { // local helper; package-level contains takes []string
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
