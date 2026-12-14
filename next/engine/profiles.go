package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/resident-labs/dyna/box"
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
	CompactTokens int                    `json:"compactTokens,omitempty"`
	MaxConcurrent int                    `json:"maxConcurrent,omitempty"`
	Harness       contract.Harness       `json:"harness,omitempty"`
	// AccountProvider settles which provider serves the profile's models when more than one serves them.
	AccountProvider contract.AccountProvider `json:"accountProvider,omitempty"`
}

func (p profile) modelChoice() contract.ModelChoice {
	return contract.ModelChoice{Provider: p.Provider, ID: p.Model, Thinking: p.Thinking}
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
		p := profile{Images: true, Harness: contract.HarnessPig}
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
			default:
				return fmt.Errorf("profile %q: invalid provider", name)
			}
		case contract.HarnessAgy:
			if p.Provider != contract.ModelProviderGoogle {
				return fmt.Errorf("profile %q: an agy profile has provider google", name)
			}
		default:
			return fmt.Errorf("profile %q: harness is pig or agy", name)
		}
		switch p.Thinking {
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
		result = append(result, contract.Profile{Name: name, Provider: profile.Provider, Model: profile.Model, Images: &profile.Images, Thinking: profile.Thinking, Description: profile.Description, Taste: profile.Taste, Diagnostics: profile.Diagnostics, Intelligence: profile.Intelligence, Cost: profile.Cost, AllowedModels: slices.Clone(profile.AllowedModels), CompactTokens: profile.CompactTokens, MaxConcurrent: profile.MaxConcurrent, Harness: profile.Harness, AccountProvider: profile.AccountProvider})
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
		if p.Harness == contract.HarnessAgy {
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

// AllowedModels returns the models a session may call: its profile's, and the ones its last turns ran on. A session
// that changed profile needs the old model until it has moved: its running turn keeps that model, and its next turn
// compacts on it. The old model stays reachable after its profile is removed. A crew may also call every model of its
// script's profiles.
func (s *Service) AllowedModels(ctx context.Context, session store.Session) ([]string, error) {
	_, allowed, err := s.profiles.Model(session.Profile)
	if err != nil {
		return nil, err
	}
	run, err := s.store.SessionWorkflow(ctx, session.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	for _, name := range run.Profiles {
		// A profile removed during a run has no models left, so its workers fail like any refused call.
		if _, models, err := s.profiles.Model(name); err == nil {
			allowed = append(allowed, models...)
		}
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
func (s *Service) profileAdmission(ctx context.Context, session store.Session, current, next admitTarget) (store.Admission, *contract.Error) {
	target, err := s.providerGate.admitModel(ctx, session, next)
	if err != nil {
		return store.Admission{}, failure(err)
	}
	if target.Hold != "" {
		return store.Admission{}, &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("profile %s is unavailable for this session: %s", next.Profile, target.Hold)}
	}
	previous, err := s.providerGate.admitModel(ctx, session, current)
	if err != nil {
		return store.Admission{}, failure(err)
	}
	forward := current.Harness == contract.HarnessPig && next.Harness == contract.HarnessPig && target.Activation.Account != ""
	if !forward && (target.Activation.Account != "") != (previous.Activation.Account != "" || previous.Hold != "") {
		return store.Admission{}, &contract.Error{Code: contract.ErrConflict, Message: "both profiles must use the same runtime layout; wait until both providers have migrated"}
	}
	if target.Revision != previous.Revision {
		return store.Admission{}, &contract.Error{Code: contract.ErrConflict, Message: "provider activation changed; retry the profile change"}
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
	value := profile{Description: v.Description, Taste: v.Taste, Diagnostics: v.Diagnostics, Intelligence: v.Intelligence, Cost: v.Cost, Provider: v.Provider, Model: v.Model, Images: images, AllowedModels: slices.Clone(v.AllowedModels), Thinking: v.Thinking, CompactTokens: v.CompactTokens, MaxConcurrent: v.MaxConcurrent, Harness: v.Harness, AccountProvider: v.AccountProvider}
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
			providerChanged := modelProvider(p.entries, old.Model) != modelProvider(next, old.Model)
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
			before, after := old.target(from, p.entries), dest.target(to, next)
			// A role can be the only user of a profile. Its model runs in the
			// owner's workspace but does not load the owner's Pi packages.
			roleBefore, roleAfter := before, after
			roleBefore.Agent, roleAfter.Agent = true, true
			for _, id := range workflows {
				owner, err := s.store.Session(ctx, id)
				if err != nil {
					return failure(err)
				}
				admission, problem := s.profileAdmission(ctx, owner, roleBefore, roleAfter)
				if problem != nil {
					return problem
				}
				if err := s.store.CheckProfilePlacement(ctx, owner.ID, admission); err != nil {
					return failure(err)
				}
			}
			for _, session := range sessions {
				admission, problem := s.profileAdmission(ctx, session, before, after)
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

// wakeWorkflowsOnProfile wakes the box streams, which send a reload if the crew's profiles changed.
func (s *Service) wakeWorkflowsOnProfile(ctx context.Context, name contract.ProfileName) {
	sessions, err := s.store.WorkflowsOnProfile(context.WithoutCancel(ctx), name)
	if err != nil {
		log.Printf("wake workflows on profile %q: %v", name, err)
		return
	}
	s.live.Wake(sessions, nil)
}

// pigOnly applies only to the retiring v1 workflow crews.
func (s *Service) pigOnly(name contract.ProfileName, what string) *contract.Error {
	if s.profiles.Harness(name) == contract.HarnessAgy {
		return invalid(fmt.Sprintf("profile %s runs on agy, and %s run only on PiG profiles; pick a profile whose harness is pig", name, what))
	}
	return nil
}

// AgySource is the host the owner signed in to Google on: `dyna agy seed` copies its program and account folder to another host, as the
// owner's choice. It says where the login came from, not where agy may run.
const AgySource contract.HostName = "hermeslab"

// agyPlacement reports whether a legacy box needs a host with agy installed
// and signed in. A provider runtime has no such requirement on compute.
func (s *Service) agyPlacement(ctx context.Context, room contract.RoomID, profile contract.ProfileName, host contract.HostName, sameHost bool) (bool, *contract.Error) {
	if !s.AgyProfile(profile) {
		return false, nil
	}
	snapshot, err := s.store.ProviderActivations(ctx)
	if err != nil {
		return false, failure(err)
	}
	if _, governed := snapshot.Providers[contract.ProviderAgy]; governed {
		return false, nil
	}
	if host != "" {
		return true, s.agyHostProblem(ctx, profile, host)
	}
	if sameHost {
		return true, nil
	}
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return false, failure(err)
	}
	for _, h := range hosts {
		if h.Agy && s.validateSessionHost(ctx, room, h.Name) == nil {
			return true, nil
		}
	}
	return false, invalid(fmt.Sprintf("profile %s runs on agy, and no host that takes this room's sessions has agy installed and signed in; host list shows each host's agy, and the owner signs in to Antigravity on a host", profile))
}

// agyHostProblem refuses a host that does not report agy installed and signed in, with the next step.
func (s *Service) agyHostProblem(ctx context.Context, profile contract.ProfileName, name contract.HostName) *contract.Error {
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return failure(err)
	}
	if slices.ContainsFunc(hosts, func(h box.Host) bool { return h.Name == name && h.Agy }) {
		return nil
	}
	return invalid(fmt.Sprintf("profile %s runs on agy, and host %s does not have agy installed and signed in; host list shows which hosts do, and the owner signs in to Antigravity on %s", profile, name, name))
}

// The agy program and the signed-in profile directory are mounted into the box by the host's root, the directory read-write.
// Dyna never reads or copies a file in it.
var agyMount = contract.BoxAgy{Binary: box.AgyBinary, GeminiDir: contract.AgyGeminiDir, Exit: contract.AgyExitPath}

// BoxHarness is the harness the engine assigned at the box's last hello, empty for compute only.
func (s *Service) BoxHarness(ctx context.Context, id contract.BoxID) (contract.Harness, error) {
	return s.store.BoxHarness(ctx, id)
}

// AgyCutoverBegun says the Antigravity cutover has begun: from then on no legacy box opens a new agy exit, while one already
// open runs to its end.
func (s *Service) AgyCutoverBegun(ctx context.Context) (bool, error) {
	_, begun, err := s.store.AgyCutover(ctx)
	return begun, err
}

// AgyProfile says a profile runs on the agy harness.
func (s *Service) AgyProfile(name contract.ProfileName) bool {
	return s.profiles.Harness(name) == contract.HarnessAgy
}

// checkHarnessSwitch refuses a live session's move between pig and agy that cannot be made, with the next step. The session keeps
// its volume, so its earlier files carry over to the new harness as a handoff; what cannot move is the host, and a workflow's crew.
func (s *Service) checkHarnessSwitch(ctx context.Context, target store.Session, profile contract.ProfileName, to contract.Harness, split bool) *contract.Error {
	if _, err := s.store.SessionWorkflow(ctx, target.ID); err == nil {
		return invalid(fmt.Sprintf("session %s is a workflow's crew, and a crew runs only on PiG profiles; a profile whose harness is pig is the only one it can use", target.Name))
	} else if !errors.Is(err, store.ErrNotFound) {
		return failure(err)
	}
	if split {
		return nil
	}
	current, err := s.store.Box(ctx, target.Box)
	if err != nil {
		return failure(err)
	}
	if to == contract.HarnessAgy {
		if current.Host == "" {
			return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("session %s's box has no host yet, and agy needs the host its files are on; try again once its box has started", target.Name)}
		}
		if problem := s.agyHostProblem(ctx, profile, current.Host); problem != nil {
			problem.Code = contract.ErrConflict
			problem.Message = fmt.Sprintf("session %s runs on host %q, which does not have agy installed and signed in, and its files cannot move to another host; the owner can sign in to Antigravity on %s, or start a new session on profile %s", target.Name, current.Host, current.Host, profile)
			return problem
		}
	}
	if can, err := s.store.BoxCanHandoff(ctx, target.Box); err != nil {
		return failure(err)
	} else if !can {
		return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("session %s runs in a box that cannot hand its conversation to another harness yet; the engine and box binaries differ until the box restarts, so try again after its box has restarted, or start a new session on profile %s", target.Name, profile)}
	}
	return nil
}

// sameHostAgy refuses an agy session beside a parent whose host has no agy.
func (s *Service) sameHostAgy(ctx context.Context, profile contract.ProfileName, parent contract.SessionID) *contract.Error {
	p, err := s.store.Session(ctx, parent)
	if err != nil {
		return failure(err)
	}
	b, err := s.store.Box(ctx, p.Box)
	if err != nil {
		return failure(err)
	}
	return s.agyHostProblem(ctx, profile, b.Host)
}

// AgySeedProblem says why the owner may not seed a host, or nil: only the owner seeds, never the source itself, an exec-only host or one
// with agents off. A host that is seeded already, or that has agy sessions, has an account folder, which the copy refuses to touch.
func (s *Service) AgySeedProblem(ctx context.Context, caller contract.Principal, name contract.HostName) *contract.Error {
	if caller.Kind != contract.PrincipalOwner {
		return forbidden()
	}
	if name == AgySource {
		return invalid(fmt.Sprintf("host %s is where the owner signed in; seed another host from it", name))
	}
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return failure(err)
	}
	index := slices.IndexFunc(hosts, func(h box.Host) bool { return h.Name == name })
	if index < 0 || hosts[index].State == box.HostRemoved {
		return invalid("unknown host: " + string(name))
	}
	if hosts[index].ExecOnly || hosts[index].NoAgents {
		return invalid(fmt.Sprintf("host %s is exec-only or has agents off; seeding requires agents on", name))
	}
	// A seed copies the host sign-in for the legacy agy boxes, which run no more once the cutover began.
	if _, begun, err := s.store.AgyCutover(ctx); err != nil {
		return failure(err)
	} else if begun {
		return &contract.Error{Code: contract.ErrConflict, Message: "Antigravity moved out of boxes: no host is seeded any more"}
	}
	return nil
}
