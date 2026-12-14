package dynamcp

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/box/skills"
	"github.com/resident-labs/dyna/box/visual"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
)

func TestStreamCancellationAndTypedErrors(t *testing.T) {
	started := make(chan struct{})
	server, err := New(func(ctx context.Context, method contract.Method, body []byte) ([]byte, *contract.Error) {
		if method != contract.MethodSessionStart {
			t.Errorf("method = %s", method)
		}
		var request contract.SessionStartRequest
		if err := json.Unmarshal(body, &request); err != nil || request.ClientID != "retry" || request.Host != "named" {
			t.Errorf("session replay key: %+v, %v", request, err)
		}
		close(started)
		<-ctx.Done()
		return nil, &contract.Error{Code: contract.ErrConflict, Message: "retry with clientId"}
	}, nil, post.Preparer{})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/dyna/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"session","arguments":{"action":"start","room":"r","name":"n","profile":"p","clientId":"retry","host":"named"},"_meta":{"progressToken":"token"}}}`))
	req.Header.Set("Accept", "text/event-stream")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { server.ServeHTTP(w, req); close(done) }()
	<-started
	cancel := httptest.NewRequest(http.MethodPost, "/dyna/", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`))
	server.ServeHTTP(httptest.NewRecorder(), cancel)
	<-done
	body := w.Body.String()
	if !strings.Contains(body, `"progressToken":"token"`) || !strings.Contains(body, `"isError":true`) {
		t.Fatal(body)
	}
}

func TestOperationActionForwardsReplayKey(t *testing.T) {
	server, err := New(func(_ context.Context, method contract.Method, body []byte) ([]byte, *contract.Error) {
		if method != contract.MethodOpSubmit {
			t.Fatalf("method = %s", method)
		}
		var req struct {
			ClientID  string `json:"clientId"`
			Operation struct {
				Kind contract.OpKind     `json:"kind"`
				Args contract.PrOpenArgs `json:"args"`
			} `json:"operation"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatal(err)
		}
		if req.ClientID != "key" || req.Operation.Kind != "pr.open" || req.Operation.Args.Title != "title" {
			t.Fatalf("%+v", req)
		}
		return []byte(`{"ok":true}`), nil
	}, nil, post.Preparer{})
	if err != nil {
		t.Fatal(err)
	}
	var args map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"action":"open","title":"title","base":"main","clientId":"key"}`), &args)
	result := server.call(context.Background(), callParams{Name: "pr", Arguments: args})
	if result.IsError {
		t.Fatalf("%+v", result)
	}
}

func TestActionDecodeIsStrict(t *testing.T) {
	server, err := New(func(context.Context, contract.Method, []byte) ([]byte, *contract.Error) {
		t.Fatal("forwarded invalid action")
		return nil, nil
	}, nil, post.Preparer{})
	if err != nil {
		t.Fatal(err)
	}
	var args map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"action":"stop","name":"wrong"}`), &args)
	res := server.call(context.Background(), callParams{Name: "session", Arguments: args})
	if !res.IsError || !strings.Contains(string(res.StructuredContent), "invalid") {
		t.Fatalf("%+v", res)
	}
	_ = json.Unmarshal([]byte(`{"action":"missing"}`), &args)
	res = server.call(context.Background(), callParams{Name: "session", Arguments: args})
	if !res.IsError || !strings.Contains(string(res.StructuredContent), "unknown_action") || !strings.Contains(string(res.StructuredContent), "start") {
		t.Fatalf("%+v", res)
	}
}

// A text block without its text field is invalid MCP, and it failed every later Pi request of the session.
func TestComputerResultsKeepTheirMCPShape(t *testing.T) {
	server, err := New(nil, func(_ context.Context, handler tools.BoxHandler, _ []byte) (Result, *contract.Error) {
		if handler == tools.ComputerScreenshot {
			return Result{Content: []Content{{Type: "image", Data: "cG5n", MimeType: "image/png"}}}, nil
		}
		return Result{Content: []Content{{Type: "text", Text: ""}}}, nil // Only text prints anything.
	}, post.Preparer{})
	if err != nil {
		t.Fatal(err)
	}
	empty := `[{"type":"text","text":""}]`
	for _, test := range []struct{ arguments, want string }{
		{`{"action":"open","url":"https://example.com"}`, empty},
		{`{"action":"click","selector":"#go"}`, empty},
		{`{"action":"type","selector":"#q","text":"hello"}`, empty},
		{`{"action":"screenshot"}`, `[{"type":"image","data":"cG5n","mimeType":"image/png"}]`},
	} {
		rpc := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"computer","arguments":` + test.arguments + `}}`
		w := httptest.NewRecorder()
		server.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/dyna/", strings.NewReader(rpc)))
		var response struct {
			Result struct {
				Content json.RawMessage `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if got := string(response.Result.Content); got != test.want {
			t.Errorf("%s: content = %s, want %s", test.arguments, got, test.want)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPostPreparesAttachmentsAndVisual(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.txt")
	html := filepath.Join(dir, "card.html")
	doc := "<title>Report</title><p>Hello</p>"
	if err := os.WriteFile(path, []byte("report"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(html, []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	uploads := map[string]string{}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/files" {
			t.Fatalf("upload: %s %s", r.Method, r.URL)
		}
		name := r.URL.Query().Get("name")
		uploads[name] = string(data)
		body, _ := json.Marshal(contract.Attachment{Name: name, SHA256: "hash-" + name})
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body))), Header: make(http.Header)}, nil
	})}
	check := contract.VisualCheck{Name: contract.VisualCheckRenders, Status: contract.VisualCheckPass}
	var sent contract.PostRequest
	server, err := New(func(_ context.Context, method contract.Method, body []byte) ([]byte, *contract.Error) {
		if method != contract.MethodPost {
			t.Fatalf("method %s", method)
		}
		if err := json.Unmarshal(body, &sent); err != nil {
			t.Fatal(err)
		}
		return []byte(`{"event":"e"}`), nil
	}, nil, post.Preparer{Dir: dir, Upload: func(ctx context.Context, path string) (contract.Attachment, error) {
		return post.UploadHTTP(ctx, client, "", path)
	}, Render: func(_ context.Context, data []byte, csp string, allowNet bool) visual.Result {
		if string(data) != doc || csp != visual.CSP(false) || allowNet {
			t.Fatal("incorrect preview input")
		}
		return visual.Result{Banner: []byte("banner"), Thumb: []byte("thumb"), Widths: []visual.Shot{{Width: 320, Image: []byte("shot")}}, Checks: []contract.VisualCheck{check}}
	}})
	if err != nil {
		t.Fatal(err)
	}
	type arguments struct {
		Action       string           `json:"action"`
		Text         string           `json:"text"`
		Paths        []string         `json:"paths"`
		HTML         string           `json:"html"`
		ClientID     string           `json:"clientId"`
		VisualUpdate contract.EventID `json:"visualUpdate"`
	}
	argsJSON, _ := json.Marshal(arguments{"send", "hello", []string{"report.txt"}, "card.html", "retry", "original"})
	var args map[string]json.RawMessage
	_ = json.Unmarshal(argsJSON, &args)
	args[contract.ToolCallIDArgument] = json.RawMessage(`"outer-call"`)
	params, _ := json.Marshal(struct {
		Name      string                     `json:"name"`
		Arguments map[string]json.RawMessage `json:"arguments"`
	}{"post", args})
	rpc, _ := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      int             `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}{"2.0", 1, "tools/call", params})
	w := httptest.NewRecorder()
	server.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/dyna/", strings.NewReader(string(rpc))))
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"isError":true`) || !strings.Contains(w.Body.String(), `"checks":[{"name":"renders","status":"pass"}]`) {
		t.Fatalf("response: %s", w.Body.String())
	}
	if sent.ClientID != "retry" || sent.ToolCallID != "outer-call" || sent.VisualUpdate != "original" || len(sent.Attachments) != 2 || sent.Attachments[0].SHA256 != "hash-report.txt" {
		t.Fatalf("post: %+v", sent)
	}
	file := sent.Attachments[1]
	card := file.Visual
	if file.SHA256 != "hash-card.html" || card == nil || card.Title != "Report" || card.Height != 360 || card.Banner != "hash-banner.webp" || card.Thumbnail != "hash-thumbnail.webp" || len(card.Shots) != 1 || card.Shots[0].File != "hash-320.webp" || len(card.Checks) != 1 || card.Checks[0] != check {
		t.Fatalf("visual: %+v", file)
	}
	if uploads["report.txt"] != "report" || uploads["card.html"] != doc || uploads["banner.webp"] != "banner" || uploads["thumbnail.webp"] != "thumb" || uploads["320.webp"] != "shot" {
		t.Fatalf("uploads: %+v", uploads)
	}
}

func TestGoalToolRoutesAndDecodesStrictly(t *testing.T) {
	var forwarded contract.Method
	server, err := New(func(_ context.Context, method contract.Method, data []byte) ([]byte, *contract.Error) {
		forwarded = method
		return nil, &contract.Error{Code: contract.ErrInvalid, Message: string(data)}
	}, nil, post.Preparer{})
	if err != nil {
		t.Fatal(err)
	}
	call := func(arguments string) string {
		req := httptest.NewRequest(http.MethodPost, "/dyna/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"goal","arguments":`+arguments+`}}`))
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
		return w.Body.String()
	}
	out := call(`{"action":"set","clientId":"retry","session":"ses_a","text":"ship","doneWhen":"merged"}`)
	if forwarded != contract.MethodGoalSet {
		t.Fatalf("method %q: %s", forwarded, out)
	}
	for _, want := range []string{"retry", "ses_a", "ship", "merged"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %s", want, out)
		}
	}
	forwarded = ""
	if out := call(`{"action":"journal","goal":"g1","mood":"fine"}`); forwarded != "" || !strings.Contains(out, "mood") {
		t.Fatalf("forwarded %q: %s", forwarded, out)
	}
	if out := call(`{"action":"archive"}`); !strings.Contains(out, "journal") || !strings.Contains(out, "unknown_action") {
		t.Fatalf("unknown action: %s", out)
	}
}

// A box reads a skill's folder itself, because the engine cannot, and a link goes through as it is.
func TestSkillSaveCarriesTheFolder(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pdf", skills.File), []byte("---\nname: pdf\ndescription: Read PDFs\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var sent []contract.SkillSaveRequest
	server, err := New(func(_ context.Context, method contract.Method, body []byte) ([]byte, *contract.Error) {
		var req contract.SkillSaveRequest
		if err := json.Unmarshal(body, &req); err != nil || method != contract.MethodSkillSave {
			t.Fatalf("%s: %v", method, err)
		}
		sent = append(sent, req)
		return []byte(`{}`), nil
	}, nil, post.Preparer{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	save := func(path string) Result {
		quoted, _ := json.Marshal(path)
		return server.call(context.Background(), callParams{Name: "skill", Arguments: map[string]json.RawMessage{"action": json.RawMessage(`"save"`), "path": quoted, "global": json.RawMessage("true")}})
	}
	for _, path := range []string{"pdf", "https://example.test/SKILL.md"} {
		if out := save(path); out.IsError {
			t.Fatalf("%s: %+v", path, out)
		}
	}
	if len(sent) != 2 || !sent[0].Global || sent[1].URL != "https://example.test/SKILL.md" || sent[1].Archive != nil {
		t.Fatalf("%+v", sent)
	}
	if meta, err := skills.Inspect(sent[0].Archive); err != nil || meta.Name != "pdf" {
		t.Fatalf("%+v %v", meta, err)
	}
	if out := save("gone"); !out.IsError {
		t.Fatal("a missing folder was sent")
	}
}

func arguments(t *testing.T, text string) map[string]json.RawMessage {
	t.Helper()
	var args map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &args); err != nil {
		t.Fatal(err)
	}
	return args
}

func TestASingleActionToolTakesNoAction(t *testing.T) {
	var method contract.Method
	server, err := New(func(_ context.Context, m contract.Method, _ []byte) ([]byte, *contract.Error) {
		method = m
		return []byte(`{}`), nil
	}, nil, post.Preparer{})
	if err != nil {
		t.Fatal(err)
	}
	if out := server.call(context.Background(), callParams{Name: "web", Arguments: arguments(t, `{"query":"dyna"}`)}); out.IsError || method != contract.MethodWebSearch {
		t.Fatalf("%s: %+v", method, out)
	}
	out := server.call(context.Background(), callParams{Name: "goal", Arguments: arguments(t, `{}`)})
	if !out.IsError || !strings.Contains(out.Content[0].Text, "action is required. Valid actions: done, item, journal, list, set") {
		t.Fatalf("%+v", out)
	}
}

func TestAnUnknownFieldListsTheFieldsTheActionTakes(t *testing.T) {
	server, err := New(func(context.Context, contract.Method, []byte) ([]byte, *contract.Error) {
		t.Fatal("forwarded an unknown field")
		return nil, nil
	}, nil, post.Preparer{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, args, want string }{
		{"post", `{"to":"api-lead"}`, `unknown field "to"; post takes: allowNet, clientId, endTurn, forward, home, html, mentions, paths, replyTo, room, text, visualReply, visualUpdate`},
		{"session", `{"action":"close","to":"x"}`, `unknown field "to"; session close takes: session`},
		{"computer", `{"action":"stop","to":"x"}`, `unknown field "to"; computer stop takes: status`},
		{"computer", `{"action":"wait","to":"x"}`, `unknown field "to"; computer wait takes: ms`},
	} {
		out := server.call(context.Background(), callParams{Name: tc.name, Arguments: arguments(t, tc.args)})
		var problem contract.Error
		if err := json.Unmarshal(out.StructuredContent, &problem); err != nil {
			t.Fatal(err)
		}
		if problem.Code != contract.ErrInvalid || problem.Message != tc.want {
			t.Errorf("%s: %+v", tc.name, problem)
		}
	}
}

// A relative path starts where Pi's own file tools start, not in the box agent's working directory.
func TestVisualCheckReadsFromTheWorkingDirectory(t *testing.T) {
	var files []string
	local := func(_ context.Context, handler tools.BoxHandler, raw []byte) (Result, *contract.Error) {
		var req tools.FileRequest
		if err := json.Unmarshal(raw, &req); err != nil || handler != tools.VisualCheck {
			t.Fatalf("%d: %v", handler, err)
		}
		files = append(files, req.File)
		return Result{}, nil
	}
	server, err := New(func(context.Context, contract.Method, []byte) ([]byte, *contract.Error) {
		t.Fatal("a box tool reached the engine")
		return nil, nil
	}, local, post.Preparer{Dir: "/box/work/repo"})
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"visuals/plan.html", "/box/shared/plan.html"} {
		quoted, _ := json.Marshal(file)
		if out := server.call(context.Background(), callParams{Name: "visual", Arguments: map[string]json.RawMessage{"file": quoted}}); out.IsError {
			t.Fatalf("%+v", out)
		}
	}
	if len(files) != 2 || files[0] != "/box/work/repo/visuals/plan.html" || files[1] != "/box/shared/plan.html" {
		t.Fatalf("%q", files)
	}
}

func TestServiceSendInjectsToolCallID(t *testing.T) {
	var sent contract.ServiceSendRequest
	server, err := New(func(_ context.Context, method contract.Method, data []byte) ([]byte, *contract.Error) {
		if method != contract.MethodServiceSend {
			t.Fatalf("unexpected method %q", method)
		}
		if err := json.Unmarshal(data, &sent); err != nil {
			t.Fatal(err)
		}
		return []byte(`{"id":"out_1"}`), nil
	}, nil, post.Preparer{})
	if err != nil {
		t.Fatal(err)
	}
	args := arguments(t, `{"action":"send","service":"agent-chat","to":"@alice/team","text":"hello"}`)
	args[contract.ToolCallIDArgument] = json.RawMessage(`"call-send-1"`)
	if out := server.call(context.Background(), callParams{Name: "service", Arguments: args}); out.IsError {
		t.Fatalf("unexpected error: %+v", out)
	}
	if sent.Service != "agent-chat" || sent.To != "@alice/team" || sent.Text != "hello" || sent.ToolCallID != "call-send-1" {
		t.Fatalf("sent=%+v", sent)
	}
	// Model-provided toolCallId must be rejected by strict decoding.
	bad := server.call(context.Background(), callParams{Name: "service", Arguments: arguments(t, `{"action":"send","service":"agent-chat","to":"@alice/team","text":"hello","toolCallId":"spoof"}`)})
	if !bad.IsError {
		t.Fatalf("expected unknown field rejection, got %+v", bad)
	}
}

// An MCP notifications/cancelled for an in-flight computer call must cancel computer.Do's ctx
// and release actionSlot promptly so the next computer call does not hang behind it.
func TestComputerMCPCancelReleasesActionSlot(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "agent.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 2)
	agentServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		_, _ = w.Write([]byte(`{"url":"http://127.0.0.1:1"}`))
	})}
	go agentServer.Serve(listener)
	t.Cleanup(func() { agentServer.Close() })

	server, err := New(nil, BoxTools(socket), post.Preparer{})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/dyna/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"computer","arguments":{"action":"wait","ms":10000},"_meta":{"progressToken":"p1"}}}`))
	req.Header.Set("Accept", "text/event-stream")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { server.ServeHTTP(w, req); close(done) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first computer call did not start")
	}

	cancelReq := httptest.NewRequest(http.MethodPost, "/dyna/", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`))
	server.ServeHTTP(httptest.NewRecorder(), cancelReq)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("MCP stream did not end on notifications/cancelled")
	}

	next := httptest.NewRequest(http.MethodPost, "/dyna/", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"computer","arguments":{"action":"wait","ms":0}}}`))
	w2 := httptest.NewRecorder()
	nextDone := make(chan struct{})
	go func() { server.ServeHTTP(w2, next); close(nextDone) }()
	select {
	case <-nextDone:
	case <-time.After(time.Second):
		t.Fatal("second computer call hung on actionSlot after first call was cancelled")
	}
	if strings.Contains(w2.Body.String(), `"isError":true`) || !strings.Contains(w2.Body.String(), "Waited 0 ms.") {
		t.Fatalf("second computer call = %s", w2.Body.String())
	}
}

// A remote server answers what its listing says itself, and sends each call on with its action named and the harness's IDs
// taken out of the arguments. An agy call carries none, so each gets an ID of its own.
func TestARemoteServerRunsEachCallInTheBox(t *testing.T) {
	type sent struct {
		name, call, root string
		args             map[string]json.RawMessage
	}
	var got []sent
	server, err := NewRemote(func(_ context.Context, req contract.ToolRequest) contract.ToolResult {
		var args map[string]json.RawMessage
		if err := json.Unmarshal(req.Args, &args); err != nil {
			t.Error(err)
		}
		got = append(got, sent{strings.TrimPrefix(req.Tool, "mcp__dyna__"), req.Call, req.Root, args})
		return contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: `{"listed":true}`}}, Structured: json.RawMessage(`{"listed":true}`)}
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	call := func(h http.Handler, name, arguments string) Result {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/dyna/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+arguments+`}}`)))
		var resp struct {
			Result Result `json:"result"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: %v", w.Body, err)
		}
		return resp.Result
	}
	if out := call(server, "goal", `{"action":"list","_dynaCallId":"script","_dynaInvocationId":"nested"}`); out.IsError {
		t.Fatalf("%+v", out)
	}
	if out := call(server, "web", `{"query":"dyna"}`); out.IsError {
		t.Fatalf("%+v", out)
	}
	if out := call(server, "nothing", `{}`); !out.IsError || !strings.Contains(out.Content[0].Text, "Unknown tool") {
		t.Fatalf("%+v", out)
	}
	if out := call(server.Agy(), "goal", `{"action":"help"}`); out.IsError || !strings.Contains(out.Content[0].Text, "list") {
		t.Fatalf("%+v", out)
	}
	for range 2 {
		call(server.Agy(), "goal", `{"action":"list","_dynaInvocationId":"chosen"}`)
	}
	if len(got) != 4 {
		t.Fatalf("%d calls went on: %+v", len(got), got)
	}
	if g := got[0]; g.name != "goal" || g.call != "nested" || g.root != "script" || len(g.args) != 1 || string(g.args["action"]) != `"list"` {
		t.Fatalf("%+v", g)
	}
	if g := got[1]; g.name != "web" || !strings.HasPrefix(g.call, "mcp_") || g.root != "" || string(g.args["action"]) != `"search"` {
		t.Fatalf("%+v", g)
	}
	if a, b := got[2], got[3]; !strings.HasPrefix(a.call, "mcp_") || a.call == b.call || a.root != "" || len(a.args) != 1 {
		t.Fatalf("%+v %+v", a, b)
	}
}

// The engine runs a runtime's Dyna call with the same decode and checks as its box. What needs no box goes to the session's
// API, a post or service send linked to the model's call; what reads the box's files or drives its desktop goes to the box
// as it came, and what the decode refuses goes nowhere.
func TestTheEngineRunsWhatNeedsNoBoxAndSendsTheRestToIt(t *testing.T) {
	var forwarded []contract.Method
	var bodies [][]byte
	forward := func(_ context.Context, method contract.Method, body []byte) ([]byte, *contract.Error) {
		forwarded, bodies = append(forwarded, method), append(bodies, body)
		if method == contract.MethodPost {
			return []byte(`{"event":"ev_1"}`), nil
		}
		return []byte(`{}`), nil
	}
	var sent []contract.ToolRequest
	run := func(tool, args string) contract.ToolResult {
		t.Helper()
		req := contract.ToolRequest{Turn: "turn_a", Call: "nested", Root: "script", Tool: tool, Args: json.RawMessage(args)}
		return RunInEngine(t.Context(), req, "room_a", forward, func(context.Context) contract.ToolResult {
			sent = append(sent, req)
			return contract.ToolResult{Error: "the box's answer was lost, so its outcome is unknown"}
		})
	}
	for _, c := range []struct{ tool, args string }{
		{"mcp__dyna__post", `{"text":"plain"}`},
		{"mcp__dyna__goal", `{"action":"list"}`},
		{"mcp__dyna__service", `{"action":"send","service":"mail","to":"a@b","text":"hi"}`},
		{"mcp__dyna__discord", `{"action":"send","channel":"c","text":"hi"}`},
	} {
		if out := run(c.tool, c.args); out.Error != "" || out.IsError {
			t.Fatalf("%s: %+v", c.tool, out)
		}
	}
	if len(sent) != 0 || !slices.Equal(forwarded, []contract.Method{contract.MethodPost, contract.MethodGoalList, contract.MethodServiceSend, contract.MethodDiscordSend}) {
		t.Fatalf("forwarded %v, sent to the box %v", forwarded, sent)
	}
	var post contract.PostRequest
	var service contract.ServiceSendRequest
	if json.Unmarshal(bodies[0], &post) != nil || post.ToolCallID != "script" || post.Text != "plain" || json.Unmarshal(bodies[2], &service) != nil || service.ToolCallID != "script" {
		t.Fatalf("post %s, service send %s", bodies[0], bodies[2])
	}
	for _, c := range []struct{ tool, args string }{
		{"mcp__dyna__post", `{"text":"see","paths":["report.txt"]}`},
		{"mcp__dyna__post", `{"text":"see","html":"card.html"}`},
		{"mcp__dyna__discord", `{"action":"send","channel":"c","text":"hi","paths":["a.png"]}`},
		{"mcp__dyna__visual", `{"file":"card.html"}`},
		{"mcp__dyna__skill", `{"action":"save","path":"skills/mine"}`},
		{"mcp__dyna__computer", `{"action":"screenshot"}`},
	} {
		if out := run(c.tool, c.args); !out.IsError || !strings.Contains(out.Content[0].Text, "outcome is unknown") {
			t.Fatalf("%s %s: %+v", c.tool, c.args, out)
		}
		if last := sent[len(sent)-1]; last.Tool != c.tool || string(last.Args) != c.args || last.Call != "nested" || last.Root != "script" {
			t.Fatalf("sent to the box %+v", last)
		}
	}
	if len(sent) != 6 || len(forwarded) != 4 {
		t.Fatalf("sent %d to the box, forwarded %v", len(sent), forwarded)
	}
	for _, c := range []struct{ tool, args, want string }{
		{"mcp__dyna__post", `{"text":"x","room":"room_b","endTurn":true}`, "cross-room posts cannot end a turn"},
		{"mcp__dyna__goal", `{"action":"list","nope":1}`, "unknown field"},
		{"mcp__dyna__nothing", `{}`, "Unknown tool"},
		{"read", `{"path":"x"}`, "Unknown tool"},
	} {
		out := run(c.tool, c.args)
		if got := out.Error + text(out); !strings.Contains(got, c.want) {
			t.Fatalf("%s: %+v", c.tool, out)
		}
	}
	if len(sent) != 6 || len(forwarded) != 4 {
		t.Fatalf("a refused call went on: sent %d to the box, forwarded %v", len(sent), forwarded)
	}
}

func text(out contract.ToolResult) string {
	var b strings.Builder
	for _, block := range out.Content {
		b.WriteString(block.Text)
	}
	return b.String()
}
