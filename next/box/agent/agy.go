package agent

import (
	"context"
	"errors"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/agy"
	"github.com/resident-labs/dyna/harness/agy/handoff"
)

// agyContextFiles are the two instruction files PiG loads from its agent folder and from the parent of the work folder. agy reads
// only AGENTS.md in the work folder, which is the repository's own and stays agy's to read. The profile folder is a shared mount,
// so nothing is linked into it; the harness reads them for every prompt.
var agyContextFiles = []string{"/box/pi/AGENTS.md", "/box/work/AGENTS.md"}

// agyDynaPath is where the box serves the dyna tools' compact listing, which agy declares in full; Pi reads /dyna/.
// agySandboxPath serves box-local file (read, write, edit) and shell (bash, job) tools for agy.
const (
	agyDynaPath    = "/dyna-agy/"
	agySandboxPath = "/sandbox-agy/"
)

// An account refusal leaves the box up to report a setup failure. The channel calls setupTurn
// serially, before a conversation can be bound or deliveries acknowledged. A replay of the same
// turn gets the same refusal; only a new turn can try connecting again.
type agySession struct {
	*agy.Harness
	refusal     error
	refusedTurn contract.TurnID
}

func (s *agySession) setupTurn(turn contract.TurnID) (func(context.Context) error, error) {
	if s.refusal == nil {
		return nil, nil
	}
	if s.refusedTurn == "" || s.refusedTurn == turn {
		s.refusedTurn = turn
		return nil, s.refusal
	}
	return func(ctx context.Context) error {
		limited, cancel := context.WithTimeout(ctx, box.SessionStartupBudget)
		defer cancel()
		s.refusal = s.Connect(limited)
		s.refusedTurn = turn
		return s.refusal
	}, nil
}

// openAgy opens the session's agy harness in place of PiG: the dyna tools, and GitHub's when the engine serves them, are its MCP servers.
// The host's account directory is mounted read-only for the token; agy's writable --gemini-dir lives in stateDir inside the box volume.
func openAgy(ctx context.Context, hello contract.BoxHelloResponse, proxy, workdir, sessions, stateDir string, contextFiles []string, activity *activity, notice func(string)) (*agySession, error) {
	if hello.Agy == nil || hello.Agy.GeminiDir == "" {
		return nil, errors.New("the hello names the agy harness without its files")
	}
	// agy is pointed at the engine's exit for Google's hosts. Without the engine's word that it has one, or without the box's own listener,
	// there is nothing to point it at, so it is not started. The proxy is configured, not enforced: agy, or a command it runs, can still
	// connect without it.
	if hello.Agy.Exit == "" || proxy == "" {
		return nil, errors.New("agy is not started: the engine serves no agy exit, so agy's Google traffic would leave from this host; update the engine")
	}
	// A handoff from an engine that binds no conversation starts from the recovery notice; one that binds sends its own with the turn.
	var history string
	if hello.Handoff {
		history = handoff.Recovery
	}
	servers := []agy.MCPServer{
		{Name: "dyna", URL: "http://127.0.0.1:7781" + agyDynaPath},
		{Name: "sandbox", URL: "http://127.0.0.1:7781" + agySandboxPath},
	}
	if hello.GitHub {
		servers = append(servers, agy.MCPServer{Name: "github", URL: "http://127.0.0.1:7781" + contract.GitHubAgyPath})
	}
	return startAgySession(ctx, agy.Config{
		Binary:            hello.Agy.Binary,
		GeminiDir:         stateDir,
		AccountDir:        hello.Agy.GeminiDir,
		Dir:               workdir,
		SessionDir:        sessions,
		Model:             hello.Model,
		Instructions:      hello.Instructions,
		ProjectFiles:      contextFiles,
		ReadFiles:         compute.ReadFiles,
		ModelInstructions: hello.ModelInstructions,
		MCPServers:        servers,
		LegacyBox:         true,
		SearchWeb:         true, // retain the existing in-box main session search grant
		Proxy:             proxy,
		New:               hello.Fresh || hello.Handoff,
		Handoff:           history,
		HandoffGen:        hello.HandoffGen,
		Notice:            notice,
	}, activity)
}

// A refusal keeps both an in-box session and a provider conversation available
// to report the failure without consuming input. Only a new turn can retry.
func startAgySession(ctx context.Context, cfg agy.Config, activity *activity) (*agySession, error) {
	h, err := agy.Prepare(cfg)
	if err != nil {
		return nil, err
	}
	err = h.Connect(ctx)
	switch err {
	case agy.ErrSignInRequired, agy.ErrSubscriptionRequired:
		// A box can start with no turn waiting. This notice does not wake it.
		cfg.Notice(err.Error())
	case nil:
	default:
		return nil, err
	}
	h.Activity = activity.set
	h.Finished = activity.finish
	return &agySession{Harness: h, refusal: err}, nil
}
