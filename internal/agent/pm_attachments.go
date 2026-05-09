package agent

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"teagent/internal/gitea"
	tlog "teagent/internal/log"
)

const (
	// Per-attachment hard limit. Gitea PutFile sends base64 inline; ~10MB raw
	// keeps the JSON request under common reverse-proxy limits.
	maxAttachmentBytes = 10 * 1024 * 1024
	// Per-issue cap to bound prompt size and total bandwidth.
	maxAttachmentsPerIssue = 50
	// How much of a text-typed attachment to inline into the LLM prompt.
	maxInlineTextBytes = 8 * 1024
)

// inboxAttachment carries an attachment's metadata plus optional cached bytes
// (download is lazy: text-typed files are pre-fetched in processInboxOne so
// they can be inlined into the prompt; binaries are fetched on first use in
// inboxCreateRepo).
type inboxAttachment struct {
	Meta  gitea.Attachment
	Bytes []byte // nil means not yet downloaded
	Skip  bool   // true => oversized; do not download / archive
}

// fetchInboxAttachments lists attachments for an inbox issue and pre-downloads
// the text-typed ones for inline prompt context. Returns nil slice on no
// attachments or list error (errors are logged, not propagated — attachment
// archival is best-effort and must not block PM decision making).
func (a *PMAgent) fetchInboxAttachments(num int64) []*inboxAttachment {
	atts, err := a.Gitea.ListIssueAttachments(a.Cfg.MetaRepo, num)
	if err != nil {
		tlog.Warnf(a.Name(), "list attachments for inbox#%d: %v", num, err)
		return nil
	}
	if len(atts) == 0 {
		return nil
	}
	if len(atts) > maxAttachmentsPerIssue {
		tlog.Warnf(a.Name(), "inbox#%d has %d attachments; capping at %d",
			num, len(atts), maxAttachmentsPerIssue)
		atts = atts[:maxAttachmentsPerIssue]
	}
	out := make([]*inboxAttachment, 0, len(atts))
	for _, m := range atts {
		ia := &inboxAttachment{Meta: m}
		if m.Size > maxAttachmentBytes {
			ia.Skip = true
			tlog.Warnf(a.Name(), "skip oversized attachment %s (%d bytes > %d)",
				m.Name, m.Size, maxAttachmentBytes)
		} else if isTextMime(m.MimeType, m.Name) {
			// Pre-fetch text-types so the same bytes feed both the LLM prompt
			// and the later PutFile (no double download).
			b, err := a.Gitea.DownloadAttachment(m)
			if err != nil {
				tlog.Warnf(a.Name(), "download %s: %v", m.Name, err)
			} else {
				ia.Bytes = b
			}
		}
		out = append(out, ia)
	}
	return out
}

// formatAttachmentsForPrompt builds the two prompt variables: a metadata list
// (every attachment) and an inline-content block (text-typed only, truncated).
func formatAttachmentsForPrompt(atts []*inboxAttachment) (list, inline string) {
	if len(atts) == 0 {
		return "", ""
	}
	var lb, ib strings.Builder
	for _, a := range atts {
		size := humanSize(a.Meta.Size)
		mime := a.Meta.MimeType
		if mime == "" {
			mime = "application/octet-stream"
		}
		extra := ""
		if a.Skip {
			extra = " [skipped: too large]"
		}
		fmt.Fprintf(&lb, "- %s (%s, %s)%s\n", a.Meta.Name, size, mime, extra)
		if a.Bytes != nil && isTextMime(a.Meta.MimeType, a.Meta.Name) {
			snippet := string(a.Bytes)
			truncated := false
			if len(snippet) > maxInlineTextBytes {
				snippet = safeTruncateUTF8(snippet, maxInlineTextBytes)
				truncated = true
			}
			fmt.Fprintf(&ib, "### %s\n\n```\n%s\n```\n", a.Meta.Name, snippet)
			if truncated {
				fmt.Fprintf(&ib, "_(truncated — full file archived to docs/requirements/)_\n")
			}
			ib.WriteString("\n")
		}
	}
	return strings.TrimRight(lb.String(), "\n"), strings.TrimRight(ib.String(), "\n")
}

// attachmentOps downloads (if needed) each attachment and returns the
// corresponding `create` ops plus the sanitized filenames (in op order) for
// epic-body referencing. The caller folds these ops into the same batched
// bootstrap commit as README + ci.yml so the new repo's main branch starts
// with one bootstrap commit instead of N.
//
// Best-effort: individual download failures are logged and skipped.
func (a *PMAgent) attachmentOps(atts []*inboxAttachment) (ops []gitea.FileOp, archived []string) {
	if len(atts) == 0 {
		return nil, nil
	}
	used := map[string]int{}
	for _, ia := range atts {
		if ia.Skip {
			continue
		}
		if ia.Bytes == nil {
			b, err := a.Gitea.DownloadAttachment(ia.Meta)
			if err != nil {
				tlog.Warnf(a.Name(), "download %s: %v", ia.Meta.Name, err)
				continue
			}
			ia.Bytes = b
		}
		name := uniqueName(sanitizeFilename(ia.Meta.Name), used)
		ops = append(ops, gitea.NewFileOp("docs/requirements/"+name, ia.Bytes))
		archived = append(archived, name)
	}
	return ops, archived
}

// isTextMime returns true if the attachment is safe to inline as plain text.
// Falls back to the file extension when the server didn't set a MIME type.
func isTextMime(mime, name string) bool {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if mime != "" {
		if strings.HasPrefix(mime, "text/") {
			return true
		}
		switch mime {
		case "application/json", "application/xml", "application/x-yaml",
			"application/yaml", "application/javascript":
			return true
		}
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".md", ".txt", ".rst", ".log", ".csv", ".tsv",
		".json", ".yaml", ".yml", ".xml", ".ini", ".toml", ".cfg":
		return true
	}
	return false
}

// sanitizeFilename strips path separators and unsafe characters. Unicode
// letters/digits (e.g. CJK) are preserved.
func sanitizeFilename(name string) string {
	// Drop any directory component the user-typed name might carry.
	name = filepath.Base(name)
	if name == "." || name == "/" || name == "" {
		return "unnamed"
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r == '/' || r == '\\':
			b.WriteRune('_')
		case r < 0x20 || r == 0x7f:
			// drop control chars
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		case strings.ContainsRune(" .-_()[]+@#,", r):
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := strings.Trim(b.String(), " .")
	if out == "" || out == ".." {
		return "unnamed"
	}
	return out
}

// uniqueName resolves filename collisions inside one issue's attachment set
// by appending " (2)", " (3)", ... before the extension.
func uniqueName(name string, used map[string]int) string {
	if _, ok := used[name]; !ok {
		used[name] = 1
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if _, ok := used[cand]; !ok {
			used[cand] = 1
			used[name] = used[name] + 1
			return cand
		}
	}
}

func humanSize(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	}
}

func safeTruncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Cut at n then walk back to a valid rune boundary.
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
