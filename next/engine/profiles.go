package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

type profile struct {
	Description   string                 `json:"description"`
	Taste         int                    `json:"taste"`
	Diagnostics   int                    `json:"diagnostics"`
	Intelligence  int                    `json:"intelligence"`
	Cost          int                    `json:"cost"`
	Provider      contract.ModelProvider `json:"provider"`
	Model         string                 `json:"model"`
	Images        bool                   `json:"images"`
	AllowedModels []string               `json:"allowedModels"`
	Thinking      contract.ThinkingLevel `json:"thinking"`
	ContextWindow int                    `json:"contextWindow,omitempty"`
	CompactTokens int                    `json:"compactTokens,omitempty"`
	MaxConcurrent int                    `json:"maxConcurrent,omitempty"`
	Harness       contract.Harness       `json:"harness,omitempty"`
	// AccountProvider settles which provider serves the profile's models when more than one serves them.
	AccountProvider contract.AccountProvider `json:"accountProvider,omitempty"`
	Codemode        bool                     `json:"codemode"`
}

func (p profile) modelChoice() contract.ModelChoice {
	return contract.ModelChoice{Provider: p.Provider, ID: p.Model, Thinking: p.Thinking, ContextWindow: p.ContextWindow}
}

// Profile operations take the profile lock, then the store transaction. The post-commit
// wake hook calls non-blocking Kick, then takes wakeMu. wakeMu is a leaf lock.
// No box IO runs while the profile lock is held.
type ProfileConfig struct {
	mu       sync.RWMutex
	path     string
	entries  map[contract.ProfileName]profile
	textOnly []contract.TextOnlyModel
}

// LoadProfiles validates configuration at the file boundary.
func LoadProfiles(path string) (*ProfileConfig, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var raw map[contract.ProfileName]json.RawMessage
	if err := json.NewDecoder(file).Decode(&raw); err != nil {
		return nil, err
	}
	profiles := make(map[contract.ProfileName]profile, len(raw))
	for name, data := range raw {
		p := profile{Images: true, Codemode: true, Harness: contract.HarnessPig}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&p); err != nil {
			return nil, fmt.Errorf("profile %q: %w", name, err)
		}
		if slices.ContainsFunc(append(slices.Clone(p.AllowedModels), p.Model), func(id string) bool { return strings.HasPrefix(id, "antigravity/") }) {
			log.Printf("profile %q names an antigravity/ model, which no proxy account serves any more; move it to a profile with harness agy", name)
		}
		profiles[name] = p
	}
	if len(profiles) == 0 {
		return nil, fmt.Errorf("profiles: no profiles")
	}
	if err := validateProfiles(profiles); err != nil {
		return nil, err
	}
	return &ProfileConfig{path: path, entries: profiles, textOnly: textOnlyModels(profiles)}, nil
}

func validateProfiles(profiles map[contract.ProfileName]profile) error {
	for name, p := range profiles {
		for _, rating := range []int{p.Taste, p.Diagnostics, p.Intelligence, p.Cost} {
			if rating < 0 || rating > 10 {
				return fmt.Errorf("profile %q: ratings must be 0..10", name)
			}
		}
		if p.MaxConcurrent < 0 {
			return fmt.Errorf("profile %q: limits must be non-negative", name)
		}
		if p.ContextWindow != 0 {
			if p.Harness != contract.HarnessPig {
				return fmt.Errorf("profile %q: contextWindow requires --harness pig", name)
			}
			if reserve := coding.DefaultCompactionSettings.ReserveTokens; p.ContextWindow <= reserve {
				return fmt.Errorf("profile %q: contextWindow must exceed PiG's compaction reserve of %d tokens, or be 0 for the model default", name, reserve)
			}
		}
		if p.CompactTokens < 0 {
			return fmt.Errorf("profile %q: compactTokens must be non-negative", name)
		}
		if name == "" || p.Model == "" || !slices.Contains(p.AllowedModels, p.Model) {
			return fmt.Errorf("profile %q: model must be allowed", name)
		}
		switch p.Harness {
		case contract.HarnessPig:
			switch p.Provider {
			case contract.ModelProviderAnthropic, contract.ModelProviderOpenAI:
			case contract.ModelProviderMistral:
				return fmt.Errorf("profile %q: provider mistral requires --harness vibe", name)
			default:
				return fmt.Errorf("profile %q: invalid provider", name)
			}
		case contract.HarnessAgy:
			if p.Provider != contract.ModelProviderGoogle {
				return fmt.Errorf("profile %q: an agy profile has provider google", name)
			}
		case contract.HarnessVibe:
			if p.Provider != contract.ModelProviderMistral {
				return fmt.Errorf("profile %q: a vibe profile has provider mistral", name)
			}
			if !p.Images {
				return fmt.Errorf("profile %q: Vibe cannot disable images; use --images on or choose a different harness", name)
			}
		default:
			return fmt.Errorf("profile %q: harness is pig, agy or vibe", name)
		}
		switch p.Thinking {
		case contract.ThinkingNative:
			if p.Harness != contract.HarnessVibe {
				return fmt.Errorf("profile %q: native thinking requires --harness vibe", name)
			}
		case contract.ThinkingOff, contract.ThinkingMinimal, contract.ThinkingLow, contract.ThinkingMedium, contract.ThinkingHigh, contract.ThinkingXHigh, contract.ThinkingMax:
		default:
			return fmt.Errorf("profile %q: invalid thinking level", name)
		}
		if p.AccountProvider != "" && (p.Harness != contract.HarnessPig || !model.KnownProvider(p.AccountProvider)) {
			return fmt.Errorf("profile %q: accountProvider must name a model proxy provider", name)
		}
	}
	// A model has one provider: profiles that name its provider agree on it.
	named := map[string]contract.AccountProvider{}
	for _, name := range slices.Sorted(maps.Keys(profiles)) {
		p := profiles[name]
		if p.AccountProvider == "" {
			continue
		}
		for _, id := range p.AllowedModels {
			if other, ok := named[id]; ok && other != p.AccountProvider {
				return fmt.Errorf("profile %q: model %s is already served by %s in another profile", name, id, other)
			}
			named[id] = p.AccountProvider
		}
	}
	return nil
}

// ModelProvider is the account provider a profile names for a model, or none.
func (p *ProfileConfig) ModelProvider(id string) contract.AccountProvider {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return modelProvider(p.entries, id)
}

// modelProvider is the account provider one of profiles names for a model, or none. A caller holding the registry's write
// lock passes the profiles it is about to write.
func modelProvider(profiles map[contract.ProfileName]profile, id string) contract.AccountProvider {
	for _, profile := range profiles {
		if profile.AccountProvider != "" && slices.Contains(profile.AllowedModels, id) {
			return profile.AccountProvider
		}
	}
	return ""
}

func (p *ProfileConfig) List() []contract.Profile {
	p.mu.RLock()
	defer p.mu.RUnlock()
	result := make([]contract.Profile, 0, len(p.entries))
	for name, profile := range p.entries {
		result = append(result, contract.Profile{Name: name, Provider: profile.Provider, Model: profile.Model, Images: &profile.Images, Thinking: profile.Thinking, Description: profile.Description, Taste: profile.Taste, Diagnostics: profile.Diagnostics, Intelligence: profile.Intelligence, Cost: profile.Cost, AllowedModels: slices.Clone(profile.AllowedModels), ContextWindow: profile.ContextWindow, CompactTokens: profile.CompactTokens, MaxConcurrent: profile.MaxConcurrent, Harness: profile.Harness, AccountProvider: profile.AccountProvider, Codemode: &profile.Codemode})
	}
	slices.SortFunc(result, func(a, b contract.Profile) int { return strings.Compare(string(a.Name), string(b.Name)) })
	return result
}

// textOnlyModels lists the models a box defines in its models.json: every model of a profile without images, and each model
// of a profile with images that Pi's catalog lacks, such as one released after the pinned Pi, marked Images. A model some
// profile declares text-only stays text-only.
func textOnlyModels(profiles map[contract.ProfileName]profile) []contract.TextOnlyModel {
	images := map[contract.TextOnlyModel]bool{}
	for _, p := range profiles {
		if p.Harness != contract.HarnessPig {
			continue
		}
		for _, id := range append(slices.Clone(p.AllowedModels), p.Model) {
			model := contract.TextOnlyModel{Provider: p.Provider, Model: id}
			switch seen, ok := images[model]; {
			case !p.Images:
				images[model] = false
			case !ok:
				if _, catalogued := ai.LookupModelExact(string(p.Provider) + "/" + id); !catalogued {
					images[model] = true
				}
			default:
				images[model] = seen
			}
		}
	}
	result := make([]contract.TextOnlyModel, 0, len(images))
	for model, takesImages := range images {
		model.Images = takesImages
		result = append(result, model)
	}
	slices.SortFunc(result, func(a, b contract.TextOnlyModel) int {
		if n := strings.Compare(string(a.Provider), string(b.Provider)); n != 0 {
			return n
		}
		return strings.Compare(a.Model, b.Model)
	})
	return result
}

func (p *ProfileConfig) TextOnlyModels() []contract.TextOnlyModel {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return slices.Clone(p.textOnly)
}

func (s *Service) ProfileList(ctx context.Context, who contract.Principal, _ contract.ProfileListRequest) (contract.ProfileListResponse, *contract.Error) {
	counts, err := s.store.ProfileUsage(ctx)
	if err != nil {
		return contract.ProfileListResponse{}, failure(err)
	}
	stored := s.profiles.List()
	entries := make([]contract.ProfileEntry, len(stored))
	for i, p := range stored {
		entries[i] = contract.ProfileEntry{Profile: p, InUse: counts[p.Name]}
	}
	return contract.ProfileListResponse{Profiles: entries}, nil
}

// AllowedModels returns the proxy models a session may call: its PiG profile's, and the ones its last PiG turns ran on. A session
// that changed profile needs the old model until it has moved: its running turn keeps that model, and its next turn
// compacts on it. The old model stays reachable after its profile is removed.
func (s *Service) AllowedModels(ctx context.Context, session store.Session) ([]string, error) {
	_, allowed, err := s.profiles.Model(session.Profile)
	if err != nil {
		return nil, err
	}
	// The agents of the session's workflows v2 runs run in its box and call the models of their runs' profiles.
	names, err := s.store.LiveWorkflow2Profiles(ctx, session.ID)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if _, models, err := s.profiles.Model(name); err == nil {
			allowed = append(allowed, models...)
		}
	}
	recent, err := s.store.RecentTurnModels(ctx, session.ID)
	if err != nil {
		return nil, err
	}
	return append(allowed, recent...), nil
}

func (p *ProfileConfig) CompactionTokens(name contract.ProfileName) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.entries[name].CompactTokens
}

// Harness is the harness a profile runs on; an unknown profile reads as pig, and its caller's own unknown-profile check refuses it.
func (p *ProfileConfig) Harness(name contract.ProfileName) contract.Harness {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if profile, ok := p.entries[name]; ok {
		return profile.Harness
	}
	return contract.HarnessPig
}

func (p *ProfileConfig) MaxConcurrent(name contract.ProfileName) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.entries[name].MaxConcurrent
}

func (p *ProfileConfig) Model(name contract.ProfileName) (contract.ModelChoice, []string, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	profile, ok := p.entries[name]
	if !ok {
		names := make([]string, 0, len(p.entries))
		for known := range p.entries {
			names = append(names, string(known))
		}
		slices.Sort(names)
		return contract.ModelChoice{}, nil, fmt.Errorf("unknown profile %q; the profiles are %s", name, strings.Join(names, ", "))
	}
	// ACP profiles select a model in the provider CLI and grant no proxy access,
	// including when used by a workflow in a PiG session's workspace.
	if profile.Harness != contract.HarnessPig {
		return profile.modelChoice(), nil, nil
	}
	return profile.modelChoice(), slices.Clone(profile.AllowedModels), nil
}

// update keeps assignments out from the proposed registry through the final
// rename. The callback checks affected sessions and, on removal, moves them.
func (p *ProfileConfig) update(name contract.ProfileName, value *profile, create bool, apply func(map[contract.ProfileName]profile) *contract.Error) *contract.Error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.entries[name]; create && exists {
		return &contract.Error{Code: contract.ErrProfileExists, Message: "profile already exists"}
	}
	next := maps.Clone(p.entries)
	if value == nil {
		if _, ok := next[name]; !ok {
			return &contract.Error{Code: contract.ErrNotFound, Message: "profile not found"}
		}
		delete(next, name)
	} else {
		next[name] = *value
	}
	if len(next) == 0 {
		return invalid("at least one profile is required")
	}
	if err := validateProfiles(next); err != nil {
		return invalid(err.Error())
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return failure(err)
	}
	file, err := os.CreateTemp(filepath.Dir(p.path), ".profiles-*")
	if err != nil {
		return failure(err)
	}
	defer os.Remove(file.Name())
	if err = file.Chmod(0600); err == nil {
		_, err = file.Write(append(data, '\n'))
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return failure(err)
	}
	if problem := apply(next); problem != nil {
		return problem
	}
	if err := os.Rename(file.Name(), p.path); err != nil {
		return failure(err)
	}
	p.entries = next
	p.textOnly = textOnlyModels(next)
	return nil
}

// profileAdmission runs under the registry lock. For an edit, resolve the
// destination against the proposed registry, not the one still on disk.
func (s *Service) profileAdmission(ctx context.Context, session store.Session, next admitTarget) (store.Admission, *contract.Error) {
	target, err := s.providerGate.admitModel(ctx, session, next)
	if err != nil {
		return store.Admission{}, failure(err)
	}
	if target.Hold == contract.ProviderHoldAgyRetired {
		return store.Admission{}, &contract.Error{Code: contract.ErrConflict, Message: contract.AgyLegacyRetired}
	}
	if next.Harness == contract.HarnessVibe && target.Hold == contract.ProviderHoldSwitching {
		return store.Admission{}, &contract.Error{Code: contract.ErrConflict, Message: vibeUnavailable}
	}
	if target.Hold != "" {
		return store.Admission{}, &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("profile %s is unavailable for this session: %s", next.Profile, target.Hold)}
	}
	return target, nil
}

func (s *Service) ProfileSet(ctx context.Context, who contract.Principal, req contract.ProfileSetRequest) (contract.ProfileSetResponse, *contract.Error) {
	v := req.Profile
	if v.Harness == "" {
		v.Harness = contract.HarnessPig
	}
	if slices.ContainsFunc(append(slices.Clone(v.AllowedModels), v.Model), func(id string) bool { return strings.HasPrefix(id, "antigravity/") }) {
		return contract.ProfileSetResponse{}, invalid("antigravity/ models no longer run through the proxy; make a profile with --harness agy and --provider google instead")
	}
	images := v.Images == nil || *v.Images
	value := profile{Description: v.Description, Taste: v.Taste, Diagnostics: v.Diagnostics, Intelligence: v.Intelligence, Cost: v.Cost, Provider: v.Provider, Model: v.Model, Images: images, AllowedModels: slices.Clone(v.AllowedModels), Thinking: v.Thinking, ContextWindow: v.ContextWindow, CompactTokens: v.CompactTokens, MaxConcurrent: v.MaxConcurrent, Harness: v.Harness, AccountProvider: v.AccountProvider, Codemode: v.Codemode == nil || *v.Codemode}
	return contract.ProfileSetResponse{}, s.updateProfile(ctx, who, v.Name, &value, req.Create, "")
}

func (s *Service) ProfileRemove(ctx context.Context, who contract.Principal, req contract.ProfileRemoveRequest) (contract.ProfileRemoveResponse, *contract.Error) {
	return contract.ProfileRemoveResponse{}, s.updateProfile(ctx, who, req.Name, nil, false, req.Replacement)
}

// A named account provider applies to the model everywhere. Creating, editing
// or removing one profile can therefore move sessions on other profiles too.
func (s *Service) updateProfile(ctx context.Context, who contract.Principal, name contract.ProfileName, value *profile, create bool, replacement contract.ProfileName) *contract.Error {
	p, ok := s.profiles.(*ProfileConfig)
	if !ok {
		return &contract.Error{Code: contract.ErrUnavailable, Message: "profile configuration is read-only"}
	}
	changed := make(map[contract.ProfileName][]store.Session)
	var moved []store.Session
	problem := p.update(name, value, create, func(next map[contract.ProfileName]profile) *contract.Error {
		if replacement != "" {
			if _, ok := next[replacement]; !ok {
				return invalid("replacement must be another profile")
			}
			if p.entries[name].Harness != next[replacement].Harness {
				return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("profile %s runs on %s and %s on %s; name a replacement on the same harness", name, p.entries[name].Harness, replacement, next[replacement].Harness)}
			}
		}
		// Editing the last alias of a model can change its proxy route even
		// after the session has moved on to a different profile.
		models, err := s.store.LocalPiGModels(ctx)
		if err != nil {
			return failure(err)
		}
		for _, id := range models {
			if modelProvider(p.entries, id) != modelProvider(next, id) {
				return &contract.Error{Code: contract.ErrConflict, Message: "wait for the running local turn to finish before changing the provider of " + id}
			}
		}
		var moves []store.ProfileMove
		for from, old := range p.entries {
			to := from
			if from == name && value == nil {
				to = replacement
			}
			providerChanged := old.Harness == contract.HarnessPig && modelProvider(p.entries, old.Model) != modelProvider(next, old.Model)
			if from != name && !providerChanged {
				continue
			}
			sessions, err := s.store.SessionsOnProfile(ctx, from)
			if err != nil {
				return failure(err)
			}
			workflows, err := s.store.WorkflowsOnProfile(ctx, from)
			if err != nil {
				return failure(err)
			}
			if len(sessions) == 0 && len(workflows) == 0 {
				continue
			}
			if to == "" {
				return &contract.Error{Code: contract.ErrConflict, Message: "profile is used by an open session"}
			}
			dest := next[to]
			if old.Harness != dest.Harness {
				return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("profile %s runs on %s and open sessions use it; make a new profile on %s for new sessions, or close those sessions first", name, old.Harness, dest.Harness)}
			}
			if from != to && len(workflows) != 0 {
				return &contract.Error{Code: contract.ErrConflict, Message: "a live workflow still names this profile"}
			}
			changed[from] = sessions
			if from == to && old.Provider == dest.Provider && old.Model == dest.Model && !providerChanged {
				continue
			}
			after := dest.target(to, next)
			// A role can be the only user of a profile. Its model runs in the
			// owner's workspace but does not load the owner's Pi packages.
			roleAfter := after
			roleAfter.Agent = true
			for _, id := range workflows {
				owner, err := s.store.Session(ctx, id)
				if err != nil {
					return failure(err)
				}
				admission, problem := s.profileAdmission(ctx, owner, roleAfter)
				if problem != nil {
					return problem
				}
				if err := s.store.CheckProfilePlacement(ctx, owner.ID, admission); err != nil {
					return failure(err)
				}
			}
			for _, session := range sessions {
				admission, problem := s.profileAdmission(ctx, session, after)
				if problem != nil {
					return problem
				}
				if from == to {
					if err := s.store.CheckProfilePlacement(ctx, session.ID, admission); err != nil {
						return failure(err)
					}
				} else {
					event, err := s.event(session.Room, who, contract.SessionProfileChanged{Session: session.ID, Profile: to})
					if err != nil {
						return failure(err)
					}
					moves = append(moves, store.ProfileMove{Session: session.ID, Event: event, Admission: admission})
				}
			}
		}
		if len(moves) > 0 {
			if err := s.store.MoveProfile(ctx, replacement, moves); err != nil {
				return failure(err)
			}
			moved = changed[name]
			delete(changed, name)
		}
		return nil
	})
	// A move commits before the rename. If the rename fails, the old profile
	// still exists, but the moved sessions are already on their replacement.
	if len(moved) > 0 {
		s.providerGate.dropUnservedPins(ctx, moved, replacement)
	}
	if problem != nil {
		return problem
	}
	s.wakeWorkflowsOnProfile(ctx, name)
	var ids []contract.SessionID
	for profile, sessions := range changed {
		s.providerGate.dropUnservedPins(ctx, sessions, profile)
		for _, session := range sessions {
			ids = append(ids, session.ID)
		}
	}
	// Edits have no delivery. Wake connected streams only, never a cold worker.
	s.live.Wake(ids, nil)
	return nil
}

// withProfile holds one snapshot through the assignment's commit, so an
// edit cannot change either harness or remove the profile in between.
func (s *Service) withProfile(name contract.ProfileName, fn func(profileView, conversationProfile) *contract.Error) *contract.Error {
	view, _, release := s.readProfiles()
	defer release()
	p, err := view(name)
	if err != nil {
		return invalid("unknown profile")
	}
	return fn(view, p)
}

// Wake the owners of live runs that use this profile, even if their sessions use a different one.
func (s *Service) wakeWorkflowsOnProfile(ctx context.Context, name contract.ProfileName) {
	sessions, err := s.store.WorkflowsOnProfile(context.WithoutCancel(ctx), name)
	if err != nil {
		log.Printf("wake workflows on profile %q: %v", name, err)
		return
	}
	s.live.Wake(sessions, nil)
}

// HoldBoxLaunch also covers sessions assigned before their box ever said hello.
func (s *Service) HoldBoxLaunch(ctx context.Context, profile contract.ProfileName) bool {
	return s.profiles != nil && s.harnessPlacement(ctx, s.profiles.Harness(profile)) != nil
}

const vibeUnavailable = "The isolated Vibe runtime is not active. Activate a Vibe account or choose another profile."

// No host flag or installed sign-in can admit an ACP session.
func (s *Service) harnessPlacement(ctx context.Context, harness contract.Harness) *contract.Error {
	if harness == contract.HarnessAgy && !s.agyAvailable(ctx) {
		return &contract.Error{Code: contract.ErrConflict, Message: contract.AgyLegacyRetired}
	}
	if harness == contract.HarnessVibe && !s.vibeAvailable(ctx) {
		return &contract.Error{Code: contract.ErrConflict, Message: vibeUnavailable}
	}
	return nil
}

// BoxHarness is the harness the engine assigned at the box's last hello, empty for compute only.
func (s *Service) BoxHarness(ctx context.Context, id contract.BoxID) (contract.Harness, error) {
	return s.store.BoxHarness(ctx, id)
}

// ACPProfile says a profile requires an isolated ACP worker.
func (s *Service) ACPProfile(name contract.ProfileName) bool {
	return acpProvider(s.profiles.Harness(name)) != ""
}

// checkHarnessSwitch refuses a live session's move between harnesses that cannot be made, with the next step. The session keeps
// its volume, so its earlier files carry over to the new harness as a handoff; what cannot move is the host.
func (s *Service) checkHarnessSwitch(ctx context.Context, target store.Session, profile contract.ProfileName, split bool) *contract.Error {
	if split {
		return nil
	}
	if can, err := s.store.BoxCanHandoff(ctx, target.Box); err != nil {
		return failure(err)
	} else if !can {
		return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("session %s runs in a box that cannot hand its conversation to another harness yet; the engine and box binaries differ until the box restarts, so try again after its box has restarted, or start a new session on profile %s", target.Name, profile)}
	}
	return nil
}

// codemode says whether a program started now for the session has exec in place of bash and job. Its profile has codemode
// on, and the box on its channel said that it can run exec, which a box from before codemode does not until it restarts.
func (s *Service) codemode(session store.Session) bool {
	return s.boxCodemode(session.ID).Session && s.profileCodemode(session.Profile)
}

// agentCodemode says the same for a turn of a workflow agent, which has a profile of its own.
func (s *Service) agentCodemode(session contract.SessionID, profile contract.ProfileName) bool {
	return s.boxCodemode(session).Agents && s.profileCodemode(profile)
}

func (s *Service) boxCodemode(session contract.SessionID) contract.CodemodeSupport {
	handle, ok := s.lookupSession(session)
	if !ok {
		return contract.CodemodeSupport{}
	}
	defer handle.Unlock()
	return handle.Channel().Codemode()
}

func (s *Service) profileCodemode(name contract.ProfileName) bool {
	return slices.ContainsFunc(s.profiles.List(), func(p contract.Profile) bool { return p.Name == name && *p.Codemode })
}
