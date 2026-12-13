package engine

import (
	"fmt"

	"github.com/resident-labs/dyna/contract"
)

// conversationProfile is one registry snapshot for a session or an agent. An
// edit replaces the model list rather than changing it in place.
type conversationProfile struct {
	admitTarget
	CompactTokens  int
	MaxConcurrent  int
	TextOnlyModels []contract.TextOnlyModel
}

func profileTarget(entries map[contract.ProfileName]profile, name contract.ProfileName) (admitTarget, error) {
	v, ok := entries[name]
	if !ok {
		return admitTarget{}, fmt.Errorf("unknown profile %q", name)
	}
	return admitTarget{Profile: name, Model: v.modelChoice(), Harness: v.Harness, AccountProvider: modelProvider(entries, v.Model)}, nil
}

// Hold the registry read lock through admission and commit in the same order
// as profile assignment. fn must not call back into the registry or use the network.
func (s *Service) withConversationProfile(name contract.ProfileName, fn func(conversationProfile) error) error {
	if p, ok := s.profiles.(*ProfileConfig); ok {
		p.mu.RLock()
		defer p.mu.RUnlock()
		target, err := profileTarget(p.entries, name)
		if err != nil {
			return err
		}
		v := p.entries[name]
		return fn(conversationProfile{admitTarget: target, CompactTokens: v.CompactTokens, MaxConcurrent: v.MaxConcurrent, TextOnlyModels: p.textOnly})
	}
	// Read-only registries have no concurrent edits.
	model, _, err := s.profiles.Model(name)
	if err != nil {
		return err
	}
	target := admitTarget{Profile: name, Model: model, Harness: s.profiles.Harness(name), AccountProvider: s.profiles.ModelProvider(model.ID)}
	return fn(conversationProfile{admitTarget: target, CompactTokens: s.profiles.CompactionTokens(name), MaxConcurrent: s.profiles.MaxConcurrent(name), TextOnlyModels: s.profiles.TextOnlyModels()})
}
