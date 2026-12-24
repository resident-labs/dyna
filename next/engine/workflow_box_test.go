//go:build linux

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"

	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/api"
	enginegit "github.com/resident-labs/dyna/engine/git"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/harness/testutil"
)

const (
	crewFastModel = "claude-opus-4-5"
	crewDeepModel = "claude-sonnet-4-5"
)

// crewProfiles offers two profiles with different models, so workflow agents can reach both through one session's route.
type crewProfiles struct{ fakeProfiles }

func (crewProfiles) Model(name contract.ProfileName) (contract.ModelChoice, []string, error) {
	id := map[contract.ProfileName]string{"test": crewFastModel, "fast": crewFastModel, "deep": crewDeepModel}[name]
	if id == "" {
		return contract.ModelChoice{}, nil, fmt.Errorf("unknown profile %q", name)
	}
	return contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: id, Thinking: contract.ThinkingOff}, []string{id}, nil
}

// crewTool is one tool call a task's worker makes, with its arguments as JSON.
type crewTool struct{ name, input string }

// crewUpstream stands where the model proxy would be, behind the real route. Each worker's prompt names a task, and a task
// answers first with its tools, one a request or as many as batch says, and then with text.
type crewUpstream struct {
	mu       sync.Mutex
	requests int
	tools    map[string][]crewTool
	batch    map[string]int       // how many tools of a task one message carries, when more than one
	bodies   map[string][2]string // the last system prompt and messages of each task
}

var crewTask = regexp.MustCompile(`task-[a-z0-9]+`)

func (m *crewUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	var body struct {
		Messages json.RawMessage `json:"messages"`
		System   json.RawMessage `json:"system"`
	}
	_ = json.Unmarshal(data, &body)
	task := crewTask.FindString(string(body.Messages))
	m.mu.Lock()
	m.requests++
	if m.bodies == nil {
		m.bodies = map[string][2]string{}
	}
	m.bodies[task] = [2]string{string(body.System), string(body.Messages)}
	m.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(name, payload string) { fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, payload) }
	send("message_start", `{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`)
	m.mu.Lock()
	tools, batch := m.tools[task], max(m.batch[task], 1)
	m.mu.Unlock()
	if done := strings.Count(string(body.Messages), `"tool_result"`); done < len(tools) {
		for i, tool := range tools[done:min(done+batch, len(tools))] {
			input, _ := json.Marshal(tool.input)
			send("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"toolu_%d","name":%q,"input":{}}}`, i, done+i, tool.name))
			send("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%s}}`, i, input))
			send("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
		}
		send("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`)
		send("message_stop", `{"type":"message_stop"}`)
		return
	}
	send("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	send("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"found %s"}}`, task))
	send("content_block_stop", `{"type":"content_block_stop","index":0}`)
	send("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`)
	send("message_stop", `{"type":"message_stop"}`)
}

func (m *crewUpstream) lastBody(task string) (string, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bodies[task][0], m.bodies[task][1]
}

// realCrew runs the add-on tests against real Podman, the real box agent, the real routes and the real Pi the image ships,
// with a model upstream that follows a script. Its repository, when it has one, is a bare one served by git itself, behind the
// engine's real git route.
//
// DYNA_BOX_TEST_IMAGE names a local dyna-base image. DYNA_BOX_TEST_BINARY names a static dyna build.
type realCrew struct {
	t        *testing.T
	s        *Service
	ctx      context.Context
	room     contract.RoomID
	root     contract.SessionID
	layout   box.Layout
	upstream *crewUpstream
	host     *podman.Host
	sockets  *api.Sockets
	runtime  string
	image    string
	origin   string // the repository's bare remote, when the room has one
	cache    string // what the host would keep of it, which a box clones from
	created  []contract.BoxID
}

// crewRepos stands for the mirror, which fetches from GitHub.
type crewRepos struct{ origin, cache string }

func (r crewRepos) Get(ctx context.Context, session contract.SessionID, _ contract.HostName, fetch bool) ([]contract.BoxRepo, error) {
	if fetch {
		if out, err := exec.CommandContext(ctx, "git", "-C", r.cache, "fetch", "--prune", r.origin, "+refs/heads/*:refs/heads/*").CombinedOutput(); err != nil {
			return nil, fmt.Errorf("%w: %s", err, out)
		}
	}
	return []contract.BoxRepo{{Name: "owner/repo", Cache: r.cache, Branch: string(session), Base: "main"}}, nil
}

func (r crewRepos) Seed(ctx context.Context, session contract.SessionID, host contract.HostName) ([]contract.BoxRepo, string, error) {
	repos, err := r.Get(ctx, session, host, true)
	return repos, "", err
}

func (r crewRepos) RemoteBranch(ctx context.Context, _ contract.RepoName, branch string) (bool, string, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", r.origin, "for-each-ref", "--format=%(refname)", "refs/heads/"+branch).Output()
	return strings.TrimSpace(string(out)) == "refs/heads/"+branch, "main", err
}

func (crewRepos) DeleteArchiveRef(context.Context, contract.RepoName, string, string) error {
	return nil
}

func (crewRepos) Size(context.Context, contract.RepoName) (contract.BoxSizeName, error) {
	return "", nil
}

func newRealCrew(t *testing.T, files map[string]string) *realCrew {
	t.Helper()
	image, binary := os.Getenv("DYNA_BOX_TEST_IMAGE"), os.Getenv("DYNA_BOX_TEST_BINARY")
	if image == "" || binary == "" {
		t.Skip("DYNA_BOX_TEST_IMAGE and DYNA_BOX_TEST_BINARY name a dyna-base image and a dyna build; this test runs a real box")
	}
	s, room, _, base := setup(t)
	s.profiles = crewProfiles{}
	ctx, cancel := context.WithTimeout(base, 15*time.Minute)
	t.Cleanup(cancel)
	var root contract.SessionID
	if err := s.store.Read().QueryRowContext(ctx, "SELECT id FROM sessions WHERE room=? AND parent IS NULL", room).Scan(&root); err != nil {
		t.Fatal(err)
	}
	data, err := os.MkdirTemp("", "dyna-wf-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(data) })
	layout := box.Layout{Data: filepath.Join(data, "data"), HostData: filepath.Join(data, "host")}
	s.SetLayout(layout)

	// The upstream listens on a socket, as the proxy does, and the route in front of it is the engine's.
	upstream := &crewUpstream{tools: map[string][]crewTool{}, batch: map[string]int{}}
	proxySocket := filepath.Join(data, "proxy.sock")
	proxyListener, err := net.Listen("unix", proxySocket)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &http.Server{Handler: upstream}
	go proxy.Serve(proxyListener)
	t.Cleanup(func() { _ = proxy.Close() })
	server := api.New(newBoxService(s), func(c api.Caller) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			session, err := s.store.Session(r.Context(), c.Principal.Session)
			if err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			allowed, err := s.AllowedModels(r.Context(), session)
			if err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			model.Handler(proxySocket, "client-key", string(session.ID), allowed, model.Static([]string{"account"}, "", nil)).ServeHTTP(w, r)
		})
	})
	server.SetFilesRoute(func(c api.Caller) http.Handler { return s.Files(c.Principal, c.Room) })
	c := &realCrew{t: t, s: s, ctx: ctx, room: room, root: root, layout: layout, upstream: upstream, runtime: filepath.Join(data, "rt"), image: image}
	if files != nil {
		c.addRepo(server, filepath.Join(data, "git"), files)
	}
	c.sockets = api.NewSockets(server, c.runtime, uint32(os.Getuid()), nil)
	t.Cleanup(func() { _ = c.sockets.Close() })
	bin := filepath.Join(layout.HostBin(), "current")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cp", binary, filepath.Join(bin, "dyna")).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if c.host, err = podman.New("local", c.runtime, "h", localRunner{}, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, id := range c.created {
			if t.Failed() {
				out, _ := exec.Command("podman", "logs", "--tail", "40", string(id)).CombinedOutput()
				t.Logf("box %s log:\n%s", id, out)
			}
			c.destroy(id)
			if slice, err := box.SliceName(id); err == nil {
				_ = c.host.RemoveSlice(context.Background(), slice)
			}
		}
	})
	return c
}

// git runs git on the test's side, in dir.
func (c *realCrew) git(dir string, args ...string) string {
	c.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=seed", "GIT_AUTHOR_EMAIL=seed@dyna.invalid", "GIT_COMMITTER_NAME=seed", "GIT_COMMITTER_EMAIL=seed@dyna.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		c.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// addRepo gives the room a repository holding files, behind the engine's own route.
func (c *realCrew) addRepo(server *api.API, root string, files map[string]string) {
	c.t.Helper()
	c.origin, c.cache = filepath.Join(root, "owner", "repo.git"), filepath.Join(root, "cache", "owner", "repo.git")
	seed := filepath.Join(root, "seed")
	for _, dir := range []string{filepath.Dir(c.origin), filepath.Dir(c.cache), seed} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			c.t.Fatal(err)
		}
	}
	c.git(root, "init", "--bare", "-b", "main", c.origin)
	c.git(c.origin, "config", "http.receivepack", "true")
	c.git(root, "init", "--bare", "-b", "main", c.cache)
	c.git(seed, "init", "-b", "main")
	for name, text := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(seed, name)), 0755); err != nil {
			c.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(seed, name), []byte(text), 0644); err != nil {
			c.t.Fatal(err)
		}
	}
	c.git(seed, "add", "-A")
	c.git(seed, "commit", "-m", "start")
	c.git(seed, "push", c.origin, "main")
	backend := &cgi.Handler{Path: filepath.Join(c.git(root, "--exec-path"), "git-http-backend"), Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	remote := httptest.NewServer(backend)
	c.t.Cleanup(remote.Close)
	upstream, err := url.Parse(remote.URL)
	if err != nil {
		c.t.Fatal(err)
	}
	server.SetGitRoute(func(caller api.Caller) http.Handler {
		return enginegit.Handler(upstream, http.DefaultTransport, "test-token", caller.Principal.Session, caller.Room, c.s.store, c.s.GitHubWritesOf, defaultMain)
	})
	if err := c.s.store.AddRoomRepo(c.ctx, c.room, "owner/repo", true); err != nil {
		c.t.Fatal(err)
	}
	c.s.SetRepositories(crewRepos{c.origin, c.cache})
	c.s.SetGitIdentity("Crew Test", "crew@dyna.invalid")
}

func (c *realCrew) destroy(id contract.BoxID) {
	_ = exec.Command("podman", "rm", "-f", "-t", "0", string(id)).Run()
	_ = exec.Command("podman", "volume", "rm", "-f", "dyna-box-"+string(id)).Run()
}

// boot gives a box its container and volume, as a host does.
func (c *realCrew) boot(id contract.BoxID) {
	c.t.Helper()
	slice, err := box.SliceName(id)
	if err != nil {
		c.t.Fatal(err)
	}
	if err := c.host.EnsureSlice(c.ctx, box.Slice{Name: slice, CPUs: 8, MemHigh: 8 << 30, MemMax: 12 << 30, Pids: 4096}); err != nil {
		c.t.Fatal(err)
	}
	mounts := []box.Mount{
		realCatalogMount(c.t, id),
		{HostPath: c.layout.HostSocketFolder(id), BoxPath: "/run/dyna/engine", ReadOnly: true},
		{HostPath: c.layout.HostBin(), BoxPath: "/opt/dyna/bin", ReadOnly: true},
		{HostPath: c.layout.HostCache(), BoxPath: "/box/cache"},
		{HostPath: filepath.Dir(c.layout.HostInstructions("")), BoxPath: "/run/dyna/instructions/global", ReadOnly: true, MakeDir: true},
		{HostPath: filepath.Dir(c.layout.HostInstructions(c.room)), BoxPath: "/run/dyna/instructions/room", ReadOnly: true, MakeDir: true},
	}
	if c.cache != "" {
		mounts = append(mounts, box.Mount{HostPath: c.cache, BoxPath: c.cache, ReadOnly: true})
	}
	if err := c.host.CreateContainer(c.ctx, box.ContainerSpec{Box: id, Image: c.image, Slice: slice, Labels: []box.Label{{Key: "dyna.layout", Value: box.ContainerLayout}}, Mounts: mounts}); err != nil {
		c.t.Fatal(err)
	}
	if err := c.host.StartContainer(c.ctx, id); err != nil {
		c.t.Fatal(err)
	}
}

func (c *realCrew) wait(what string, done func() bool) {
	c.t.Helper()
	deadline, _ := c.ctx.Deadline()
	testutil.Eventually(c.t, time.Until(deadline), what, func() bool {
		if done() {
			return true
		}
		if c.ctx.Err() != nil {
			c.upstream.mu.Lock()
			defer c.upstream.mu.Unlock()
			c.t.Fatalf("waited for %s, after %d model requests", what, c.upstream.requests)
		}
		return false
	})
}

func (c *realCrew) inBox(id contract.BoxID, script string) string {
	c.t.Helper()
	out, err := exec.Command("podman", "exec", string(id), "bash", "-c", script).CombinedOutput()
	if err != nil {
		c.t.Fatalf("in the box, %s: %v: %s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (crewRepos) Unavailable(context.Context, contract.RepoName) (map[string]bool, error) {
	return nil, nil
}
