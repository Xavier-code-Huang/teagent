package gitea

import (
	"strings"
)

// IssueFields holds the structured "frontmatter" parsed from an issue body.
//
// Format (lines before the first `---` separator or first blank line):
//
//   Repo: AI/foo
//   Branch: main
//   PR-Repo: AI/foo
//   Test: rainier            # rainier | local-gpu | local | docker | external | none
//                            # omit to let QA infer from repo toolchain (NOT same as none)
//   Devices: pixel6,sm8650
//   Acceptance:
//     - point one
//     - point two
//   Attempts: 0
//   ---
//   <free-form description>
//
// Any unknown key is preserved in Extra (lowercased key). Acceptance items must
// be indented under "Acceptance:" with `- ` prefix (yaml-list style).
type IssueFields struct {
	Repo       string
	Branch     string
	PRRepo     string
	Test       string
	Devices    []string
	Acceptance []string
	Attempts   int
	// BranchSlug is the SA-suggested feature-branch topic (`Branch-slug:` field
	// in the issue body), used by Dev as `feat/<num>-<branch_slug>`. SA writes
	// a 2-4 word ASCII slug at split time so Dev gets a stable, meaningful name
	// even when the issue title is non-ASCII (CJK etc.) — without this,
	// devBranchName falls back to a date-stamped placeholder that SA's review
	// rule then rejects in a loop.
	BranchSlug string
	Extra      map[string]string
	Body       string // remainder after the field block
}

// ParseIssueFields extracts structured fields from an issue body.
func ParseIssueFields(body string) IssueFields {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	f := IssueFields{Extra: map[string]string{}}
	lines := strings.Split(body, "\n")
	splitIdx := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == "---" || strings.TrimSpace(l) == "" {
			splitIdx = i
			break
		}
	}
	headLines := lines
	if splitIdx >= 0 {
		headLines = lines[:splitIdx]
		// remainder = after splitIdx+1 (skip the separator line)
		rest := lines[splitIdx+1:]
		f.Body = strings.TrimSpace(strings.Join(rest, "\n"))
	}
	// Parse head with simple state machine for Acceptance:
	inAcceptance := false
	for _, raw := range headLines {
		if strings.HasPrefix(strings.TrimLeft(raw, " \t"), "- ") && inAcceptance {
			item := strings.TrimSpace(strings.TrimLeft(raw, " \t")[2:])
			if item != "" {
				f.Acceptance = append(f.Acceptance, item)
			}
			continue
		}
		inAcceptance = false
		idx := strings.Index(raw, ":")
		if idx <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(raw[:idx]))
		val := strings.TrimSpace(raw[idx+1:])
		switch key {
		case "repo":
			f.Repo = val
		case "branch":
			f.Branch = val
		case "pr-repo", "pr_repo", "prrepo":
			f.PRRepo = val
		case "test":
			f.Test = strings.ToLower(val)
		case "devices":
			for _, d := range strings.Split(val, ",") {
				if d = strings.TrimSpace(d); d != "" {
					f.Devices = append(f.Devices, d)
				}
			}
		case "acceptance":
			inAcceptance = true
			if val != "" {
				f.Acceptance = append(f.Acceptance, val)
			}
		case "branch-slug", "branch_slug", "branchslug":
			f.BranchSlug = val
		case "attempts":
			n := 0
			for _, c := range val {
				if c < '0' || c > '9' {
					break
				}
				n = n*10 + int(c-'0')
			}
			f.Attempts = n
		default:
			if key != "" {
				f.Extra[key] = val
			}
		}
	}
	if f.Branch == "" {
		f.Branch = "main"
	}
	if f.PRRepo == "" {
		f.PRRepo = f.Repo
	}
	// Intentionally do NOT default Test to "none". Distinguishing
	// "field omitted" from "Test: none explicit" matters: QA infers a
	// kind from repo content for the former and only auto-passes for
	// the latter. Defaulting here would silently pass any human-opened
	// issue that forgot the field (test/android-math-game#33).
	return f
}

// Render writes fields back as a body block (used when we mutate Attempts etc.).
func (f IssueFields) Render() string {
	var b strings.Builder
	if f.Repo != "" {
		b.WriteString("Repo: " + f.Repo + "\n")
	}
	if f.Branch != "" {
		b.WriteString("Branch: " + f.Branch + "\n")
	}
	if f.PRRepo != "" && f.PRRepo != f.Repo {
		b.WriteString("PR-Repo: " + f.PRRepo + "\n")
	}
	if f.Test != "" {
		b.WriteString("Test: " + f.Test + "\n")
	}
	if f.BranchSlug != "" {
		b.WriteString("Branch-slug: " + f.BranchSlug + "\n")
	}
	if len(f.Devices) > 0 {
		b.WriteString("Devices: " + strings.Join(f.Devices, ",") + "\n")
	}
	if len(f.Acceptance) > 0 {
		b.WriteString("Acceptance:\n")
		for _, a := range f.Acceptance {
			b.WriteString("  - " + a + "\n")
		}
	}
	if f.Attempts > 0 {
		b.WriteString("Attempts: ")
		// avoid fmt to keep file dep-light
		var digits []byte
		n := f.Attempts
		if n == 0 {
			digits = []byte{'0'}
		}
		for n > 0 {
			digits = append([]byte{byte('0' + n%10)}, digits...)
			n /= 10
		}
		b.Write(digits)
		b.WriteString("\n")
	}
	for k, v := range f.Extra {
		b.WriteString(k + ": " + v + "\n")
	}
	b.WriteString("---\n")
	b.WriteString(f.Body)
	return b.String()
}
