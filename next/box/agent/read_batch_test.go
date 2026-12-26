package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

func TestReadBatchDoesNotHoldHitsOtherErrorsOrCanceledReads(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{
		{Tool: "read", Input: `{"path":"missing"}`},
		{Tool: "read", Input: `{"path":"existing"}`},
		{Tool: "read", Input: `{"path":"existing","offset":50}`},
		{Tool: "write", Input: `{"path":"missing","content":"later"}`},
	}, []pigtest.Block{{Text: "done"}})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "existing"), []byte("ENOENT: ordinary file text"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tools := compute.Tools(compute.New(nil).Bind(contract.ToolScope{Dir: dir}), false, []string{"read", "write"})
	readCtx, stopRead := context.WithCancel(ctx)
	defer stopRead()
	read, write := tools[0].Run, tools[1].Run
	tools[0].Run = func(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
		result := read(ctx, req)
		if req.Call == "toolu_1_0" {
			stopRead() // cancel just this read once compute has answered
		}
		return result
	}
	batch := retryMissingReads(tools)
	retry := tools[0].Run
	returned := make(chan struct{}, 3)
	tools[0].Run = func(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
		if req.Call == "toolu_1_0" {
			ctx = readCtx
		}
		result := retry(ctx, req)
		returned <- struct{}{}
		return result
	}
	tools[1].Run = func(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
		// All three reads must return without waiting for this write.
		for range 3 {
			select {
			case <-returned:
			case <-ctx.Done():
				return contract.ToolResult{Error: ctx.Err().Error()}
			}
		}
		return write(ctx, req)
	}
	server, err := servePigTools(ctx, tools, func() contract.TurnID { return "turn" })
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	agentDir := pigtest.AgentDir(t, model, "")
	h, err := pig.Open(ctx, pig.Config{
		Dir: dir, AgentDir: agentDir, SessionDir: filepath.Join(agentDir, "sessions"),
		Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model"}, New: true,
		Bare: true, Tools: compute.Names(tools), SkipBuiltinTools: true,
		Servers: []acp.MCPServer{sandboxServer(server)}, ReadBatch: batch,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.Start(ctx, "turn", []contract.TurnInput{{Text: "run"}}, func() {}); err != nil {
		t.Fatal(err)
	}
	requests := model.Requests()
	if len(requests) != 2 {
		t.Fatalf("got %d model requests, want 2", len(requests))
	}
	if results := requests[1].AllText(); !strings.Contains(results, "context canceled") || !strings.Contains(results, "ENOENT: ordinary file text") || !strings.Contains(results, "Offset 50") {
		t.Fatalf("expected cancellation, file contents and offset error: %s", results)
	}
}
