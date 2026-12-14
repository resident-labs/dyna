package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test executable stands in for an unmodified CLI. No network or account.
func TestACPScript(t *testing.T) {
	mode := os.Getenv("ACP_SCRIPT")
	if mode == "" {
		return
	}
	in := bufio.NewReader(os.Stdin)
	line, err := in.ReadString('\n')
	if err != nil || !strings.Contains(line, `"method":"initialize"`) || !strings.Contains(line, `"clientCapabilities":{"fs":{"readTextFile":false,"writeTextFile":false},"terminal":false}`) {
		os.Exit(1)
	}
	reply := `{"jsonrpc":"2.0","id":1,"result":{"agentInfo":{"name":"test-agent","version":"1"},"protocolVersion":1,"agentCapabilities":{}}}`
	switch mode {
	case "wrong protocol":
		reply = strings.Replace(reply, `"protocolVersion":1`, `"protocolVersion":2`, 1)
	case "no version":
		reply = strings.Replace(reply, `,"version":"1"`, "", 1)
	case "no capabilities":
		reply = strings.Replace(reply, `,"agentCapabilities":{}`, "", 1)
	case "wrong agent":
		reply = strings.Replace(reply, "test-agent", "other", 1)
	case "remove policy":
		os.Remove("policy")
	case "no reply":
		io.Copy(io.Discard, in)
		os.Exit(1)
	}
	if mode == "orphan" {
		// Hold the observation pipe open, ignoring stdin EOF. Only death of
		// this process releases the pipe when the worker exits.
		file := os.NewFile(3, "observation")
		fmt.Fprintln(file, "started")
		fmt.Println(reply)
		time.Sleep(15 * time.Second)
		file.Close()
	}
	fmt.Println(reply)
	io.Copy(io.Discard, in)
	os.Exit(0)
}

func fixture(t *testing.T, mode string) Adapter {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "policy")
	data := []byte(`{"tools":"none"}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Adapter{Agent: "test-agent", Version: "1", Protocol: 1,
		Policy:  map[string][]byte{path: data},
		Servers: []MCPServer{{Name: "dyna", URL: "http://127.0.0.1:4444/", Headers: map[string]string{"X-Dyna-Conversation": "scope"}}},
		Command: func(tmp string) *exec.Cmd {
			cmd := exec.Command(exe, "-test.run=^TestACPScript$")
			cmd.Dir = dir
			cmd.Env = []string{"ACP_SCRIPT=" + mode, "TMPDIR=" + tmp}
			return cmd
		},
	}
}

func TestNoExecWithoutPinnedAgentPolicyAndScopedTransport(t *testing.T) {
	for name, change := range map[string]func(*Adapter){
		"missing version": func(a *Adapter) { a.Version = "" },
		"no policy":       func(a *Adapter) { a.Policy = nil },
		"missing file": func(a *Adapter) {
			for f := range a.Policy {
				os.Remove(f)
			}
		},
		"changed policy": func(a *Adapter) {
			for f, data := range a.Policy {
				os.WriteFile(f, []byte(strings.Replace(string(data), "none", "full", 1)), 0600)
			}
		},
		"no transport": func(a *Adapter) { a.Servers = nil },
		"unsafe MCP":   func(a *Adapter) { a.Servers[0].Name = "foo) *" },
		"unscoped MCP": func(a *Adapter) { a.Servers[0].Headers = nil },
		"foreign scope": func(a *Adapter) {
			a.Servers = append(a.Servers, MCPServer{Name: "github", URL: a.Servers[0].URL, Headers: map[string]string{"X-Dyna-Conversation": "other"}})
		},
		"foreign port": func(a *Adapter) {
			a.Servers = append(a.Servers, MCPServer{Name: "my_fixture", URL: "http://127.0.0.1:4445/", Headers: a.Servers[0].Headers})
		},
		"duplicate": func(a *Adapter) { a.Servers = append(a.Servers, a.Servers[0]) },
		"off-host":  func(a *Adapter) { a.Servers[0].URL = "http://example.invalid:1234" },
		"unscoped":  func(a *Adapter) { a.Servers[0].URL = "http://127.0.0.1/" },
	} {
		t.Run(name, func(t *testing.T) {
			a := fixture(t, "ok")
			change(&a)
			a.Command = func(string) *exec.Cmd { t.Fatal("started an unverified CLI"); return nil }
			if _, err := a.Launch(t.Context(), Handler{}); err == nil {
				t.Fatal("unverified adapter accepted")
			}
		})
	}
}

func TestInitializeFailsClosedAndReaps(t *testing.T) {
	for _, mode := range []string{"no version", "wrong agent", "wrong protocol", "no capabilities", "remove policy", "no reply", "ok"} {
		t.Run(mode, func(t *testing.T) {
			a := fixture(t, mode)
			var cmd *exec.Cmd
			var tmp string
			command := a.Command
			a.Command = func(dir string) *exec.Cmd { tmp = dir; cmd = command(dir); return cmd }
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if mode == "no reply" {
				time.AfterFunc(150*time.Millisecond, cancel)
			}
			p, err := a.Launch(ctx, Handler{})
			if mode == "ok" {
				if err != nil {
					t.Fatal(err)
				}
				if p.Servers[0]["headers"].([]map[string]string)[0]["value"] != "scope" {
					t.Fatal(p.Servers)
				}
				if err := p.Close(); err != nil {
					t.Fatal(err)
				}
				if err := p.Kill(); err != nil {
					t.Fatal(err)
				} // no signal to a recycled PID
			} else if err == nil {
				p.Kill()
				t.Fatal("accepted unverified agent")
			}
			if cmd == nil || cmd.ProcessState == nil {
				t.Fatal("child not reaped")
			}
			if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("left private temp state", err)
			}
		})
	}
}

func TestAgentCannotSurviveWorkerDeath(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("provider workers run in Linux containers")
	}
	if os.Getenv("ACP_WORKER") == "1" {
		a := fixture(t, "orphan")
		command := a.Command
		a.Command = func(tmp string) *exec.Cmd { cmd := command(tmp); cmd.ExtraFiles = []*os.File{os.Stdout}; return cmd }
		if _, err := a.Launch(t.Context(), Handler{}); err != nil {
			t.Fatal(err)
		}
		os.Exit(0) // simulate worker death, bypassing all defers
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestAgentCannotSurviveWorkerDeath$")
	cmd.Env = []string{"ACP_WORKER=1", "TMPDIR=" + t.TempDir()}
	cmd.WaitDelay = 4 * time.Second
	out, err := cmd.Output()
	if err != nil || string(out) != "started\n" {
		t.Fatalf("worker died without child teardown: %q %v", out, err)
	}
}

func TestNoDelegationsOrPersistentPermission(t *testing.T) {
	h := Handler{Active: func(id string) bool { return id == "s" }, Allow: func(name string, _ json.RawMessage) bool { return name == "approved" }}
	for _, method := range []string{"fs/read_text_file", "fs/write_text_file", "terminal/create", "terminal/output", "terminal/release", "terminal/kill", "_future/execute"} {
		_, err := h.Request(method, nil)
		var rpc *Error
		if !errors.As(err, &rpc) || rpc.Code != MethodNotFound {
			t.Fatal(method, err)
		}
	}
	for _, test := range []struct{ session, tool, option string }{
		{"s", "approved", "allow_always"}, {"s", "future-builtin", "allow_once"}, {"other", "approved", "allow_once"}, {"", "approved", "allow_once"},
	} {
		raw := fmt.Sprintf(`{"sessionId":%q,"toolCall":{"toolCallId":"t","name":%q},"options":[{"optionId":"a","kind":%q}]}`, test.session, test.tool, test.option)
		result, err := h.Request("session/request_permission", []byte(raw))
		if err != nil || !strings.Contains(fmt.Sprint(result), "cancelled") {
			t.Fatal(test, result, err)
		}
	}
}

type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logCapture) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func TestUnexpectedCLIExitLogsStatus(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"exit", "echo 'fatal error' >&2\nexit 42\n", "exit=42"},
		{"signal", "kill -9 $$\n", "signal=killed (9)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs logCapture
			prev := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(prev)

			dir := t.TempDir()
			script := filepath.Join(dir, "fake-cli")
			if err := os.WriteFile(script, []byte("#!/bin/sh\n"+tc.body), 0700); err != nil {
				t.Fatal(err)
			}
			p, err := start(func(string) *exec.Cmd {
				cmd := exec.Command(script)
				cmd.Dir = dir
				cmd.Env = []string{"PATH=/usr/bin:/bin"}
				return cmd
			}, Handler{})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-p.exited:
			case <-time.After(5 * time.Second):
				t.Fatal("CLI did not exit")
			}
			if got := p.ExitStatus(); got != tc.want {
				t.Fatalf("ExitStatus() = %q, want %q", got, tc.want)
			}
			if !strings.Contains(logs.String(), "acp CLI exited unexpectedly") || !strings.Contains(logs.String(), tc.want) {
				t.Fatalf("logs = %q, want unexpected exit with %q", logs.String(), tc.want)
			}
		})
	}
	t.Run("intentional close is quiet", func(t *testing.T) {
		var logs logCapture
		prev := log.Writer()
		log.SetOutput(&logs)
		defer log.SetOutput(prev)

		dir := t.TempDir()
		script := filepath.Join(dir, "sleep-cli")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nread line || true\n"), 0700); err != nil {
			t.Fatal(err)
		}
		p, err := start(func(string) *exec.Cmd {
			cmd := exec.Command(script)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=/usr/bin:/bin"}
			return cmd
		}, Handler{})
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(logs.String(), "exited unexpectedly") {
			t.Fatalf("intentional close logged unexpected exit: %q", logs.String())
		}
	})
}
