package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/resident-labs/dyna/contract"
)

// Adapter describes one reviewed release of an official CLI. The supervisor
// pins its executable; the adapter supplies its supported invocation and the
// exact policy files it wrote in the conversation's private state directory.
// Never put account data in Policy. No command, policy or version defaults.
type Adapter struct {
	Agent, Version    string
	Protocol          int  // protocol to request; supported agents negotiate ACP 1
	CompactionUpdates bool // opt in to ACP session compaction notifications
	Command           func(tmp string) *exec.Cmd
	Policy            map[string][]byte
	Servers           []MCPServer
}

// MCPServer names a Dyna-owned HTTP transport, never a child command. The
// worker supplies the conversation's loopback port and scoped headers.
type MCPServer struct {
	Name, URL string
	Headers   map[string]string
}

// Capabilities are optional features, not permission to run any native tool.
type Capabilities struct {
	Meta        json.RawMessage `json:"_meta"`
	LoadSession bool            `json:"loadSession"`
	MCP         struct {
		HTTP bool `json:"http"`
	} `json:"mcpCapabilities"`
	Prompt struct {
		Image           bool `json:"image"`
		Audio           bool `json:"audio"`
		EmbeddedContext bool `json:"embeddedContext"`
	} `json:"promptCapabilities"`
	Session struct {
		Resume *json.RawMessage `json:"resume"`
	} `json:"sessionCapabilities"`
}

func (a Adapter) verifyPolicy() error {
	if len(a.Policy) == 0 {
		return errors.New("ACP tool policy is missing")
	}
	for path, want := range a.Policy {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || len(want) == 0 || info.Size() != int64(len(want)) {
			return fmt.Errorf("missing or invalid ACP policy file %s", filepath.Base(path))
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			return fmt.Errorf("ACP policy file %s changed", filepath.Base(path))
		}
	}
	return nil
}

func servers(list []MCPServer, legacy bool) ([]map[string]any, error) {
	if len(list) == 0 {
		return nil, errors.New("ACP needs a Dyna tool transport")
	}
	names := map[string]bool{}
	var wire []map[string]any
	var origin, scope string
	for _, s := range list {
		if err := contract.ValidateMCPName(s.Name); err != nil {
			return nil, err
		}
		u, err := url.Parse(s.URL)
		if err != nil || u.Scheme != "http" || u.User != nil || u.Hostname() != "127.0.0.1" || names[s.Name] {
			return nil, errors.New("invalid or duplicate ACP tool server")
		}
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return nil, errors.New("ACP tool server needs a loopback port")
		}
		if legacy {
			switch s.Name {
			case "dyna", "sandbox", "github":
			default:
				return nil, errors.New("unrecognized legacy ACP tool server")
			}
		} else {
			token := s.Headers["X-Dyna-Conversation"]
			if token == "" || len(s.Headers) != 1 || origin != "" && (u.Host != origin || token != scope) {
				return nil, errors.New("ACP tools must share one scoped conversation transport")
			}
			origin, scope = u.Host, token
		}
		names[s.Name] = true
		headers := []map[string]string{}
		for _, name := range slices.Sorted(maps.Keys(s.Headers)) {
			headers = append(headers, map[string]string{"name": name, "value": s.Headers[name]})
		}
		wire = append(wire, map[string]any{"type": "http", "name": s.Name, "url": s.URL, "headers": headers})
	}
	return wire, nil
}

// Launch verifies the policy before exec and again after initialize. Only
// then may the provider authenticate or open a new or authorized session.
func (a Adapter) Launch(ctx context.Context, handler Handler) (*Process, error) {
	return a.launch(ctx, handler, nil)
}

// LaunchLegacyBox keeps the pre-migration in-box CLI's version rule. It may
// update its own settings after launch. Remove this entry point with that
// caller; provider runtimes must always use Launch.
func (a Adapter) LaunchLegacyBox(ctx context.Context, handler Handler, checkVersion func(string) error) (*Process, error) {
	return a.launch(ctx, handler, checkVersion)
}

func (a Adapter) launch(ctx context.Context, handler Handler, legacyVersion func(string) error) (proc *Process, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.Agent == "" || a.Version == "" || a.Protocol < 1 || a.Command == nil {
		return nil, errors.New("incomplete ACP adapter")
	}
	wire, err := servers(a.Servers, legacyVersion != nil)
	if err != nil {
		return nil, err
	}
	if err := a.verifyPolicy(); err != nil {
		return nil, err
	}
	p, err := start(a.Command, handler)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			if stopErr := p.Kill(); stopErr != nil {
				err = errors.Join(err, stopErr)
			}
		}
	}()
	var init struct {
		Version int                            `json:"protocolVersion"`
		Info    struct{ Name, Version string } `json:"agentInfo"`
		Caps    *Capabilities                  `json:"agentCapabilities"`
	}
	capabilities := map[string]any{"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false}
	if a.CompactionUpdates {
		capabilities["session"] = map[string]any{"compaction": struct{}{}}
	}
	err = p.Client.Call(ctx, "initialize", map[string]any{
		"protocolVersion":    a.Protocol,
		"clientInfo":         map[string]any{"name": "dyna", "title": "Dyna", "version": "0.1"},
		"clientCapabilities": capabilities,
	}, &init)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("ACP initialization failed")
	}
	p.Servers = wire
	if init.Caps != nil {
		p.Capabilities = *init.Caps
	}
	if legacyVersion != nil {
		if err := legacyVersion(init.Info.Version); err != nil {
			return nil, err
		}
		return p, nil
	}
	if init.Version != 1 || init.Info.Name != a.Agent || init.Info.Version != a.Version || init.Caps == nil {
		return nil, fmt.Errorf("unsupported ACP agent: expected %s %s (protocol 1)", a.Agent, a.Version)
	}
	if err := a.verifyPolicy(); err != nil {
		return nil, err
	}
	// A long-lived agent may reload its files. Do not dispatch another call
	// (including a prompt, resume or compaction) after the policy disappears.
	p.Client.beforeCall = func() error {
		if err := a.verifyPolicy(); err != nil {
			p.stopGroup()
			return err
		}
		return nil
	}
	return p, nil
}
