// Package notify pushes messages to external channels (currently WeCom group bot).
//
// Only the PM role is expected to call Notifier.Send — by architectural rule,
// not enforced in code. Other roles get a Noop notifier injected; calling Send
// from them is a silent no-op (won't error, won't notify), making accidental
// misuse safe.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Notifier is the cross-cutting outbound notification channel.
type Notifier interface {
	// Send a markdown body. title becomes a leading "## " heading if non-empty.
	Send(ctx context.Context, title, markdown string) error
	Name() string
	Enabled() bool
}

// Noop is the disabled-default; always returns nil.
type Noop struct{}

func (Noop) Send(context.Context, string, string) error { return nil }
func (Noop) Name() string                                { return "noop" }
func (Noop) Enabled() bool                               { return false }

// Wecom posts to a 企业微信 group bot webhook.
//
// API: https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=<KEY>
// Body: {"msgtype":"markdown","markdown":{"content":"…"}}
//
// Markdown is rendered by the WeCom client; max ~4096 chars per message.
type Wecom struct {
	URL    string
	Client *http.Client
}

func NewWecom(url string) *Wecom {
	return &Wecom{URL: url, Client: &http.Client{Timeout: 30 * time.Second}}
}

func (w *Wecom) Name() string    { return "wecom" }
func (w *Wecom) Enabled() bool   { return w != nil && w.URL != "" }

const wecomMaxBytes = 3500 // give some headroom under the 4096 char limit

func (w *Wecom) Send(ctx context.Context, title, md string) error {
	if !w.Enabled() {
		return nil
	}
	body := md
	if strings.TrimSpace(title) != "" {
		body = "## " + strings.TrimSpace(title) + "\n\n" + body
	}
	if len(body) > wecomMaxBytes {
		body = body[:wecomMaxBytes] + "\n\n_…(truncated)_"
	}
	payload := map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]string{"content": body},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", w.URL, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("wecom: %d %.300s", resp.StatusCode, raw)
	}
	// WeCom returns {"errcode":0,...} even on HTTP 200 if logically failed.
	var ack struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(raw, &ack)
	if ack.ErrCode != 0 {
		return fmt.Errorf("wecom errcode=%d: %s", ack.ErrCode, ack.ErrMsg)
	}
	return nil
}
