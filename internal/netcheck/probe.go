// Package netcheck periodically probes a known-good public URL so agents
// know whether the host has internet access. When the network is down,
// agents skip their LLM-driven ticks instead of failing N times and
// burning cooldown windows; when it recovers, the next tick proceeds.
//
// We probe https://claude.ai by default — it's the relevant upstream for
// every LLM call teagent makes (claude CLI hits api.anthropic.com which
// shares connectivity properties with claude.ai).
package netcheck

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	tlog "teagent/internal/log"
)

type Probe struct {
	url      string
	interval time.Duration
	timeout  time.Duration
	client   *http.Client
	ok       atomic.Bool
}

// New constructs a Probe. Optimistic default: ok=true so agents tick
// normally during cold start; first failed probe flips it false.
func New(url string, interval, timeout time.Duration) *Probe {
	p := &Probe{
		url:      url,
		interval: interval,
		timeout:  timeout,
		client:   &http.Client{Timeout: timeout},
	}
	p.ok.Store(true)
	return p
}

// OK returns the most recent probe result.
func (p *Probe) OK() bool { return p.ok.Load() }

// Run probes p.url every p.interval until ctx is canceled. Transitions
// (up→down, down→up) log a single line each; steady-state failures stay
// silent to avoid log spam during a long outage.
func (p *Probe) Run(ctx context.Context) {
	p.probe(ctx)
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.probe(ctx)
		}
	}
}

func (p *Probe) probe(ctx context.Context) {
	c, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(c, http.MethodHead, p.url, nil)
	if err != nil {
		return
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if p.ok.Swap(false) {
			tlog.Warnf("netcheck", "probe %s failed: %v — agents will skip LLM ticks until restored", p.url, err)
		}
		return
	}
	resp.Body.Close()
	// Any HTTP response (even 4xx/5xx) means we reached the host. Only a
	// transport error (timeout, dns, refused) counts as "down".
	if !p.ok.Swap(true) {
		tlog.Infof("netcheck", "probe %s recovered (status=%d)", p.url, resp.StatusCode)
	}
}
