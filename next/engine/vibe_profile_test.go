package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

func TestProfileVibeIsNotAProxyRoute(t *testing.T) {
	s, room, worker, owner := agySetup(t)
	ctx := t.Context()
	vibe := contract.Profile{Name: "large", Harness: contract.HarnessVibe, Provider: contract.ModelProviderMistral, Model: "mistral-large-4-0", AllowedModels: []string{"mistral-large-4-0", "mistral-medium-latest"}, Thinking: contract.ThinkingNative}
	if _, p := s.ProfileSet(ctx, owner, contract.ProfileSetRequest{Create: true, Profile: vibe}); p != nil {
		t.Fatal(p)
	}
	cfg, err := LoadProfiles(s.profiles.(*ProfileConfig).path)
	if err != nil {
		t.Fatal(err)
	}
	choice, proxy, err := cfg.Model(vibe.Name)
	if err != nil || cfg.Harness(vibe.Name) != vibe.Harness || choice.ID != vibe.Model || choice.Provider != vibe.Provider || choice.Thinking != vibe.Thinking || len(proxy) != 0 {
		t.Fatalf("Vibe model %+v, proxy %v, err %v", choice, proxy, err)
	}
	if !slices.ContainsFunc(cfg.List(), func(p contract.Profile) bool {
		return p.Name == vibe.Name && slices.Equal(p.AllowedModels, vibe.AllowedModels)
	}) {
		t.Fatal("stored model list lost on reload")
	}
	if slices.ContainsFunc(cfg.TextOnlyModels(), func(m contract.TextOnlyModel) bool { return m.Provider == vibe.Provider }) {
		t.Fatal("Vibe model in PiG catalog")
	}
	if !s.HoldBoxLaunch(ctx, vibe.Name) || s.HoldBoxLaunch(ctx, "test") {
		t.Fatal("only the inactive Vibe profile should be held")
	}
	if _, p := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: worker, Profile: vibe.Name}); p == nil || p.Message != vibeUnavailable {
		t.Fatalf("moved to inactive Vibe profile: %v", p)
	}
	// Even an explicitly named legacy ACP host cannot admit a Vibe session.
	if _, p := s.SessionStart(ctx, owner, contract.SessionStartRequest{Room: room, Parent: worker, Name: "held", Profile: vibe.Name, Host: "hermeslab", Goal: "Do the work"}); p == nil || p.Message != vibeUnavailable {
		t.Fatalf("unavailable Vibe placement: %v", p)
	}
	res, p := s.ContextSnapshot(ctx, boxCaller(worker), contract.ContextSnapshotRequest{Section: contract.ContextProfiles})
	if p != nil || !slices.ContainsFunc(res.Sections, func(section contract.ContextSection) bool {
		return section.Key == contract.ContextProfiles && strings.Contains(section.Text, "harness vibe unavailable")
	}) {
		t.Fatalf("profile context %+v: %v", res, p)
	}
	vibe.Name = "test"
	if _, p := s.ProfileSet(ctx, owner, contract.ProfileSetRequest{Profile: vibe}); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("changed an open session's harness: %v", p)
	}
}

func TestVibeProfileOnlyStartsComputeOnlyWorkspaces(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	v := contract.Profile{Name: "large", Harness: contract.HarnessVibe, Provider: contract.ModelProviderMistral, Model: "mistral-large-4-0", AllowedModels: []string{"mistral-large-4-0"}, Thinking: contract.ThinkingHigh}
	if _, p := s.ProfileSet(ctx, owner, contract.ProfileSetRequest{Create: true, Profile: v}); p != nil {
		t.Fatal(p)
	}
	if err := s.store.AddVibeAccount(ctx, "vibe_test", "fixture", s.now()); err != nil {
		t.Fatal(err)
	}
	storetest.Activate(t, s.store, contract.ProviderVibe, "vibe_test")
	if s.HoldBoxLaunch(ctx, v.Name) {
		t.Fatal("active Vibe profile still held")
	}
	id := startOn(t, s, room, "large", v.Name, "host")
	sqlExec(t, s.store, "UPDATE boxes SET state='ready' WHERE session=?", id)
	if hello, p := s.BoxHello(ctx, boxCaller(id), contract.BoxHelloRequest{}); p == nil || p.Code != contract.ErrConflict || hello.Harness != "" {
		t.Fatalf("legacy hello: %+v %v", hello, p)
	}
	hello, p := s.BoxHello(ctx, boxCaller(id), contract.BoxHelloRequest{ComputeOnly: true, Conversations: true, Workspace: "workspace"})
	if p != nil || !hello.ComputeOnly || hello.Harness != "" {
		t.Fatalf("compute hello: %+v %v", hello, p)
	}
	session, err := s.store.Session(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if proxy, err := s.AllowedModels(ctx, session); err != nil || len(proxy) != 0 {
		t.Fatalf("Vibe granted proxy models %v: %v", proxy, err)
	}
}

func TestProfileSetVibeRequiresIsolatedPair(t *testing.T) {
	s, _, _, owner := agySetup(t)
	for reason, change := range map[string]func(*contract.Profile){
		"missing harness":   func(p *contract.Profile) { p.Harness = "" },
		"proxy harness":     func(p *contract.Profile) { p.Harness = contract.HarnessPig },
		"other ACP harness": func(p *contract.Profile) { p.Harness = contract.HarnessAgy },
		"proxy provider":    func(p *contract.Profile) { p.Provider = contract.ModelProviderOpenAI },
		"proxy pin":         func(p *contract.Profile) { p.AccountProvider = contract.ProviderOpenAI },
		"images off":        func(p *contract.Profile) { p.Images = new(false) },
		"model not allowed": func(p *contract.Profile) { p.Model = "unknown" },
		"native on pig": func(p *contract.Profile) {
			p.Harness, p.Provider, p.Thinking = contract.HarnessPig, contract.ModelProviderOpenAI, contract.ThinkingNative
		},
		"native on agy": func(p *contract.Profile) {
			p.Harness, p.Provider, p.Thinking = contract.HarnessAgy, contract.ModelProviderGoogle, contract.ThinkingNative
		},
	} {
		v := contract.Profile{Name: "large", Harness: contract.HarnessVibe, Provider: contract.ModelProviderMistral, Model: "mistral-large-4-0", AllowedModels: []string{"mistral-large-4-0"}, Thinking: contract.ThinkingHigh}
		change(&v)
		if _, p := s.ProfileSet(t.Context(), owner, contract.ProfileSetRequest{Create: true, Profile: v}); p == nil || p.Code != contract.ErrInvalid {
			t.Fatalf("%s: %v", reason, p)
		}
	}
}
