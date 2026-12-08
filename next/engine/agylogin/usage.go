package agylogin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/contract"
	"golang.org/x/sync/singleflight"
)

const (
	// usageTokenRel is where `agy usage` reads its sign-in relative to HOME (T3 #47750):
	// `antigravity-cli`, distinct from `agy acp`'s `antigravity-acp`.
	usageTokenRel  = ".gemini/antigravity-cli/antigravity-oauth-token"
	usageAge       = 5 * time.Minute
	usageTimeout   = 30 * time.Second
	usageMaxStdout = 256 << 10
	usageMaxStderr = 16 << 10
)

type usageEntry struct {
	at    time.Time
	usage contract.AccountUsage
	ok    bool
}

type usageReader struct {
	mu      sync.Mutex
	cache   map[contract.AccountID]usageEntry
	gen     map[contract.AccountID]uint64
	flights singleflight.Group
	slots   chan struct{}
}

func newUsageReader() *usageReader {
	return &usageReader{
		cache: make(map[contract.AccountID]usageEntry),
		gen:   make(map[contract.AccountID]uint64),
		slots: make(chan struct{}, 1),
	}
}

// ClearUsageCache drops any cached `agy usage` reading for id so the next read queries the CLI fresh.
func (l *Logins) ClearUsageCache(id contract.AccountID) {
	if l == nil || l.usage == nil {
		return
	}
	l.usage.mu.Lock()
	delete(l.usage.cache, id)
	l.usage.gen[id]++
	l.usage.mu.Unlock()
}

// ReadUsage runs `agy usage --json` in a private HOME with an opaque 0600 copy of the account's token.
// Readings are cached for 5 minutes and serialized to one process at a time. ok is false when the CLI is
// not installed or predates `agy usage` (1.5.22); fresh is true only when this call actually probed the CLI
// rather than returning a cached reading. Never logs stdout or stderr.
func (l *Logins) ReadUsage(ctx context.Context, id contract.AccountID) (contract.AccountUsage, bool, bool) {
	if l == nil || l.usage == nil {
		return contract.AccountUsage{}, false, false
	}
	now := l.cfg.Now()
	if entry, hit := l.cachedUsage(id, now); hit {
		return entry.usage, entry.ok, false
	}
	type result struct {
		usage contract.AccountUsage
		ok    bool
		fresh bool
	}
	v, _, _ := l.usage.flights.Do(string(id), func() (any, error) {
		now := l.cfg.Now()
		if entry, hit := l.cachedUsage(id, now); hit {
			return result{entry.usage, entry.ok, false}, nil
		}
		select {
		case l.usage.slots <- struct{}{}:
			defer func() { <-l.usage.slots }()
		case <-ctx.Done():
			return result{contract.AccountUsage{AccountID: id, Provider: string(contract.ProviderAgy), Windows: []contract.UsageWindow{}, Cause: contract.UsageUnreachable}, true, false}, nil
		}
		l.usage.mu.Lock()
		gen := l.usage.gen[id]
		l.usage.mu.Unlock()
		usage, ok := l.probeUsage(ctx, id)
		l.usage.mu.Lock()
		if l.usage.gen[id] == gen {
			l.usage.cache[id] = usageEntry{at: l.cfg.Now(), usage: usage, ok: ok}
		}
		l.usage.mu.Unlock()
		return result{usage, ok, true}, nil
	})
	res := v.(result)
	return res.usage, res.ok, res.fresh
}

func (l *Logins) cachedUsage(id contract.AccountID, now time.Time) (usageEntry, bool) {
	l.usage.mu.Lock()
	defer l.usage.mu.Unlock()
	entry, ok := l.usage.cache[id]
	return entry, ok && now.Sub(entry.at) < usageAge
}

func (l *Logins) probeUsage(ctx context.Context, id contract.AccountID) (contract.AccountUsage, bool) {
	base := contract.AccountUsage{AccountID: id, Provider: string(contract.ProviderAgy), Windows: []contract.UsageWindow{}}
	binary := l.cfg.Layout.HostAgyBinary()
	if _, err := os.Stat(binary); err != nil {
		return base, false
	}
	tokenSrc := l.cfg.Layout.HostAgyToken(string(id))
	if _, err := os.Stat(tokenSrc); err != nil {
		base.Cause = contract.UsageSignInExpired
		return base, true
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		base.Cause = contract.UsageUnreachable
		return base, true
	}
	home := l.cfg.Layout.HostAgyUsage(hex.EncodeToString(raw[:]))
	tokenDest := filepath.Join(home, filepath.FromSlash(usageTokenRel))
	cliDir := filepath.Dir(tokenDest)
	tmpDir := filepath.Join(home, "tmp")
	for _, dir := range []string{cliDir, tmpDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			os.RemoveAll(home)
			base.Cause = contract.UsageUnreachable
			return base, true
		}
	}
	defer os.RemoveAll(home)
	copied, err := CopyToken(tokenSrc, cliDir)
	if err != nil {
		base.Cause = contract.UsageUnreachable
		return base, true
	}
	if err := os.Chmod(copied, 0o600); err != nil {
		os.Remove(copied)
		base.Cause = contract.UsageUnreachable
		return base, true
	}
	if err := os.Rename(copied, tokenDest); err != nil {
		os.Remove(copied)
		base.Cause = contract.UsageUnreachable
		return base, true
	}

	// A shared read outlives the caller that started it, so a navigating browser cannot kill an in-flight probe or poison the cache.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageTimeout)
	defer cancel()
	cmd := exec.Command(binary, "usage", "--json")
	cmd.Dir = home
	cmd.Env = usageEnvironment(os.Environ(), home, tmpDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr limitedBuffer
	stdout.limit, stderr.limit = usageMaxStdout, usageMaxStderr
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		base.Cause = contract.UsageUnreachable
		return base, true
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-readCtx.Done():
		killGroup(cmd)
		<-done
		base.Cause = contract.UsageUnreachable
		return base, true
	}
	if waitErr != nil {
		errText := stderr.buf.String()
		if strings.Contains(strings.ToLower(errText), "please sign in") {
			base.Cause = contract.UsageSignInExpired
			return base, true
		}
		if strings.Contains(errText, `unexpected argument "usage"`) {
			return base, false
		}
		base.Cause = contract.UsageUnreachable
		return base, true
	}
	windows, ok := parseUsageJSON(stdout.buf.Bytes())
	if !ok {
		base.Cause = contract.UsageUnreachable
		return base, true
	}
	observed := l.cfg.Now().UTC()
	base.ObservedAt = &observed
	base.Windows = windows
	return base, true
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if rem := b.limit - b.buf.Len(); rem > 0 {
		b.buf.Write(p[:min(len(p), rem)])
	}
	return len(p), nil
}

var usageDroppedEnv = []string{
	"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_PROJECT",
	"GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_QUOTA_PROJECT", "GOOGLE_GENAI_USE_VERTEXAI", "GCLOUD_PROJECT",
	"CLOUDSDK_CORE_PROJECT", "AGY_ACP_CCPA_PROJECT", "AGY_ACP_ENABLE_OAUTH", "GEMINI_HOME",
	"AGY_ACP_FORCE_FILE_STORAGE", "AGY_CLI_DISABLE_AUTO_UPDATE", "BROWSER", "PYTHONUNBUFFERED",
	"ELECTRON_RUN_AS_NODE", "CHROME_CRASHPAD_PIPE_NAME", "TMPDIR", "HOME", "USERPROFILE",
	"DISPLAY", "WAYLAND_DISPLAY", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY",
}

var usageCABundles = []string{
	"/etc/ssl/certs/ca-bundle.crt",
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/ssl/cert.pem",
}

// usageEnvironment builds T3's antigravityUsageEnvironment: private HOME/USERPROFILE, file storage, no auto-update, no GEMINI_HOME.
func usageEnvironment(base []string, home, tmp string) []string {
	var env []string
	hasCA, hasSSH, nix := false, false, ""
	for _, kv := range base {
		name, value, _ := strings.Cut(kv, "=")
		hasCA = hasCA || name == "SSL_CERT_FILE" || name == "SSL_CERT_DIR"
		hasSSH = hasSSH || (name == "SSH_CONNECTION" && value != "")
		if name == "NIX_SSL_CERT_FILE" {
			nix = value
		}
		if slices.Contains(usageDroppedEnv, strings.ToUpper(name)) {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+home,
		"USERPROFILE="+home,
		"TMPDIR="+tmp,
		"AGY_ACP_FORCE_FILE_STORAGE=1",
		"AGY_CLI_DISABLE_AUTO_UPDATE=true",
	)
	if !hasSSH {
		env = append(env, "SSH_CONNECTION=127.0.0.1 0 127.0.0.1 0")
	}
	if !hasCA {
		for _, candidate := range append([]string{nix}, usageCABundles...) {
			if candidate != "" && filepath.IsAbs(candidate) {
				if _, err := os.Stat(candidate); err == nil {
					env = append(env, "SSL_CERT_FILE="+candidate)
					break
				}
			}
		}
	}
	return env
}

type agyUsageOutput struct {
	Status  string `json:"status"`
	Command struct {
		Name string `json:"name"`
		Data struct {
			Groups []struct {
				Name    string `json:"name"`
				Buckets []struct {
					ID                string   `json:"id"`
					Name              string   `json:"name"`
					Window            string   `json:"window"`
					RemainingFraction *float64 `json:"remaining_fraction"`
					ResetTime         string   `json:"reset_time"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

func parseUsageJSON(raw []byte) ([]contract.UsageWindow, bool) {
	var out agyUsageOutput
	if err := json.Unmarshal(bytes.TrimSpace(raw), &out); err != nil || out.Status != "SUCCESS" || out.Command.Name != "usage" {
		return nil, false
	}
	var windows []contract.UsageWindow
	for _, group := range out.Command.Data.Groups {
		groupName := strings.TrimSpace(group.Name)
		for _, bucket := range group.Buckets {
			if bucket.RemainingFraction == nil || math.IsNaN(*bucket.RemainingFraction) || math.IsInf(*bucket.RemainingFraction, 0) {
				continue
			}
			used := math.Max(0, math.Min(100, (1-*bucket.RemainingFraction)*100))
			kind, seconds := contract.UsageWindowOther, int64(0)
			switch bucket.Window {
			case "5h":
				kind, seconds = contract.UsageWindowFiveHour, 5*3600
			case "weekly":
				kind, seconds = contract.UsageWindowWeekly, 7*86400
			}
			var reset time.Time
			if t, err := time.Parse(time.RFC3339, bucket.ResetTime); err == nil && t.Unix() > 0 {
				reset = t.UTC()
			}
			name := strings.TrimSpace(bucket.ID)
			if name == "" {
				name = strings.TrimSpace(bucket.Name)
			}
			// Leave Model empty for primary Gemini buckets so visibleWindows always shows them even at 0%
			// and outOfLimit tracks Gemini rather than 3P buckets.
			model := groupName
			if strings.HasPrefix(strings.ToLower(name), "gemini-") {
				model = ""
			}
			windows = append(windows, contract.UsageWindow{
				Name:        name,
				Kind:        kind,
				Model:       model,
				UsedPercent: used,
				Seconds:     seconds,
				ResetsAt:    reset,
			})
		}
	}
	if len(windows) == 0 {
		return nil, false
	}
	return windows, true
}

// GeminiHasHeadroom reports whether a fresh `agy usage` reading shows remaining Gemini quota
// (no active exhausted Gemini bucket), so a remembered `agy_limits` block can be lifted early.
func GeminiHasHeadroom(windows []contract.UsageWindow, now time.Time) bool {
	var gemini []contract.UsageWindow
	for _, w := range windows {
		if strings.HasPrefix(strings.ToLower(w.Name), "gemini-") {
			gemini = append(gemini, w)
		}
	}
	checked := gemini
	if len(checked) == 0 {
		checked = windows
	}
	if len(checked) == 0 {
		return false
	}
	for _, w := range checked {
		if math.Round(w.UsedPercent) >= 100 && (w.ResetsAt.IsZero() || w.ResetsAt.After(now)) {
			return false
		}
	}
	return true
}
