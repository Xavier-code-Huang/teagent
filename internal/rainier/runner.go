package rainier

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Runner wraps the rainier CLI for QA test execution on the device cluster.
type Runner struct {
	Bin    string
	Config string // path to rainier.key
}

func New(configPath string) *Runner {
	return &Runner{Bin: "rainier", Config: configPath}
}

func (r *Runner) base(args ...string) []string {
	out := []string{}
	if r.Config != "" {
		out = append(out, "--config", r.Config)
	}
	return append(out, args...)
}

func (r *Runner) exec(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(c, r.Bin, r.base(args...)...)
	var so, se bytes.Buffer
	cmd.Stdout = &so
	cmd.Stderr = &se
	if err := cmd.Run(); err != nil {
		return so.String(), fmt.Errorf("rainier %s: %v: %s", strings.Join(args, " "), err, se.String())
	}
	return so.String(), nil
}

// Whoami checks login.
func (r *Runner) Whoami(ctx context.Context) (string, error) {
	return r.exec(ctx, 30*time.Second, "whoami")
}

// List returns devices JSON output.
func (r *Runner) ListDevices(ctx context.Context) (string, error) {
	return r.exec(ctx, 30*time.Second, "list", "-j")
}

// Run executes a script on a specific device.
// CLI signature: `rainier run <device> [script]` — device is positional, not a flag.
func (r *Runner) Run(ctx context.Context, device, scriptPath string, timeout time.Duration) (string, error) {
	return r.exec(ctx, timeout, "run", device, scriptPath)
}

// Push file to device. CLI: `rainier push <device> <local> <remote>` (positional).
func (r *Runner) Push(ctx context.Context, device, local, remote string) (string, error) {
	return r.exec(ctx, 5*time.Minute, "push", device, local, remote)
}

// Pull file from device. CLI: `rainier pull <device> <remote> <local>` (positional).
func (r *Runner) Pull(ctx context.Context, device, remote, local string) (string, error) {
	return r.exec(ctx, 5*time.Minute, "pull", device, remote, local)
}

// Snapshot captures the device screen (HDMI grabber) and writes it to outPath.
// CLI: `rainier snapshot <device> -o <out>`. Output format is inferred from extension.
//
// Caveat: some DUTs route the HDMI grabber to a test pattern (color bars /
// black) so the resulting image is useless for QA evidence. When the DUT's
// USB-ADB is available, prefer SnapshotADB.
func (r *Runner) Snapshot(ctx context.Context, device, outPath string) (string, error) {
	return r.exec(ctx, 60*time.Second, "snapshot", device, "-o", outPath)
}

// Device is a subset of `rainier list -j` entries. JSON unmarshal is
// case-insensitive on keys, so "fingerprint" tag matches both "FINGERPRINT"
// (rainier's actual key per env doc) and any future lowercase variant.
type Device struct {
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
}

// Devices parses `rainier list -j` into a slice. Useful for ADB-capability
// detection: an empty Fingerprint means USB-ADB to the DUT is broken.
func (r *Runner) Devices(ctx context.Context) ([]Device, error) {
	out, err := r.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	var devs []Device
	if err := json.Unmarshal([]byte(out), &devs); err != nil {
		return nil, fmt.Errorf("parse rainier list -j: %w (out=%.200s)", err, out)
	}
	return devs, nil
}

// DeviceADBAvailable reports whether the named device's USB-ADB-to-DUT link
// works (FINGERPRINT non-empty). Returns false on any lookup error — caller
// should then fall back to the HDMI snapshot path.
func (r *Runner) DeviceADBAvailable(ctx context.Context, name string) bool {
	devs, err := r.Devices(ctx)
	if err != nil {
		return false
	}
	for _, d := range devs {
		if d.Name == name {
			return strings.TrimSpace(d.Fingerprint) != ""
		}
	}
	return false
}

// SnapshotADB captures a screenshot via `adb shell screencap` on the DUT
// and writes the PNG bytes to localPath. Use when the HDMI grabber output
// is a test pattern instead of the device UI.
//
// Mechanism: a tiny shell script is run on the proxy board via `rainier run`;
// the script does adb screencap → adb pull → base64 the PNG to stdout. The
// host decodes stdout. This avoids needing knowledge of the proxy board's
// filesystem layout and avoids a second `rainier pull` round trip.
//
// Caller must ensure DeviceADBAvailable(name) is true; otherwise the script
// will fail when adb cannot reach the DUT.
func (r *Runner) SnapshotADB(ctx context.Context, device, localPath string) error {
	const script = `#!/usr/bin/env bash
set -euo pipefail
adb shell screencap -p /sdcard/qa-adb.png >&2
adb pull /sdcard/qa-adb.png /tmp/qa-adb.png >&2
base64 < /tmp/qa-adb.png
adb shell rm -f /sdcard/qa-adb.png >&2 || true
rm -f /tmp/qa-adb.png || true
`
	f, err := os.CreateTemp("", "rainier-adbsnap-*.sh")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.WriteString(script); err != nil {
		f.Close()
		return err
	}
	f.Close()
	if err := os.Chmod(name, 0o755); err != nil {
		return err
	}

	out, err := r.exec(ctx, 3*time.Minute, "run", device, name)
	if err != nil {
		return err
	}
	// stdout = base64. Tolerate banner/prefix lines from `rainier run` by
	// concatenating only base64-charset lines.
	var b strings.Builder
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !looksBase64(line) {
			continue
		}
		b.WriteString(line)
	}
	if b.Len() == 0 {
		return fmt.Errorf("no base64 in rainier run output (got %d bytes)", len(out))
	}
	decoded, err := base64.StdEncoding.DecodeString(b.String())
	if err != nil {
		return fmt.Errorf("decode base64: %w", err)
	}
	return os.WriteFile(localPath, decoded, 0o644)
}

func looksBase64(s string) bool {
	if len(s) == 0 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'A' && c <= 'Z',
			c >= 'a' && c <= 'z',
			c >= '0' && c <= '9',
			c == '+', c == '/', c == '=':
		default:
			return false
		}
	}
	return true
}
