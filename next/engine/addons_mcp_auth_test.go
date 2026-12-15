package engine

import (
	"database/sql"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestMCPDurableBindingRotationAndAuthorizeMatrix(t *testing.T) {
	s, room, worker, ctx, _ := setupAddons(t)

	// Add shared and root-only MCP servers; verify durable engine Binding is minted.
	addShared, problem := s.MCPAdd(ctx, ownerCaller, contract.MCPAddRequest{
		Name: "shared", URL: "http://127.0.0.1:18080/mcp", Room: room,
	})
	if problem != nil || addShared.Item == nil || addShared.Item.Binding == "" {
		t.Fatalf("MCPAdd shared: resp=%+v problem=%v", addShared, problem)
	}
	bind1 := addShared.Item.Binding

	addSecret, problem := s.MCPAdd(ctx, ownerCaller, contract.MCPAddRequest{
		Name: "secret", URL: "http://127.0.0.1:18081/mcp", Room: room, RootOnly: true,
	})
	if problem != nil || addSecret.Item == nil || addSecret.Item.Binding == "" {
		t.Fatalf("MCPAdd secret: resp=%+v problem=%v", addSecret, problem)
	}
	secretBind := addSecret.Item.Binding

	// Remove and re-add shared with the EXACT SAME URL: durable Binding MUST rotate (surviving coalesced refreshes)!
	if _, problem := s.MCPRemove(ctx, ownerCaller, contract.AddonRemoveRequest{Name: "shared", Room: room}); problem != nil {
		t.Fatalf("MCPRemove shared: %v", problem)
	}
	reAdd, problem := s.MCPAdd(ctx, ownerCaller, contract.MCPAddRequest{
		Name: "shared", URL: "http://127.0.0.1:18080/mcp", Room: room,
	})
	if problem != nil || reAdd.Item == nil || reAdd.Item.Binding == "" || reAdd.Item.Binding == bind1 {
		t.Fatalf("re-added identical MCP reused binding: old=%q new=%+v problem=%v", bind1, reAdd.Item, problem)
	}
	bind2 := reAdd.Item.Binding

	// Flip RootOnly on secret -> off -> on: durable Binding must rotate each time!
	if _, problem := s.AddonSetRootOnly(ctx, ownerCaller, contract.AddonSetRootOnlyRequest{
		Kind: contract.AddonMCP, Name: "secret", Room: room, RootOnly: false,
	}); problem != nil {
		t.Fatal(problem)
	}
	if _, problem := s.AddonSetRootOnly(ctx, ownerCaller, contract.AddonSetRootOnlyRequest{
		Kind: contract.AddonMCP, Name: "secret", Room: room, RootOnly: true,
	}); problem != nil {
		t.Fatal(problem)
	}
	listResp, problem := s.MCPList(ctx, ownerCaller, contract.AddonListRequest{Room: room})
	if problem != nil {
		t.Fatal(problem)
	}
	var secretBind2 string
	for _, it := range listResp.Items {
		if it.Name == "secret" {
			secretBind2 = it.Binding
		}
	}
	if secretBind2 == "" || secretBind2 == secretBind {
		t.Fatalf("SetRootOnly did not rotate durable Binding: old=%q new=%q", secretBind, secretBind2)
	}

	// Mark worker's box ready with an active workspace + turn, and temporarily promote to root (parent=NULL).
	sess, err := s.store.Session(ctx, worker.Session)
	if err != nil {
		t.Fatal(err)
	}
	ws := "ws-auth-1"
	turnID := contract.TurnID("turn-auth-1")
	var origParent sql.NullString
	if err := s.store.Read().QueryRowContext(ctx, `SELECT parent FROM sessions WHERE id = ?`, sess.ID).Scan(&origParent); err != nil {
		t.Fatal(err)
	}
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET parent = NULL WHERE id = ?`, sess.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE boxes SET state = 'ready' WHERE id = ?`, sess.Box); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO box_workspaces(box, generation, conversations) VALUES(?, ?, 1)`, sess.Box, ws); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO turns(id, session, started_at, outcome, model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens) VALUES(?, ?, 1000, '', 'm', 0, 0, 0, 0)`, turnID, sess.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Root session with active turn + matching binding can access both shared and secret.
	resp, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, Turn: turnID, ToolCallID: "call-1", Action: "invoke", Server: "secret", Tool: "rotate", Binding: secretBind2,
	})
	if problem != nil || !resp.Allowed || !resp.RootOnly || resp.Binding != secretBind2 {
		t.Fatalf("root session invoke secret: resp=%+v problem=%v", resp, problem)
	}

	// 2. Old binding from before remove+re-add is rejected with ErrStale!
	if _, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, Turn: turnID, ToolCallID: "call-1", Action: "invoke", Server: "shared", Tool: "echo", Binding: bind1,
	}); problem == nil || problem.Code != contract.ErrStale {
		t.Fatalf("stale binding expected ErrStale, got %v", problem)
	}
	// Current binding succeeds.
	if resp, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, Turn: turnID, ToolCallID: "call-1", Action: "invoke", Server: "shared", Tool: "echo", Binding: bind2,
	}); problem != nil || !resp.Allowed || resp.Binding != bind2 {
		t.Fatalf("current binding failed: resp=%+v problem=%v", resp, problem)
	}

	// 3. Wrong turn or stale workspace is rejected with ErrStale.
	if _, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, Turn: "turn-old", ToolCallID: "call-1", Action: "invoke", Server: "shared", Binding: bind2,
	}); problem == nil || problem.Code != contract.ErrStale {
		t.Fatalf("stale turn expected ErrStale, got %v", problem)
	}
	if _, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: "ws-other", Turn: turnID, ToolCallID: "call-1", Action: "invoke", Server: "shared", Binding: bind2,
	}); problem == nil || problem.Code != contract.ErrStale {
		t.Fatalf("stale workspace expected ErrStale, got %v", problem)
	}

	// 4. SharedOnly FUSE read allows shared read, refuses root-only secret, refuses invoke.
	if resp, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, SharedOnly: true, Action: "read", Server: "shared", URI: "res://a", Binding: bind2,
	}); problem != nil || !resp.Allowed || resp.RootOnly {
		t.Fatalf("SharedOnly read shared: resp=%+v problem=%v", resp, problem)
	}
	if _, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, SharedOnly: true, Action: "read", Server: "secret", URI: "res://s", Binding: secretBind2,
	}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("SharedOnly read secret expected ErrForbidden, got %v", problem)
	}
	if _, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, SharedOnly: true, Action: "invoke", Server: "shared", Tool: "echo", Binding: bind2,
	}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("SharedOnly invoke expected ErrForbidden, got %v", problem)
	}

	// 5. Workflow agents: writable running agent gets shared only (refused secret); read-only agent refused all; stopped agent refused all!
	insertAgent := func(id contract.AgentID, runID, nodeKey, state string, readOnly int) {
		if err := s.store.Write(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO wf_runs(id, room, session, name, description, script, version, args, profiles, inbox, state, client_id, started_at) VALUES(?, ?, ?, 'wf', '', '', 1, '{}', '{}', '', 'running', ?, 1000)`,
				runID, room, sess.ID, runID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO wf_nodes(run, key, seq, kind, label, phase, lane, item, name, profile, detail, state, agent, started_at) VALUES(?, ?, 1, 'agent', '', '', '', '', '', 'test', '', 'running', ?, 1000)`,
				runID, nodeKey, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO agents(id, session, turn, name, state, started_at, run, node) VALUES(?, ?, '', '', ?, 1000, ?, ?)`,
				id, sess.ID, state, runID, nodeKey); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx,
				`INSERT INTO agent_grants(agent, dir, read_only) VALUES(?, '/box/work', ?)`,
				id, readOnly)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	insertAgent("ag_rw", "run_rw", "n_rw", "running", 0)
	insertAgent("ag_ro", "run_ro", "n_ro", "running", 1)
	insertAgent("ag_done", "run_done", "n_done", "done", 0)

	if resp, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, Agent: "ag_rw", Action: "invoke", Server: "shared", Tool: "echo", Binding: bind2,
	}); problem != nil || !resp.Allowed || resp.RootOnly {
		t.Fatalf("rw agent invoke shared: resp=%+v problem=%v", resp, problem)
	}
	if _, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, Agent: "ag_rw", Action: "invoke", Server: "secret", Tool: "rotate", Binding: secretBind2,
	}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("rw agent invoke secret expected ErrForbidden, got %v", problem)
	}
	if _, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, Agent: "ag_ro", Action: "invoke", Server: "shared", Tool: "echo", Binding: bind2,
	}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("ro agent invoke shared expected ErrForbidden, got %v", problem)
	}
	if _, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, Agent: "ag_ro", Action: "catalog",
	}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("ro agent catalog expected ErrForbidden, got %v", problem)
	}
	if _, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, Agent: "ag_done", Action: "invoke", Server: "shared", Tool: "echo", Binding: bind2,
	}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("stopped agent invoke shared expected ErrForbidden, got %v", problem)
	}

	// Non-root session (parent != NULL) gets shared only (refused secret).
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET parent = ? WHERE id = ?`, origParent, sess.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, Turn: turnID, ToolCallID: "call-1", Action: "invoke", Server: "secret", Tool: "rotate", Binding: secretBind2,
	}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("non-root session invoke secret expected ErrForbidden, got %v", problem)
	}

	// 6. Global + room scope precedence parity: disabled or root-only room override agrees with Bundle & runtimeMCP.
	globalOv, problem := s.MCPAdd(ctx, ownerCaller, contract.MCPAddRequest{
		Name: "ov", URL: "http://127.0.0.1:18082/mcp", Global: true,
	})
	if problem != nil || globalOv.Item == nil {
		t.Fatalf("MCPAdd global ov: %v", problem)
	}
	roomOv, problem := s.MCPAdd(ctx, ownerCaller, contract.MCPAddRequest{
		Name: "ov", URL: "http://127.0.0.1:18083/mcp", Room: room, RootOnly: true,
	})
	if problem != nil || roomOv.Item == nil {
		t.Fatalf("MCPAdd room root-only ov: %v", problem)
	}
	// Non-root session sees global shared ov (matching non-root bundle precedence).
	if resp, problem := s.MCPAuthorize(ctx, worker, contract.MCPAuthorizeRequest{
		Workspace: ws, Turn: turnID, ToolCallID: "call-1", Action: "invoke", Server: "ov", Tool: "ping", Binding: globalOv.Item.Binding,
	}); problem != nil || !resp.Allowed || resp.RootOnly || resp.Binding != globalOv.Item.Binding {
		t.Fatalf("non-root session ov expected global binding %q: resp=%+v problem=%v", globalOv.Item.Binding, resp, problem)
	}
	// Disabled room override still leaves enabled global ov visible (matching Bundle!).
	if _, problem := s.AddonSetEnabled(ctx, ownerCaller, contract.AddonSetEnabledRequest{
		Kind: contract.AddonMCP, Name: "ov", Room: room, Enabled: false,
	}); problem != nil {
		t.Fatal(problem)
	}
	effRoot, err := s.addons.EffectiveMCP(room, true)
	if err != nil || effRoot["ov"].Binding != globalOv.Item.Binding {
		t.Fatalf("EffectiveMCP with disabled room override = %+v err=%v, want global binding %q", effRoot["ov"], err, globalOv.Item.Binding)
	}
}
