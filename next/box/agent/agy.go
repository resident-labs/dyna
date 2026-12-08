package agent

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/agy"
)

// agyContextFiles are the two instruction files PiG loads from its agent folder and from the parent of the work folder. agy reads
// only AGENTS.md in the work folder, which is the repository's own and stays agy's to read. The profile folder is a shared mount,
// so nothing is linked into it.
var agyContextFiles = []string{"/box/pi/AGENTS.md", "/box/work/AGENTS.md"}

// agyProjectInstructions reads each readable, non-empty file once, labelled as PiG labels a project context file in its prompt. The
// harness sends them with the session instructions on the first prompt. A file edited later applies at the next open of a session.
func agyProjectInstructions(paths []string) []string {
	var out []string
	for _, path := range paths {
		if data, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(data)) != "" {
			out = append(out, `<project_instructions path="`+path+`">`+"\n"+string(data)+"\n</project_instructions>")
		}
	}
	return out
}

// agyDynaPath is where the box serves the dyna tools' compact listing, which agy declares in full; Pi reads /dyna/.
// agySandboxPath serves box-local file (read, write, edit) and shell (bash, job) tools for agy.
const (
	agyDynaPath    = "/dyna-agy/"
	agySandboxPath = "/sandbox-agy/"
)

// openAgy opens the session's agy harness in place of PiG: the dyna tools, and GitHub's when the engine serves them, are its MCP servers.
// The host's account directory is mounted read-only for the token; agy's writable --gemini-dir lives in stateDir inside the box volume.
func openAgy(ctx context.Context, hello contract.BoxHelloResponse, proxy, workdir, sessions, stateDir string, contextFiles []string, activity *activity, notice func(string)) (*agy.Harness, error) {
	if hello.Agy == nil || hello.Agy.GeminiDir == "" {
		return nil, errors.New("the hello names the agy harness without its files")
	}
	// agy is pointed at the engine's exit for Google's hosts. Without the engine's word that it has one, or without the box's own listener,
	// there is nothing to point it at, so it is not started. The proxy is configured, not enforced: agy, or a command it runs, can still
	// connect without it.
	if hello.Agy.Exit == "" || proxy == "" {
		return nil, errors.New("agy is not started: the engine serves no agy exit, so agy's Google traffic would leave from this host; update the engine")
	}
	// Read before agy opens, which adds its own mirror file to the folder.
	var history string
	if hello.Handoff {
		var err error
		if history, err = handoffHistory(sessions); err != nil {
			return nil, err
		}
	}
	servers := []agy.MCPServer{
		{Name: "dyna", URL: "http://127.0.0.1:7781" + agyDynaPath},
		{Name: "sandbox", URL: "http://127.0.0.1:7781" + agySandboxPath},
	}
	if hello.GitHub {
		servers = append(servers, agy.MCPServer{Name: "github", URL: "http://127.0.0.1:7781" + contract.GitHubAgyPath})
	}
	h, err := agy.Open(ctx, agy.Config{
		Binary:              hello.Agy.Binary,
		GeminiDir:           stateDir,
		AccountDir:          hello.Agy.GeminiDir,
		Dir:                 workdir,
		SessionDir:          sessions,
		Model:               hello.Model,
		Instructions:        hello.Instructions,
		ProjectInstructions: agyProjectInstructions(contextFiles),
		ModelInstructions:   hello.ModelInstructions,
		MCPServers:          servers,
		Proxy:               proxy,
		New:                 hello.Fresh || hello.Handoff,
		Handoff:             history,
		HandoffGen:          hello.HandoffGen,
		Notice:              notice,
	})
	if err != nil {
		return nil, err
	}
	h.Activity = activity.set
	h.Finished = activity.finish
	return h, nil
}
