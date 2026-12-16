package providerhost

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// Deliberately use the pre-refresh format and random directory names. There
// is no key index, transfer marker, or cooperation from the source manager.
func legacyHome(t *testing.T, dir string, w private.RefreshWorker) string {
	t.Helper()
	home, err := os.MkdirTemp(dir, "conversation-")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cwd", "sessions"} {
		if err := os.Mkdir(filepath.Join(home, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	file := "bound.jsonl"
	if w.Harness == contract.HarnessVibe {
		file = "vibe.jsonl"
		write("sessions/vibe-session.json", `{"generation":"`+w.Generation+`","id":"original-acp-id"}`)
	} else if w.Agent == "" {
		write("handoff-gen", `{"gen":"`+w.Generation+`","bound":true,"status":"accepted"}`)
	}
	write("sessions/conversation.json", `{"Owner":{"Session":"`+string(w.Session)+`","Generation":"`+w.Generation+`","Harness":"`+string(w.Harness)+`","Provider":"`+string(w.Provider)+`","Model":"`+w.Model+`"},"File":"`+file+`"}`)
	write("sessions/"+file, "private native tail")
	write("sessions/newer.jsonl", "never pick me")
	return home
}

func refreshFixture(t *testing.T) (*Supervisor, private.Activation, private.Activation, string, []private.RefreshWorker) {
	t.Helper()
	s, a := fixture(t)
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	dir, err := s.scratch(a, false)
	if err != nil {
		t.Fatal(err)
	}
	b := a
	b.Generation++
	owner := private.RefreshWorker{RefreshOwner: private.RefreshOwner{Session: "session", Generation: "g1", Harness: contract.HarnessPig, Provider: contract.ModelProviderOpenAI, Model: "fixture"}}
	agent := owner
	agent.Generation, agent.Agent = "g2", "reviewer"
	return s, a, b, dir, []private.RefreshWorker{owner, agent}
}

func TestRefreshFirstUpgradeAndRepeatedRefresh(t *testing.T) {
	ctx := t.Context()
	s, a, b, dir, claims := refreshFixture(t)
	owner := legacyHome(t, dir, claims[0])
	if err := os.WriteFile(filepath.Join(owner, "link"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	agent := legacyHome(t, dir, claims[1])
	gone := claims[0]
	gone.Generation = "expired"
	cleared := claims[0]
	cleared.Generation = "cleared"
	other := legacyHome(t, dir, cleared)
	present, err := s.CheckRefresh(ctx, a, append(claims, gone))
	for i := range claims {
		claims[i].Native = contract.TranscriptFile{Path: "bound.jsonl", Bytes: int64(len("private native tail"))}
	}
	if err != nil || !slices.Equal(present, claims) {
		t.Fatalf("preview %v: %v", present, err)
	}
	before, err := os.Stat(filepath.Join(owner, "sessions/bound.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.StopForRefresh(ctx, a, present); err != nil {
			t.Fatal(err)
		}
		if err := s.StopForRefresh(ctx, a, present); err != nil {
			t.Fatal(err)
		}
		if err := s.StartRefresh(ctx, a, b, present); err != nil {
			t.Fatal(err)
		}
		next, err := s.scratch(b, false)
		if err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(filepath.Join(next, filepath.Base(owner), "sessions/bound.jsonl"))
		if err != nil || !os.SameFile(before, after) {
			t.Fatal("native file changed across refresh")
		}
		data, err := os.ReadFile(filepath.Join(next, provider.Restored))
		var homes map[string]string
		if err != nil || json.Unmarshal(data, &homes) != nil || len(homes) != 2 || homes[provider.WorkerKey("session", "g1")] != filepath.Base(owner) || homes[provider.WorkerKey("session", "g2")] != filepath.Base(agent) {
			t.Fatalf("wrong homes %v: %v", homes, err)
		}
		if _, err := os.Stat(filepath.Join(next, filepath.Base(other))); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unclaimed HOME moved")
		}
		if err := s.FinishRefresh(ctx, a); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRefresh(ctx, a); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("source was not cleaned up")
		}
		dir, a = next, b
		b.Generation++
	}
	log := logCalls(t)
	if strings.Count(log, "kill --signal=KILL ") != 2 || strings.Contains(log, "private native tail") || strings.Contains(log, "provider-link attach") {
		t.Fatalf("unexpected refresh commands: %s", log)
	}
}

func TestRefreshRefusesUnverifiedAndDisappearingHomes(t *testing.T) {
	for _, scenario := range []string{"duplicate", "missing marker", "model mismatch", "symlink", "missing file", "replaced bind", "reboot", "lost after preview", "truncated after preview", "rebound after preview"} {
		t.Run(scenario, func(t *testing.T) {
			s, a, _, dir, claims := refreshFixture(t)
			ctx := t.Context()
			home := legacyHome(t, dir, claims[0])
			claims, err := s.CheckRefresh(ctx, a, claims)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "duplicate":
				legacyHome(t, dir, claims[0])
			case "missing marker":
				err = os.Remove(filepath.Join(home, "sessions/conversation.json"))
			case "model mismatch":
				claims[0].Model = "different"
			case "symlink":
				if err := os.Rename(filepath.Join(home, "sessions"), filepath.Join(home, "moved")); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink("moved", filepath.Join(home, "sessions"))
			case "missing file":
				err = os.Remove(filepath.Join(home, "sessions/bound.jsonl"))
			case "replaced bind":
				if err := os.Rename(dir, dir+"-old"); err != nil {
					t.Fatal(err)
				}
				err = os.Mkdir(dir, 0700)
			case "reboot":
				err = os.WriteFile(filepath.Join(s.Layout.Data, "rebooted"), nil, 0600)
			case "truncated after preview":
				err = os.Truncate(filepath.Join(home, "sessions/bound.jsonl"), 1)
			case "rebound after preview":
				path := filepath.Join(home, "sessions/conversation.json")
				data, readErr := os.ReadFile(path)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if err := os.Truncate(filepath.Join(home, "sessions/newer.jsonl"), 100); err != nil {
					t.Fatal(err)
				}
				err = os.WriteFile(path, []byte(strings.Replace(string(data), "bound.jsonl", "newer.jsonl", 1)), 0600)
			case "lost after preview":
				err = os.RemoveAll(home)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := s.StopForRefresh(ctx, a, claims[:1]); !errors.Is(err, ErrRefreshUnsafe) && !errors.Is(err, ErrRuntimeLost) {
				t.Fatalf("accepted bad state: %v", err)
			}
			if commands := logCalls(t); strings.Contains(commands, "kill ") || strings.Contains(commands, "rm --force") {
				t.Fatal("stopped without preflight")
			}
		})
	}
}

func TestAbortRefreshBeforeAndAfterBootReturnsHomes(t *testing.T) {
	for _, phase := range []string{"before launch", "partial move", "failed launch", "exited on startup", "changed identity", "before publication"} {
		t.Run(phase, func(t *testing.T) {
			s, a, b, dir, claims := refreshFixture(t)
			ctx := t.Context()
			owner := legacyHome(t, dir, claims[0])
			agent := legacyHome(t, dir, claims[1])
			if err := s.StopForRefresh(ctx, a, claims); err != nil {
				t.Fatal(err)
			}
			next, _ := s.scratch(b, false)
			switch phase {
			case "partial move":
				if _, err := s.scratch(b, true); err != nil {
					t.Fatal(err)
				}
				if _, err := s.transfer(&refresh{a, claims}, next); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(next, filepath.Base(owner)), owner); err != nil {
					t.Fatal(err)
				}
			case "failed launch":
				path := filepath.Join(s.Layout.Data, "fail-transfer")
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
				if err := s.StartRefresh(ctx, a, b, claims); err == nil {
					t.Fatal("failed launch succeeded")
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "exited on startup", "changed identity":
				fault := "dead-init"
				if phase == "changed identity" {
					fault = "changed-id"
				}
				path := filepath.Join(s.Layout.Data, fault)
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
				err := s.StartRefresh(ctx, a, b, claims)
				if err == nil || errors.Is(err, ErrRefreshUnsafe) || errors.Is(err, ErrRuntimeLost) != (phase == "changed identity") {
					t.Fatalf("startup classification: %v", err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "before publication":
				if err := s.StartRefresh(ctx, a, b, claims); err != nil {
					t.Fatal(err)
				}
			}
			restarted := &Supervisor{Layout: s.Layout, Binary: s.Binary, meminfo: s.meminfo}
			for range 2 {
				if err := restarted.AbortRefresh(ctx, a, b); err != nil {
					t.Fatal(err)
				}
			}
			for _, home := range []string{owner, agent} {
				if _, err := os.Stat(home); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(next); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("attempt retained scratch")
			}
			b.Generation++
			other := b
			other.Account = "other"
			if err := s.StartRefresh(ctx, a, other, claims); !errors.Is(err, ErrRefreshUnsafe) {
				t.Fatal("allowed account change")
			}
			if err := restarted.StartRefresh(ctx, a, b, claims[:1]); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(agent); err != nil {
				t.Fatal("adopted a cleared worker")
			}
		})
	}
}

func TestRefreshVibeRequiresExactNativeSession(t *testing.T) {
	dir := t.TempDir()
	claim := private.RefreshWorker{RefreshOwner: private.RefreshOwner{Session: "session", Generation: "agent-g", Agent: "research", Harness: contract.HarnessVibe, Provider: contract.ModelProviderMistral, Model: "fixture"}}
	home := legacyHome(t, dir, claim)
	for _, valid := range []bool{true, false} {
		if !valid {
			if err := os.WriteFile(filepath.Join(home, "sessions/vibe-session.json"), []byte(`{"generation":"other","id":"different"}`), 0600); err != nil {
				t.Fatal(err)
			}
		}
		root, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		homes, err := refreshHomes(root, []private.RefreshWorker{claim})
		root.Close()
		if valid != (err == nil && len(homes) == 1) {
			t.Fatalf("valid=%v homes=%v err=%v", valid, homes, err)
		}
	}
}
