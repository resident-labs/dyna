package engine

import (
	"github.com/resident-labs/dyna/engine/live"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

const agyProfilesJSON = `{
  "test": {"provider": "anthropic", "model": "m", "allowedModels": ["m"], "thinking": "low"},
  "other": {"provider": "openai", "model": "m", "allowedModels": ["m"], "thinking": "low", "harness": "pig"},
  "gem": {"provider": "google", "model": "gemini-3.8-flash", "allowedModels": ["gemini-3.8-flash"], "thinking": "low", "harness": "agy", "maxConcurrent": 2},
  "gem2": {"provider": "google", "model": "gemini-3.8-pro", "allowedModels": ["gemini-3.8-pro"], "thinking": "low", "harness": "agy", "maxConcurrent": 3}
}`

func loadAgyProfiles(t *testing.T, text string) (*ProfileConfig, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "profiles.json")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return LoadProfiles(path)
}

func TestProfileHarnessValidation(t *testing.T) {
	config, err := loadAgyProfiles(t, agyProfilesJSON)
	if err != nil {
		t.Fatal(err)
	}
	got := map[contract.ProfileName]contract.Harness{}
	for _, p := range config.List() {
		got[p.Name] = p.Harness
	}
	if got["test"] != contract.HarnessPig || got["other"] != contract.HarnessPig || got["gem"] != contract.HarnessAgy {
		t.Fatalf("harnesses %v", got)
	}
	for name, text := range map[string]string{
		"unknown harness":    `{"x": {"provider": "anthropic", "model": "m", "allowedModels": ["m"], "thinking": "low", "harness": "codex"}}`,
		"agy needs google":   `{"x": {"provider": "anthropic", "model": "m", "allowedModels": ["m"], "thinking": "low", "harness": "agy"}}`,
		"pig refuses google": `{"x": {"provider": "google", "model": "m", "allowedModels": ["m"], "thinking": "low"}}`,
	} {
		if _, err := loadAgyProfiles(t, text); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	if textOnly := config.TextOnlyModels(); len(textOnly) != 2 {
		t.Fatalf("an agy profile's model is not Pi's: %v", textOnly)
	}
}

func agySetup(t *testing.T) (*Service, contract.RoomID, contract.SessionID, contract.Principal) {
	t.Helper()
	s, room, worker, ctx := setup(t)
	config, err := loadAgyProfiles(t, agyProfilesJSON)
	if err != nil {
		t.Fatal(err)
	}
	s.profiles = config
	if err := s.store.AddHost(ctx, box.Host{Name: "hermeslab", State: box.HostReady, CPUs: 32, MemBytes: 64 * box.GiB, DiskBytes: 100 * box.GiB, CheckedAt: s.now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SetHostAgy(ctx, "hermeslab", true); err != nil {
		t.Fatal(err)
	}
	return s, room, worker, contract.Principal{Kind: contract.PrincipalOwner}
}

func TestAgyPlacementRetired(t *testing.T) {
	s, room, root, owner := agySetup(t)
	for _, req := range []contract.SessionStartRequest{{}, {Host: "host"}, {Host: "hermeslab"}, {SameHost: true}} {
		req.Room, req.Parent, req.Name, req.Profile, req.Goal = room, root, "retired", "gem", "Do the work"
		if _, p := s.SessionStart(t.Context(), owner, req); p == nil || p.Message != contract.AgyLegacyRetired {
			t.Fatalf("%+v: %v", req, p)
		}
	}
	if rows(t, s.store, "SELECT count(*) FROM sessions WHERE profile='gem'") != 0 {
		t.Fatal("refusal created a session")
	}
}

func TestProfileEditsKeepSessionsOnTheirHarness(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	legacySession(t, s, room, "gemini")
	flip := contract.Profile{Name: "gem", Provider: contract.ModelProviderAnthropic, Model: "gemini-3.8-flash", AllowedModels: []string{"gemini-3.8-flash"}, Thinking: contract.ThinkingLow, Harness: contract.HarnessPig}
	if _, e := s.ProfileSet(ctx, owner, contract.ProfileSetRequest{Profile: flip}); e == nil || e.Code != contract.ErrConflict || !strings.Contains(e.Message, "make a new profile") {
		t.Fatalf("flip of a used profile: %v", e)
	}
	if _, e := s.ProfileRemove(ctx, owner, contract.ProfileRemoveRequest{Name: "gem", Replacement: "test"}); e == nil || e.Code != contract.ErrConflict || !strings.Contains(e.Message, "same harness") {
		t.Fatalf("replacement on another harness: %v", e)
	}
	// An unused profile may change harness, and an omitted harness is pig.
	flip.Name = "other"
	if _, e := s.ProfileSet(ctx, owner, contract.ProfileSetRequest{Profile: flip}); e != nil {
		t.Fatalf("unused: %v", e)
	}
	for _, p := range s.profiles.List() {
		if p.Name == "other" && p.Harness != contract.HarnessPig {
			t.Fatalf("harness %q", p.Harness)
		}
	}
}

func TestAgyProfileSkipsProxyAccounts(t *testing.T) {
	s, room, _, _ := agySetup(t)
	a := &AccountActions{service: s}
	accounts, err := a.accountsForProfile(t.Context(), room, "gem")
	if err != nil || len(accounts.models) != 0 || len(accounts.bindings) != 0 {
		t.Fatalf("%+v %v", accounts, err)
	}
}

func TestAgyProfileShownInContext(t *testing.T) {
	s, _, worker, _ := agySetup(t)
	res, problem := s.ContextSnapshot(t.Context(), boxCaller(worker), contract.ContextSnapshotRequest{Section: contract.ContextProfiles})
	if problem != nil {
		t.Fatal(problem)
	}
	var text string
	for _, sec := range res.Sections {
		if sec.Key == contract.ContextProfiles {
			text = sec.Text
		}
	}
	if !strings.Contains(text, "gem:") || !strings.Contains(text, "harness agy unavailable: Antigravity in boxes is retired") || strings.Contains(text, "other: taste 0, diagnostics 0, intelligence 0, cost 0; agy") {
		t.Fatalf("profiles section %q", text)
	}
}

func TestBoxHelloCarriesTheHarness(t *testing.T) {
	s, room, worker, _ := agySetup(t)
	ctx := t.Context()
	// Both an old agent and one advertising compute support can be assigned an in-box harness.
	for _, req := range []contract.BoxHelloRequest{{}, {ComputeOnly: true, Conversations: true, Workspace: "workspace"}} {
		pig, problem := s.BoxHello(ctx, boxCaller(worker), req)
		if problem != nil {
			t.Fatal(problem)
		}
		if pig.ComputeOnly || pig.Harness != contract.HarnessPig || pig.Agy != nil {
			t.Fatalf("pig hello: %q %v", pig.Harness, pig.Agy)
		}
		if got, err := s.BoxHarness(ctx, pig.Box); err != nil || got != pig.Harness {
			t.Fatalf("box assignment after %+v: %q, %v", req, got, err)
		}
	}
	sid := legacySession(t, s, room, "gemini")
	readySession(t, s, sid)
	for _, req := range []contract.BoxHelloRequest{{}, {ComputeOnly: true, Conversations: true, Workspace: "workspace"}} {
		if hello, p := s.BoxHello(ctx, boxCaller(sid), req); p == nil || p.Message != contract.AgyLegacyRetired || hello.Harness != "" || hello.Agy != nil {
			t.Fatalf("legacy hello: %+v %v", hello, p)
		}
	}
	if s.CompactBeforeStop(ctx, sid) {
		t.Fatal("compacted on retired harness")
	}
}

func TestProfileSetRefusesAnAntigravityModel(t *testing.T) {
	s, _, _, owner := agySetup(t)
	req := contract.ProfileSetRequest{Create: true, Profile: contract.Profile{Name: "neon", Provider: contract.ModelProviderAnthropic, Model: "antigravity/gemini", AllowedModels: []string{"antigravity/gemini"}, Thinking: contract.ThinkingLow}}
	if _, e := s.ProfileSet(t.Context(), owner, req); e == nil || !strings.Contains(e.Message, "--harness agy") {
		t.Fatalf("%v", e)
	}
}

func TestDiscordRouteRefusesAnAgySession(t *testing.T) {
	f := discordFixture(t)
	config, err := loadAgyProfiles(t, agyProfilesJSON)
	if err != nil {
		t.Fatal(err)
	}
	f.s.profiles = config
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	if err := f.s.store.AddHost(f.ctx, box.Host{Name: "hermeslab", State: box.HostReady, CPUs: 32, MemBytes: 64 * box.GiB, DiskBytes: 100 * box.GiB, CheckedAt: f.s.now()}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.store.SetHostAgy(f.ctx, "hermeslab", true); err != nil {
		t.Fatal(err)
	}
	legacySession(t, f.s, f.room, "gemini")
	_, e := f.s.RoomDiscord(f.ctx, owner, contract.RoomDiscordRequest{Room: f.room, Server: "100", Session: "gemini"})
	if e == nil || !strings.Contains(e.Message, "name a session on a pig profile") {
		t.Fatalf("%v", e)
	}
}

// With no turn running, a stop reaches an agy harness as a turn-less stop, and the response says something stopped: work the last
// turn left behind runs on. A running turn gets the named stop from the stream instead.
func TestStopReachesAnAgyHarnessWithNoTurn(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := legacySession(t, s, room, "gemini")
	// The session has a live channel and no turn.
	handle, _ := s.live.CreateSession(sid)
	handle.Lock()
	channel := live.NewChannel(func() {})
	handle.SetChannel(channel)
	handle.Unlock()
	stopped, e := s.SessionStop(ctx, owner, contract.SessionStopRequest{Session: sid})
	if e != nil || !stopped.Stopping {
		t.Fatalf("stop: %+v %v", stopped, e)
	}
	handle.Lock()
	sent := channel.TakeStop()
	handle.Unlock()
	if !sent {
		t.Fatal("the stop did not reach the agy harness")
	}
}
