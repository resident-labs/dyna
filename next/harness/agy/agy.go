// Package agy drives Google's Antigravity CLI over ACP (`agy acp`, JSON-RPC on stdio) as a harness. It is a port of how T3
// Code runs the agent: the same launch command, environment, lifecycle, permission answers, steer and cancel behaviour.
// What Dyna adds is the mapping to harness.Harness and a Pi-format mirror file of the conversation (mirror.go).
package agy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/agy/handoff"
)

// MCPServer is a conversation-scoped Dyna transport.
type MCPServer = acp.MCPServer

// Config is what a session runs with.
type Config struct {
	Binary     string // /opt/agy/antigravity
	GeminiDir  string // --gemini-dir: this box's writable agy data and config folder
	AccountDir string // optional read-only host account mount whose antigravity-oauth-token is copied into GeminiDir on spawn
	Dir        string // cwd of the process and the session
	SessionDir string // the mirror file, the agy session id
	Model      contract.ModelChoice
	// Instructions (Dyna's session instructions) ride on the first prompt, as T3 puts its instructions (T3
	// orchestrationInstructions.ts t3AcpPromptWithInstructions, adapter.ts:10022). ModelInstructions are a context section,
	// resent when TransferModel changes them.
	Instructions, ModelInstructions string
	// ToolInstructions replaces main-session tool guidance for scoped workers.
	ToolInstructions string
	// CollectClosingTexts keeps whole closing replies for a workflow result schema.
	CollectClosingTexts bool
	// ProjectFiles are the AGENTS.md files read for every prompt into the project_context section, labelled as PiG labels
	// them, so an edit reaches a running session at its next prompt, as pi's project_context does.
	ProjectFiles    []string
	ReadFiles       harness.ReadFiles // fetch project files and input attachments from compute
	RestoreSkills   acp.RestoreSkills
	RestoreToolHelp acp.RestoreToolHelp
	MCPServers      []MCPServer
	GitHub          bool // Dyna supplies github_help, unlike a room server named github
	SearchWeb       bool // explicit native search_web grant for ordinary sessions only
	CoreTools       bool // core-tools-only mode: expose sandbox core tools only, no tool_search or legacy MCP guidance
	LegacyBox       bool // old box handoff and CLI compatibility; never set in a runtime
	// Proxy is the loopback address of the HTTPS proxy agy reaches Google through (host:port). It is set in agy's environment, with every
	// other proxy variable of the host dropped, and never left out by the caller that runs agy in a box.
	Proxy         string
	New           bool          // a fresh conversation instead of resuming the stored one
	Resume        string        // runtime only: exact mirror path to reopen with HandoffGen
	CancelTimeout time.Duration // wait for the prompt's response after session/cancel, then kill; default 15s as T3 (ARUN:92)
	Notice        func(string)  // out-of-turn warnings
	// Handoff is what a fresh agy session starts from, such as handoff.Recovery. It starts a fresh agy session (New, or one agy could not resume)
	// and rides once on that session's first prompt (handoff.Prompt, T3 ContextHandoffDelivery.ts withInlineContext). It is ignored when the
	// stored session resumes. It is kept in agy-session.json until agy has accepted the prompt, so a restart delivers it too.
	Handoff string
	// HandoffGen names this handoff. The same generation seen again is the session already opened for it, not a second one; a new generation
	// starts a fresh session with the new history. It is the engine's, and empty with no Handoff.
	HandoffGen string
}

// Harness drives one agy process and its conversation.
type Harness struct {
	// Activity hears what the turn is doing: each tool call.
	Activity func(contract.TurnID, contract.ActivityKind, string)
	// Finished hears each tool call as it ends.
	Finished func(contract.TurnID, contract.ToolFinished)

	cfg Config
	// The inactivity limits (turn.go); fields so a test can shorten them.
	promptInactivity, holdMax, watchEvery time.Duration
	done                                  chan struct{}
	doneOnce                              sync.Once
	lost                                  atomic.Bool
	starting                              sync.Mutex         // serializes spawning a process
	stopErr                               error              // guarded by starting; failed setup left an unconfirmed CLI
	cancelSetup                           context.CancelFunc // guarded by mu; Close interrupts a stalled restart

	fm      sync.Mutex // the mirror file: its path and entry count; if both are needed, lock mu first
	mirror  string
	nonce   int64
	entries int64

	mu         sync.Mutex
	handoff    string   // the handoff the next prompt carries, until agy has accepted a prompt that did
	gen        string   // the generation of the handoff, pending or delivered, that the session was opened for
	cleared    []string // the session files /clear left behind (sessionMeta.Cleared)
	hstatus    string   // the handoff's status (handoffstate.go)
	p          *process
	sessionID  string
	turn       *turn
	held       []contract.TurnInput // follow-ups waiting for the prompt response
	sections   []contract.ContextSection
	told       told            // what this native conversation acknowledged since its last compaction
	broken     bool            // agy's saved conversation fails every prompt (INVALID_THINKING_SIGNATURE); the next Start opens a new one
	detached   bool            // a turn ended with agy still running a tool call or a reply: Abort then cancels it (quirk 3)
	restart    bool            // a prompt ended in a failure found in the session log: the next use starts a new process (T3 runtimeRestartRequired)
	quarantine bool            // Stop was sent with no turn running: what agy does on its own is dropped until the next turn or process (T3 stoppedRunQuarantine, adapter.ts:9484, cleared 8902, 10627)
	blocked    bool            // the last turn ended in a limit or an account refusal: Compact sends no prompt (root ruling 5)
	idle       *turn           // what agy did with no turn running, until it is written to the mirror
	compacted  map[string]bool // compactions already seen, by id
	modelText  string
	context    int64 // input and cached tokens of the last prompt
	used       int64 // agy's usage_update
	commands   map[string]bool
	closed     bool

	delivered acp.Deliveries
}

var _ harness.Harness = (*Harness)(nil)

// process is one running `agy acp`.
type process struct {
	client  *acp.Process
	options []configOption

	resume                 bool // sessionCapabilities.resume
	image, audio, embedded bool // promptCapabilities
}

// configOption is a session config option. A choice is a value, or a group of choices (T3 ACPS:253-334 reads both).
type configOption struct {
	ID           string `json:"id"`
	CurrentValue string `json:"currentValue"`
	Options      []struct {
		Value   string `json:"value"`
		Options []struct {
			Value string `json:"value"`
		} `json:"options"`
	} `json:"options"`
}

func (o configOption) lists(value string) bool {
	for _, c := range o.Options {
		if c.Value == value || slices.ContainsFunc(c.Options, func(g struct {
			Value string `json:"value"`
		}) bool {
			return g.Value == value
		}) {
			return true
		}
	}
	return false
}

// ErrStateLost from Open means the requested runtime conversation cannot be
// resumed and no CLI was started or it was successfully stopped. Only an
// exact match permits the worker to report state loss to the engine.
var ErrStateLost = errors.New("agy runtime conversation is no longer available")

// A parked conversation failed during launch or native setup. No prompt ran
// and no CLI remains. Expose only the stage, never provider text or paths.
var (
	ErrResumeLaunch = errors.New("agy could not start the CLI to resume the parked conversation; no input was sent")
	ErrResumeFailed = errors.New("agy could not reopen the parked conversation; no input was sent")
)

// Open starts agy only after checking the caller's conversation choice. A
// runtime requests a fresh conversation or supplies an exact mirror and
// generation for a clean restart. Only old boxes infer a session from disk.
func Open(ctx context.Context, c Config) (*Harness, error) {
	h, err := Prepare(c)
	if err != nil {
		return nil, err
	}
	if err := h.Connect(ctx); err != nil {
		return nil, err
	}
	return h, nil
}

// Prepare loads the local conversation and handoff without starting agy. A box keeps this
// state if Connect cannot sign in, so it can report the refusal before taking any input.
func Prepare(c Config) (*Harness, error) {
	if c.Binary == "" || c.GeminiDir == "" || c.Dir == "" || c.SessionDir == "" {
		return nil, errors.New("agy needs Binary, GeminiDir, Dir and SessionDir")
	}
	if c.CancelTimeout == 0 {
		c.CancelTimeout = 15 * time.Second
	}
	if err := os.MkdirAll(c.SessionDir, 0o700); err != nil {
		return nil, err
	}
	var meta sessionMeta
	var err error
	if c.LegacyBox || !c.New {
		if meta, err = readMeta(c.SessionDir); err != nil {
			return nil, err
		}
	}
	switch {
	case c.LegacyBox:
		if c.Resume != "" {
			return nil, errors.New("a legacy agy box cannot request an exact runtime resume")
		}
	case c.New:
		if c.Resume != "" || c.Handoff != "" || c.HandoffGen != "" {
			return nil, errors.New("a fresh agy runtime binds context on its first turn")
		}
	default:
		if c.Handoff != "" || c.HandoffGen == "" || !filepath.IsAbs(c.Resume) {
			return nil, errors.New("agy runtime resume requires an exact mirror and generation, not history")
		}
		if err := verifyResume(c, meta); err != nil {
			return nil, err
		}
	}
	mirror := filepath.Join(c.SessionDir, meta.Mirror)
	h := &Harness{cfg: c, done: make(chan struct{}), modelText: c.ModelInstructions, nonce: time.Now().UnixNano(),
		promptInactivity: defaultPromptInactivity, holdMax: defaultHoldMax, watchEvery: defaultWatchEvery}
	delivered := meta.Status == handoffSending && handoffDelivered(mirror, meta.Gen)
	if !c.LegacyBox && meta.Status == handoffSending && !delivered {
		return nil, ErrStateLost
	}
	plan := planOpen(c, meta, delivered)
	if plan.notice != "" {
		h.notice(plan.notice)
	}
	h.handoff, h.gen, h.hstatus = plan.text, plan.gen, plan.status
	h.cleared = meta.Cleared
	fresh := plan.fresh
	if !fresh {
		h.sessionID, h.mirror = meta.SessionID, filepath.Join(c.SessionDir, meta.Mirror)
	}
	if h.sessionID == "" || meta.Mirror == "" {
		h.sessionID = ""
		if h.mirror, err = nextMirror(c.SessionDir); err != nil {
			return nil, err
		}
	} else {
		h.told.context, h.told.runtime = meta.Sections, meta.Runtime
		h.told.restore = meta.Restore
		h.told.tools = meta.Tools
		savedMode := meta.ToolMode
		if savedMode == "" {
			savedMode = contract.ToolModeLegacy
		}
		h.told.mode = savedMode
		if savedMode != h.toolMode() && h.told.context != nil {
			h.told.context = maps.Clone(h.told.context)
			delete(h.told.context, string(contract.ContextPreamble))
		}
	}
	return h, nil
}

// dropped is the ambient environment T3 removes so nothing but the profile decides the account (ASUP:62-82).
var dropped = []string{
	"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_LOCATION",
	"GOOGLE_CLOUD_QUOTA_PROJECT", "GOOGLE_GENAI_USE_VERTEXAI", "GCLOUD_PROJECT", "CLOUDSDK_CORE_PROJECT", "AGY_ACP_CCPA_PROJECT",
	"AGY_ACP_ENABLE_OAUTH", "GEMINI_HOME", "AGY_ACP_FORCE_FILE_STORAGE", "AGY_CLI_DISABLE_AUTO_UPDATE", AllowedMCPServersEnv, SearchWebEnv, CoreToolsEnv, "BROWSER",
	"PYTHONUNBUFFERED", "ELECTRON_RUN_AS_NODE", "CHROME_CRASHPAD_PIPE_NAME", "TMPDIR",
}

// proxyVars are the host's own proxy settings, which a proxied agy does not inherit.
var proxyVars = []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY"}

var caBundles = []string{"/etc/ssl/certs/ca-bundle.crt", "/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem"}

// browserCommand is BROWSER: a command that opens nothing and exits 0, as T3's helper does (ASUP:56-60, 198-200, 239): agy must
// never start a browser, and an exit of 0 keeps Python's webbrowser from trying another. T3's helper also prints the URL, which
// Dyna has no sign-in screen for. The command has no colon, which Python would split on (ASUP:430-431).
const browserCommand = `'/bin/sh' '-c' 'exit 0' '--' '%s'`

// AcpArgs is the command line of agy's ACP server: the login and agy's own data live under geminiDir, and extra flags (the login
// flow's --login) follow the subcommand.
func AcpArgs(geminiDir string, extra ...string) []string {
	return append(append([]string{"acp"}, extra...),
		"--gemini-dir", geminiDir,
		"--app-data-dir", "antigravity-acp",
		"--include-default-customizations=false",
		"--disable-telemetry",
	)
}

// Environment is T3's agent environment (ASUP:202-246). HOME and PATH come from base. T3's Electron-as-node variable is left
// out, as there is no helper to run with it. SSH_CONNECTION is the host's, else a fake one (ASUP:230-234), so the
// 1.5 CLI keeps the login in the profile and not in the OS keyring.
func Environment(base []string, geminiDir, tmp, proxy string) []string {
	var env []string
	hasCA, hasSSH, nix := false, false, ""
	for _, kv := range base {
		name, value, _ := strings.Cut(kv, "=")
		// T3 sets the CA file only when neither variable is defined at all (ASUP:225-229), and the host's SSH_CONNECTION when non-empty.
		hasCA = hasCA || name == "SSL_CERT_FILE" || name == "SSL_CERT_DIR"
		hasSSH = hasSSH || (name == "SSH_CONNECTION" && value != "")
		if name == "NIX_SSL_CERT_FILE" {
			nix = value
		}
		// T3 matches the names case-insensitively (ASUP:204-209).
		if proxy != "" && slices.Contains(proxyVars, strings.ToUpper(name)) {
			continue
		}
		if !slices.Contains(dropped, strings.ToUpper(name)) {
			env = append(env, kv)
		}
	}
	env = append(env, "GEMINI_HOME="+geminiDir, "AGY_ACP_FORCE_FILE_STORAGE=1", "AGY_CLI_DISABLE_AUTO_UPDATE=true",
		"BROWSER="+browserCommand, "PYTHONUNBUFFERED=1", "TMPDIR="+tmp)
	if !hasSSH {
		env = append(env, "SSH_CONNECTION=127.0.0.1 0 127.0.0.1 0")
	}
	if proxy != "" {
		// Configured, not enforced: a client that honours these sends its requests to the box's agy proxy, and one that ignores them connects
		// directly. Loopback is left out, which is how agy reaches its MCP servers.
		for _, name := range []string{"HTTPS_PROXY", "HTTP_PROXY"} {
			env = append(env, name+"=http://"+proxy, strings.ToLower(name)+"=http://"+proxy)
		}
		env = append(env, "NO_PROXY=127.0.0.1,localhost,::1", "no_proxy=127.0.0.1,localhost,::1")
	}
	if !hasCA {
		// Relative paths would resolve differently in the project directory (ASUP:443-469).
		for _, path := range append([]string{nix}, caBundles...) {
			if !filepath.IsAbs(path) {
				continue
			}
			if _, err := os.Stat(path); err == nil {
				env = append(env, "SSL_CERT_FILE="+path)
				break
			}
		}
	}
	return env
}

// Pin the ACP behavior as well as the supervisor's executable digest. A new
// release needs a new review of the hook, built-ins and bundled skills.
const supportedVersion = "1.5.26"

// parseVersion reads agy's version as T3 does, tolerating the historical agy_acp_server_ prefix (ASUP:62-66, quirk 32).
var versionPattern = regexp.MustCompile(`^(?:v|agy_acp_server_)?(\d+)\.(\d+)\.(\d+)`)

// minVersion is the first agy that offers every model to every ACP client. T3 refuses older ones (ASUP:70-88, AntigravityDriver.ts:
// 340-356) and its model manifest marks below 1.5.0 broken; there is no withdrawn build listed. The steering that 1.5.0 added
// (ASUP:77-85) is therefore always there. An agent that gives no parseable version is not refused, as in T3.
var minVersion = [3]int{1, 5, 1}

func versionRefused(version string) error {
	m := versionPattern.FindStringSubmatch(strings.TrimSpace(version))
	if m == nil {
		return nil
	}
	var v [3]int
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	if slices.Compare(v[:], minVersion[:]) < 0 {
		return fmt.Errorf("agy %s only serves allowlisted editors, not Dyna; use 1.5.1 or newer", version)
	}
	return nil
}

// Connect runs a live process with the conversation open on it, starting one if the last has gone.
func (h *Harness) Connect(ctx context.Context) error {
	h.starting.Lock()
	defer h.starting.Unlock()
	if h.stopErr != nil {
		return h.stopErr
	}
	h.mu.Lock()
	p, closed, restart, broken := h.p, h.closed, h.restart, h.broken
	h.restart = false
	h.mu.Unlock()
	if closed {
		return errors.New("agy harness is closed")
	}
	if h.StateLost() {
		return ErrStateLost
	}
	if broken && !h.cfg.LegacyBox {
		return errResumeRejected
	}
	if p != nil {
		if !restart {
			select {
			case <-p.client.Done():
			default:
				return nil
			}
		}
		if err := p.client.Kill(); err != nil {
			return err
		}
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("agy harness is closed")
	}
	ctx, cancel := context.WithCancel(ctx)
	h.cancelSetup = cancel
	h.mu.Unlock()
	defer func() {
		cancel()
		h.mu.Lock()
		h.cancelSetup = nil
		h.mu.Unlock()
	}()
	p, err := h.spawn(ctx)
	if err != nil {
		log.Printf("agy spawn failed: %s", safeMessage(err.Error()))
		return h.setupFailure(err, ErrResumeLaunch)
	}
	if err := h.setup(ctx, p); err != nil {
		if stopErr := p.client.Kill(); stopErr != nil {
			err = errors.Join(err, stopErr)
		}
		return h.setupFailure(err, ErrResumeFailed)
	}
	h.mu.Lock()
	h.p = p
	// A resumed native conversation retains the instructions it acknowledged.
	h.detached, h.quarantine = false, false
	h.mu.Unlock()
	return nil
}

// setupFailure runs under starting, after launch or setup has cleaned up.
// Only a cold reopen can report a refusal before consuming a turn. A restart
// within a running worker has no such guarantee.
func (h *Harness) setupFailure(err, refusal error) error {
	switch {
	case errors.Is(err, acp.ErrStopUnconfirmed):
		// Never retry over an unjoined CLI or let Close attest to its exit.
		h.stopErr = acp.ErrStopUnconfirmed
		h.doneOnce.Do(func() { close(h.done) })
		return h.stopErr
	case !h.cfg.LegacyBox && errors.Is(err, errResumeRejected):
		h.lost.Store(true)
		return ErrStateLost
	case h.p == nil && h.cfg.Resume != "" && err != ErrSignInRequired && err != ErrSubscriptionRequired:
		return refusal
	}
	return err
}

const (
	agyTokenRel      = "antigravity-acp/antigravity-oauth-token"
	maxAgyTokenBytes = 1 << 20
)

// syncToken copies the host's sign-in token from accountDir into this box's writable geminiDir as an opaque byte stream
// (mode 0600, atomic rename). It never parses, logs, or re-opens the token beyond the copy, and rejects symlinks, empty
// files, and oversized files with fixed error messages so token bytes never leak into logs.
func syncToken(accountDir, geminiDir string) error {
	appDir := filepath.Join(accountDir, "antigravity-acp")
	if info, err := os.Lstat(appDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("agy account token folder is missing or invalid")
	}
	srcPath := filepath.Join(accountDir, filepath.FromSlash(agyTokenRel))
	src, err := os.OpenFile(srcPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errors.New("agy account token file is missing or unreadable")
	}
	defer src.Close()
	if info, err := src.Stat(); err != nil || !info.Mode().IsRegular() {
		return errors.New("agy account token file is missing or unreadable")
	}
	dstDir := filepath.Join(geminiDir, "antigravity-acp")
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return fmt.Errorf("create agy app dir: %w", err)
	}
	tmp, err := os.CreateTemp(dstDir, ".dyna-token-*.tmp")
	if err != nil {
		return errors.New("could not create temporary agy token file")
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return errors.New("could not set mode on agy token file")
	}
	n, err := io.Copy(tmp, io.LimitReader(src, maxAgyTokenBytes+1))
	if err != nil {
		_ = tmp.Close()
		return errors.New("could not copy agy token file")
	}
	if n == 0 || n > maxAgyTokenBytes {
		_ = tmp.Close()
		return errors.New("agy token file is empty or too large")
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return errors.New("could not sync agy token file")
	}
	if err := tmp.Close(); err != nil {
		return errors.New("could not close agy token file")
	}
	if err := os.Rename(tmpPath, filepath.Join(geminiDir, filepath.FromSlash(agyTokenRel))); err != nil {
		return errors.New("could not install agy token file")
	}
	cleanup = false
	return nil
}

func (h *Harness) spawn(ctx context.Context) (*process, error) {
	allowed := allowedMCPServers(h.cfg.MCPServers)
	policy, err := writeAccountConfig(h.cfg.GeminiDir, allowed, h.cfg.LegacyBox)
	if err != nil {
		return nil, err
	}
	if h.cfg.AccountDir != "" {
		if err := syncToken(h.cfg.AccountDir, h.cfg.GeminiDir); err != nil {
			return nil, err
		}
	}
	adapter := acp.Adapter{
		Agent: "Antigravity ACP Server", Version: supportedVersion, Protocol: 2, // T3 asks for 2; agy answers 1
		Policy: policy, Servers: h.cfg.MCPServers,
		Command: func(tmp string) *exec.Cmd {
			cmd := exec.Command(h.cfg.Binary, AcpArgs(h.cfg.GeminiDir)...)
			cmd.Dir = h.cfg.Dir
			cmd.Env = append(Environment(os.Environ(), h.cfg.GeminiDir, tmp, h.cfg.Proxy), AllowedMCPServersEnv+"="+strings.Join(allowed, ","))
			if h.cfg.SearchWeb {
				cmd.Env = append(cmd.Env, SearchWebEnv+"=1")
			}
			if h.cfg.CoreTools {
				cmd.Env = append(cmd.Env, CoreToolsEnv+"=1")
			}
			return cmd
		},
	}
	var client *acp.Process
	if h.cfg.LegacyBox {
		client, err = adapter.LaunchLegacyBox(ctx, h.handler(), versionRefused)
	} else {
		client, err = adapter.Launch(ctx, h.handler())
	}
	if err != nil {
		return nil, err
	}
	caps := client.Capabilities
	return &process{client: client, image: caps.Prompt.Image, audio: caps.Prompt.Audio, embedded: caps.Prompt.EmbeddedContext, resume: caps.Session.Resume != nil}, nil
}

// setup authenticates and opens the authorized conversation only after the
// shared ACP launch checks have succeeded.
func (h *Harness) setup(ctx context.Context, p *process) error {
	if err := h.authenticate(ctx, p); err != nil {
		return err
	}
	err := h.openSession(ctx, p, h.sessionID)
	// T3 authenticates again and retries the session setup once when it fails with auth-required, -32000 (ARUN:2411-2455, 2525-2531).
	if errors.Is(err, ErrSignInRequired) {
		if err = h.authenticate(ctx, p); err == nil {
			err = h.openSession(ctx, p, h.sessionID)
		}
	}
	if h.cfg.LegacyBox && errors.Is(err, errResumeRejected) {
		return h.resumeFailed(ctx, p)
	}
	return err
}

// errResumeRejected is agy refusing to resume the stored conversation: it has no such session any more, or cannot resume at all.
// Neither a process that exited nor a sign-in error is this.
var errResumeRejected = errors.New("agy could not resume its conversation")

// resumeFailed starts a fresh session in place of the one agy cannot resume. It starts from a handoff still owed, else from the
// recovery notice: the earlier conversation is in the transcript, not replayed.
func (h *Harness) resumeFailed(ctx context.Context, p *process) error {
	carried, gen := h.replacementHandoff()
	h.notice("agy's saved conversation could not be resumed; a new one is opened, and the transcript keeps the earlier one")
	return h.newSession(ctx, p, carried, gen)
}

// replacementHandoff is what a session that replaces one agy cannot go on with starts from, in the same generation: the handoff the
// generation still owes, else the recovery notice. After a /clear the notice is safe too: an agent reads its transcript only from the
// latest clear.
func (h *Harness) replacementHandoff() (text, gen string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.handoff != "" {
		return h.handoff, h.gen
	}
	return handoff.Recovery, h.gen
}

// authenticate signs in with oauth-personal, the only method Dyna uses. An agent with no sign-in is ASUP:167-177.
func (h *Harness) authenticate(ctx context.Context, p *process) error {
	err := p.client.Call(ctx, "authenticate", map[string]any{"methodId": "oauth-personal"}, nil)
	var rpc *acp.Error
	if errors.As(err, &rpc) && strings.Contains(rpc.Message, "SUBSCRIPTION_REQUIRED") {
		return ErrSubscriptionRequired
	}
	if errors.As(err, &rpc) && (rpc.Code == -32000 || (rpc.Code == -32603 && strings.HasPrefix(rpc.Message, "No browser is available here"))) {
		return ErrSignInRequired
	}
	if err != nil {
		return h.exitError("authenticate", err, p)
	}
	return nil
}

// exitError is what a failed call shows. T3 never shows agy's own text for a failed call or an exit: a process exit is "provider
// process exited" with only its status, an auth-required error a fixed sign-in message, and any other error a category (provider-core
// failure.ts:curatedCauseMessages, AntigravityAuth.ts:safeAuthFailure). What agy said goes to the box log instead.
func (h *Harness) exitError(what string, err error, p *process) error {
	if errors.Is(err, acp.ErrClosed) {
		if status := p.client.ExitStatus(); status != "" {
			log.Printf("agy exited during %s (%s): %s", what, status, safeMessage(p.client.Stderr()))
		} else {
			log.Printf("agy exited during %s: %s", what, safeMessage(p.client.Stderr()))
		}
		return fmt.Errorf("agy exited unexpectedly during %s; its output is in the box log", what)
	}
	var rpc *acp.Error
	if !errors.As(err, &rpc) {
		log.Printf("agy %s: %s", what, safeMessage(err.Error()))
		return fmt.Errorf("agy %s failed", what)
	}
	log.Printf("agy %s: %s", what, safeMessage(err.Error()))
	switch {
	case rpc.Code == -32000:
		return ErrSignInRequired
	case what == "session/new" && rpc.Code == -32603:
		return errors.New("agy authenticated, but could not start a session or load models")
	}
	return fmt.Errorf("agy %s failed (code %d); its message is in the box log", what, rpc.Code)
}

// current is every context section the session should be told, the model's guidance first.
func (h *Harness) current(files map[string][]byte) []contract.ContextSection {
	var all []contract.ContextSection
	if h.modelText != "" {
		all = append(all, contract.ContextSection{Key: "model_instructions", Text: h.modelText})
	}
	var project []string
	for _, path := range h.cfg.ProjectFiles {
		if data := files[path]; strings.TrimSpace(string(data)) != "" {
			project = append(project, `<project_instructions path="`+path+`">`+"\n"+string(data)+"\n</project_instructions>")
		}
	}
	if len(project) > 0 {
		all = append(all, contract.ContextSection{Key: "project_context", Text: strings.Join(append([]string{"Project-specific instructions and guidelines:"}, project...), "\n\n")})
	}
	return append(all, h.sections...)
}

// openSession resumes the conversation, or starts one when there is none, and applies the model. agy keeps its
// conversations under --gemini-dir/antigravity-acp (--app-data-dir is joined under --gemini-dir), so they live with the login
// and not in SessionDir. Nothing is appended to agy's system prompt: T3 appends only a session-invariant block
// (ASUP:87-105), and Dyna has none. Instructions ride on the first prompt and later changes as diffs (prompt.go).
func (h *Harness) openSession(ctx context.Context, p *process, resume string) error {
	params := map[string]any{"cwd": h.cfg.Dir, "mcpServers": p.client.Servers}
	var res struct {
		SessionID     string         `json:"sessionId"`
		ConfigOptions []configOption `json:"configOptions"`
		Modes         struct {
			Current string `json:"currentModeId"`
		} `json:"modes"`
	}
	// T3 has no fallback: a conversation agy cannot resume fails the open (ARUN:2463-2490), and so does an agent that does not
	// advertise resume.
	id := resume
	if resume != "" {
		if !p.resume {
			return fmt.Errorf("%w: agy does not advertise session/resume", errResumeRejected)
		}
		params["sessionId"] = resume
		if err := p.client.Call(ctx, "session/resume", params, &res); err != nil {
			failed := h.exitError("session/resume", err, p)
			var rpc *acp.Error
			// A runtime needs positive evidence of a missing conversation.
			// Never interpret an unknown RPC or account failure as state loss.
			if errors.As(err, &rpc) {
				missing := rpc.Code == -32602 && rpc.Message == "session not found"
				if missing || h.cfg.LegacyBox && !errors.Is(failed, ErrSignInRequired) && classify(rpc.Message, time.Now(), true) == nil {
					return fmt.Errorf("%w: %w", errResumeRejected, failed)
				}
			}
			return failed
		}
	} else {
		if err := p.client.Call(ctx, "session/new", params, &res); err != nil {
			return h.exitError("session/new", err, p)
		}
		id = res.SessionID
	}
	if strings.TrimSpace(id) == "" || (resume != "" && res.SessionID != "" && res.SessionID != resume) {
		return errors.New("agy returned an invalid conversation identity")
	}
	p.options = res.ConfigOptions
	// A new conversation gets a new mirror file.
	mirror := h.mirrorPath()
	if resume == "" {
		var err error
		if mirror, err = nextMirror(h.cfg.SessionDir); err != nil {
			return err
		}
	}
	h.mu.Lock()
	h.sessionID = id
	h.mu.Unlock()
	h.fm.Lock()
	h.mirror = mirror
	h.fm.Unlock()
	if err := h.writeState(); err != nil {
		return err
	}
	// Dyna answers permissions itself, as T3's full-access mode does, which keeps agy in `default` (T3 antigravitySessionMode,
	// ASUP:170-185: yolo and auto_edit stay default); a session that resumed in another mode is put back.
	if res.Modes.Current != "" && res.Modes.Current != "default" {
		if err := p.client.Call(ctx, "session/set_mode", map[string]any{"sessionId": id, "modeId": "default"}, nil); err != nil {
			return h.exitError("session/set_mode", err, p)
		}
	}
	return h.applyModel(ctx, p)
}

func (h *Harness) notice(text string) {
	if h.cfg.Notice != nil {
		h.cfg.Notice(text)
	} else {
		log.Print(text)
	}
}

// applyModel sets the configured model and thinking level; agy's cold resume reports its default (quirk 26), so it runs
// after every new and resume. A value agy does not list is the agent's refusal.
func (h *Harness) applyModel(ctx context.Context, p *process) error {
	h.mu.Lock()
	model, sid := h.cfg.Model, h.sessionID
	h.mu.Unlock()
	for _, set := range []struct{ id, value string }{{"model", model.ID}, {"thought_level", string(model.Thinking)}} {
		if set.value == "" {
			continue
		}
		listed := slices.ContainsFunc(p.options, func(o configOption) bool { return o.ID == set.id && o.lists(set.value) })
		if !listed {
			return fmt.Errorf("%w: agy does not list %s %q", harness.ErrRefused, set.id, set.value)
		}
		var res struct {
			ConfigOptions []configOption `json:"configOptions"`
		}
		err := p.client.Call(ctx, "session/set_config_option", map[string]any{"sessionId": sid, "configId": set.id, "value": set.value}, &res)
		var rpc *acp.Error
		if errors.As(err, &rpc) {
			// agy's own text is not shown (T3 safeAuthFailure, AntigravityAuth.ts:146-173 shows a fixed message); it goes to the box log.
			log.Printf("agy set_config_option %s: %s", set.id, safeMessage(rpc.Error()))
			return fmt.Errorf("%w: agy did not accept %s %q (code %d)", harness.ErrRefused, set.id, set.value, rpc.Code)
		}
		if err != nil {
			return h.exitError("session/set_config_option", err, p)
		}
		if res.ConfigOptions != nil {
			p.options = res.ConfigOptions
		}
	}
	return nil
}

// StateLost reports a rejected native session or an ACP process that disappeared
// with a prompt outstanding. Never resume it: the CLI can continue on its own
// before attaching MCP. Normal Close and answered refusals do not set it.
func (h *Harness) StateLost() bool { return h.lost.Load() }

func (h *Harness) notePromptLoss(err error) {
	if !h.cfg.LegacyBox && (errors.Is(err, acp.ErrClosed) || errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrClosed)) {
		h.lost.Store(true)
	}
}

// Done closes when the harness is closed, or when agy exited and could not be started again.
func (h *Harness) Done() <-chan struct{} { return h.done }

// SessionFile is the mirror file.
func (h *Harness) SessionFile() string { return h.mirrorPath() }

func (h *Harness) mirrorPath() string {
	h.fm.Lock()
	defer h.fm.Unlock()
	return h.mirror
}

// CanPark reports whether the worker can close this idle runtime for exact
// resume. The worker must exclude new operations through Close and check its
// result; this only checks work and handoff state private to the harness.
func (h *Harness) CanPark() bool {
	if !h.starting.TryLock() {
		return false
	}
	defer h.starting.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.StateLost() || h.broken || h.restart || h.stopErr != nil || h.gen == "" || h.sessionID == "" {
		return false
	}
	if h.turn != nil || len(h.held) != 0 || h.detached || h.hstatus == handoffSending {
		return false
	}
	if t := h.idle; t != nil && (t.holding() || t.openCalls != 0 || len(t.blocks) != 0 || t.err != nil) {
		return false
	}
	// A refused reopen never started a prompt. The worker can release its
	// slot after checking the original generation and transcript again.
	if h.p == nil {
		return h.cfg.Resume != "" && h.gen == h.cfg.HandoffGen
	}
	if !h.p.resume {
		return false
	}
	select {
	case <-h.p.client.Done():
		return false
	default:
		return true
	}
}

// Close serializes with a possible restart so it cannot leave a new CLI behind.
func (h *Harness) Close() error {
	h.mu.Lock()
	h.closed = true
	if h.cancelSetup != nil {
		h.cancelSetup()
	}
	h.mu.Unlock()
	h.starting.Lock()
	defer h.starting.Unlock()
	h.mu.Lock()
	p, t := h.p, h.turn
	h.mu.Unlock()
	if t != nil {
		t.stopReads()
	}
	err := h.stopErr
	if p != nil {
		err = errors.Join(err, p.client.Close())
	}
	h.doneOnce.Do(func() { close(h.done) })
	return err
}
