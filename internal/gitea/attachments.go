package gitea

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"
)

// Attachment is a Gitea issue attachment ("asset"). Returned by
// GET /repos/{owner}/{repo}/issues/{index}/assets.
type Attachment struct {
	ID                 int64     `json:"id"`
	Name               string    `json:"name"`
	Size               int64     `json:"size"`
	UUID               string    `json:"uuid"`
	BrowserDownloadURL string    `json:"browser_download_url"`
	MimeType           string    `json:"mime_type"`
	CreatedAt          time.Time `json:"created_at"`
}

// ListIssueAttachments returns all assets uploaded to an issue (via Gitea web UI
// drag-and-drop). Empty slice + nil error if the issue has none.
func (c *Client) ListIssueAttachments(repo string, num int64) ([]Attachment, error) {
	var out []Attachment
	path := fmt.Sprintf("/repos/%s/issues/%d/assets", repo, num)
	if err := c.do("GET", path, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// DownloadAttachment fetches the raw bytes of an attachment using its
// browser_download_url. The URL is absolute (different prefix than /api/v1),
// so we issue the GET directly with the token attached.
func (c *Client) DownloadAttachment(att Attachment) ([]byte, error) {
	req, err := http.NewRequest("GET", att.BrowserDownloadURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("gitea download %s: %d %s",
			att.BrowserDownloadURL, resp.StatusCode, truncate(string(data), 200))
	}
	return data, nil
}

// UploadIssueAttachment posts a file as an asset on the given issue and returns
// the resulting Attachment metadata (including BrowserDownloadURL for embedding).
// Endpoint: POST /repos/{owner}/{repo}/issues/{index}/assets (multipart/form-data,
// field name "attachment").
func (c *Client) UploadIssueAttachment(repo string, num int64, name, mime string, data []byte) (*Attachment, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="attachment"; filename=%q`, name))
	if mime != "" {
		h.Set("Content-Type", mime)
	}
	part, err := w.CreatePart(h)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}

	path := fmt.Sprintf("/repos/%s/issues/%d/assets", repo, num)
	req, err := http.NewRequest("POST", c.apiURL(path), &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("gitea upload %s: %d %s", path, resp.StatusCode, truncate(string(body), 300))
	}
	var att Attachment
	if err := json.Unmarshal(body, &att); err != nil {
		return nil, fmt.Errorf("gitea upload %s: decode: %w", path, err)
	}
	return &att, nil
}

// IsImageName reports whether name has a common image extension; used to decide
// whether to inline-embed an attachment with `![](url)` markdown.
func IsImageName(name string) bool {
	n := strings.ToLower(name)
	for _, ext := range []string{".png", ".jpg", ".jpeg", ".gif", ".webp"} {
		if strings.HasSuffix(n, ext) {
			return true
		}
	}
	return false
}
