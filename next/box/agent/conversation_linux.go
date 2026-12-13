package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/dynaext"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/agy"
	"github.com/resident-labs/dyna/harness/pig"
)

// RunConversation serves one engine-bound generation. The supervisor supplies
// its private home, empty cwd and engine link. No box setup, local workspace
// tools or restoration from the engine's visible transcript happens here.
func RunConversation(ctx context.Context, link *http.Client) error {
	return runConversation(ctx, link, box.AgyBinary, "/run/dyna/account", provider.AgyProxy(ctx))
}

func runConversation(ctx context.Context, link *http.Client, agyBinary, accountDir, agyProxy string) (err error) {
	if link == nil || link.Transport == nil {
		return errors.New("conversation needs a bound engine link")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client := newClient(link)
	hello, err := client.runtimeHello(ctx)
	if err != nil {
		return err
	}
	if err := ai.ConfigureHTTPDispatcher(int(contract.ModelWireIdleTimeout.Milliseconds())); err != nil {
		return err
	}
	go client.Run(ctx)
	if hello.Agent {
		return errors.New("an agent conversation needs its own runner")
	}
	sessions := filepath.Join(home, "sessions")
	transcript := NewTranscript(client, sessions)
	resume, err := transcript.openConversation(hello, provider.Resuming(ctx))
	if err != nil {
		if provider.Resuming(ctx) {
			return provider.ErrStateLost
		}
		return err
	}
	runner := &Runner{}
	remote := compute.NewRemote(link)
	runner.Context = remote.Context
	runner.Attach = func(ctx context.Context, input contract.TurnInput) (contract.TurnInput, error) {
		return remote.Attach(ctx, runner.Turn(), input)
	}
	interrupts := dynaext.NewInterrupts()
	runner.Steered = func(sender contract.Interrupt) {
		interrupts.Send(sender)
		remote.StepAside(ctx, runner.Turn(), sender)
	}
	dyna, err := remote.Dyna(hello.Discord, runner.Turn)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	var sandbox *sandboxmcp.Server
	if hello.Harness == contract.HarnessAgy {
		sandbox = sandboxmcp.New(remote, runner.Turn)
		mux.Handle(agySandboxPath, sandbox)
		mux.Handle(agyDynaPath, dyna.Agy())
	} else {
		mux.Handle("/dyna/", dyna)
	}
	server, err := serveConversation(ctx, link, runner.ModelPin, mux)
	if err != nil {
		return err
	}
	defer server.Close()
	notice := func(text string) {
		go func() {
			if err := client.Notice(ctx, text); err != nil {
				log.Printf("conversation notice: %v", err)
			}
		}()
	}
	activity := &activity{}
	var h boxHarness
	var file func() string
	var canPark func() bool
	switch hello.Harness {
	case contract.HarnessPig:
		agentDir := filepath.Join(home, "pi")
		if err := os.MkdirAll(agentDir, 0700); err != nil {
			return err
		}
		writeModels := func(models []contract.TextOnlyModel) error {
			data, err := json.Marshal(server.Models(models...))
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(agentDir, "models.json"), data, 0600)
		}
		if err := writeModels(hello.TextOnlyModels); err != nil {
			return err
		}
		runner.Models = writeModels
		d := pig.DynaServer(dyna.Description(), !hello.Root, hello.Advisor)
		d.URL, d.Headers = server.URL+"/dyna/", server.Headers
		servers := server.roomMCP(hello.MCP)
		servers["dyna"] = d
		if _, taken := servers["github"]; hello.GitHub && !taken {
			github := pig.GitHubServer()
			github.URL, github.Headers = server.URL+"/github/", server.Headers
			servers["github"] = github
		}
		if err := pig.WriteMCPConfig(filepath.Join(agentDir, "mcp.json"), servers); err != nil {
			return err
		}
		marker := filepath.Join(home, "handoff-gen")
		var record handoffRecord
		if resume != "" {
			record, err = adoptHandoff(contract.BoxHelloResponse{}, marker)
			if err != nil || !record.Bound || record.Gen != hello.Generation || (record.Status != handoffAccepted && record.Status != handoffCleared) {
				return provider.ErrStateLost
			}
		}
		readImage := func(ctx context.Context, path string) ([]byte, error) {
			files, err := remote.ReadFiles(ctx, runner.Turn(), []string{path})
			if err != nil {
				return nil, err
			}
			data, ok := files[path]
			if !ok {
				return nil, syscall.ENOENT
			}
			return data, nil
		}
		session, err := pig.Open(ctx, pig.Config{
			Dir: cwd, AgentDir: agentDir, SessionDir: sessions, Model: hello.Model, CompactTokens: hello.CompactTokens,
			Instructions: hello.Instructions, ModelInstructions: hello.ModelInstructions, Notice: notice,
			New: resume == "", Resume: resume, Bare: true, MCPDir: agentDir, SkipBuiltinTools: true,
			Extensions: []extension.InlineExtension{dynaext.Extension(dynaext.Config{
				Tools: remote, Dyna: dyna, Turn: runner.Turn, ReadImage: readImage, Interrupts: interrupts,
			}), pig.CodemodeExtension()},
		})
		if err != nil {
			return err
		}
		session.Activity, session.Finished = activity.set, activity.finish
		file = session.SessionFile
		pi := &handoffStart{boxHarness: session, file: file, sessions: sessions, path: marker, rec: record}
		h = pi
		canPark = func() bool {
			pi.mu.Lock()
			defer pi.mu.Unlock()
			return pi.rec.Bound && pi.rec.Gen == hello.Generation && (pi.rec.Status == handoffAccepted || pi.rec.Status == handoffCleared)
		}
	case contract.HarnessAgy:
		if agyProxy == "" {
			return errors.New("agy runtime requires its provider's outbound proxy")
		}
		servers := []agy.MCPServer{
			{Name: "dyna", URL: server.URL + agyDynaPath, Headers: server.Headers},
			{Name: "sandbox", URL: server.URL + agySandboxPath, Headers: server.Headers},
		}
		if hello.GitHub {
			servers = append(servers, agy.MCPServer{Name: "github", URL: server.URL + contract.GitHubAgyPath, Headers: server.Headers})
		}
		cfg := agy.Config{
			Binary: agyBinary, Proxy: agyProxy, GeminiDir: filepath.Join(home, "agy"), AccountDir: accountDir, Dir: cwd, SessionDir: sessions,
			Model: hello.Model, Instructions: hello.Instructions, ModelInstructions: hello.ModelInstructions, Notice: notice,
			MCPServers: servers, ReadFiles: remote.ReadFiles, New: resume == "",
		}
		if resume != "" {
			cfg.Resume, cfg.HandoffGen = resume, hello.Generation
		}
		session, err := agy.Open(ctx, cfg)
		if err == agy.ErrStateLost {
			return provider.ErrStateLost
		}
		if err != nil {
			return err
		}
		session.Activity, session.Finished = activity.set, activity.finish
		sandbox.BindAgy(session)
		h, file, canPark = session, session.SessionFile, session.CanPark
	}
	defer func() {
		cancel()
		if err == context.Canceled {
			err = nil
		}
		err = errors.Join(err, h.Close())
	}()
	files := func() []string { return []string{file()} }
	runner.Harness = h
	runner.Sink = endedSink{turnReporter: conversationReporter{client}, transcript: transcript, files: files}
	activityTicks := time.NewTicker(time.Second)
	defer activityTicks.Stop()
	go activity.run(ctx, activityTicks.C, client.TurnActivity)
	ticks := time.NewTicker(transcriptInterval)
	defer ticks.Stop()
	go transcript.Run(ctx, ticks.C, files)
	provider.SetIdleCheck(ctx, func() bool {
		if !server.gate.TryLock() {
			return false
		}
		defer server.gate.Unlock()
		runner.mu.Lock()
		busy := runner.active != "" || runner.compacting != nil || runner.answering != 0
		runner.mu.Unlock()
		if busy || !canPark() {
			return false
		}
		client.mu.Lock()
		pending := client.size != 0
		client.mu.Unlock()
		server.parked = !pending && transcript.checkpoint(hello, file())
		return server.parked
	})
	channel := make(chan error, 1)
	go func() {
		channel <- client.Channel(ctx, "", func(message contract.BoxMessage) error {
			server.gate.RLock()
			defer server.gate.RUnlock()
			if server.parked {
				return context.Canceled
			}
			if err := checkConversationMessage(hello, message); err != nil {
				return err
			}
			return runner.Handle(ctx, message)
		}, func(bool) {})
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-channel:
		return err
	case err := <-runner.Errors():
		return err
	case err := <-server.Errors:
		return err
	case <-h.Done():
		return errors.New("conversation harness closed")
	}
}

func (c *Client) runtimeHello(ctx context.Context) (contract.RuntimeHello, error) {
	var hello contract.RuntimeHello
	var delay backoff
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://dyna"+contract.RuntimeHelloPath, nil)
		if err != nil {
			return hello, err
		}
		resp, err := c.http.Do(req)
		if err != nil {
			if !delay.wait(ctx) {
				return hello, ctx.Err()
			}
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return hello, refusal("runtime hello", resp)
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, outgoingLimit)).Decode(&hello); err != nil {
			return hello, err
		}
		if hello.Session == "" || hello.Generation == "" || hello.Model.ID == "" {
			return hello, errors.New("missing runtime conversation binding")
		}
		switch hello.Harness {
		case contract.HarnessPig:
			if hello.Model.Provider == contract.ModelProviderAnthropic || hello.Model.Provider == contract.ModelProviderOpenAI {
				return hello, nil
			}
		case contract.HarnessAgy:
			if hello.Model.Provider == contract.ModelProviderGoogle {
				return hello, nil
			}
		}
		return hello, fmt.Errorf("unsupported runtime harness %q for %q", hello.Harness, hello.Model.Provider)
	}
}

func checkConversationMessage(hello contract.RuntimeHello, message contract.BoxMessage) error {
	switch m := message.Body.(type) {
	case contract.TurnStart:
		if m.Turn == "" || m.Conversation == nil || m.Conversation.Generation != hello.Generation || m.Model.Provider != hello.Model.Provider || m.Model.ID != hello.Model.ID {
			return errors.New("turn does not belong to this conversation")
		}
	case contract.HandoffAsk:
		if m.Generation != hello.Generation || m.Request == "" {
			return errors.New("handoff does not belong to this conversation")
		}
	case contract.TurnSteer, contract.TurnStop:
	default:
		return errors.New("unsupported conversation message")
	}
	return nil
}

// Pin the acknowledgment when the runner observes a delivery, not later when
// the queue can send it. A replay may find it before Runner.active is set.
type conversationReporter struct{ *Client }

func (c conversationReporter) DeliveryDone(ctx context.Context, turn contract.TurnID, seq contract.DeliverySeq) error {
	if turn == "" {
		return errTurnSettling
	}
	body, _ := json.Marshal(contract.DeliveryDoneRequest{Delivery: seq})
	_, err := c.callPinned(ctx, contract.MethodDeliveryDone, body, turn)
	return err
}

func (c conversationReporter) TurnOutput(ctx context.Context, result contract.TurnEnded) error {
	return c.turnOutput(ctx, result, result.Turn)
}
