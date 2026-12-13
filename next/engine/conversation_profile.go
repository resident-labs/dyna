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

// profileTarget is called with the registry lock held. For edits, pass the
// proposed entries; read-only registries have no entries map or edits.
func (s *Service) profileTarget(entries map[contract.ProfileName]profile, name contract.ProfileName) (admitTarget, error) {
	if entries == nil {
		model, _, err := s.profiles.Model(name)
		if err != nil {
			return admitTarget{}, err
		}
		return admitTarget{Profile: name, Model: model, Harness: s.profiles.Harness(name), AccountProvider: s.profiles.ModelProvider(model.ID)}, nil
	}
	v, ok := entries[name]
	if !ok {
		return admitTarget{}, fmt.Errorf("unknown profile %q", name)
	}
	return admitTarget{Profile: name, Model: v.modelChoice(), Harness: v.Harness, AccountProvider: modelProvider(entries, v.Model)}, nil
}

// Hold the registry read lock through admission and commit in the same order
// as profile assignment. fn must not call back into the registry or use the network.
func (s *Service) withConversationProfile(name contract.ProfileName, fn func(conversationProfile) error) error {
	var entries map[contract.ProfileName]profile
	var snapshot conversationProfile
	if p, ok := s.profiles.(*ProfileConfig); ok {
		p.mu.RLock()
		defer p.mu.RUnlock()
		entries = p.entries
		snapshot.CompactTokens, snapshot.MaxConcurrent, snapshot.TextOnlyModels = entries[name].CompactTokens, entries[name].MaxConcurrent, p.textOnly
	} else {
		snapshot.CompactTokens, snapshot.MaxConcurrent, snapshot.TextOnlyModels = s.profiles.CompactionTokens(name), s.profiles.MaxConcurrent(name), s.profiles.TextOnlyModels()
	}
	target, err := s.profileTarget(entries, name)
	if err != nil {
		return err
	}
	snapshot.admitTarget = target
	return fn(snapshot)
}
