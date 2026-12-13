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

// readProfiles holds editable registries for a decision through commit.
// The web development harness also supplies a read-only resolver.
func (s *Service) readProfiles() (map[contract.ProfileName]profile, []contract.TextOnlyModel, func()) {
	if cfg, ok := s.profiles.(*ProfileConfig); ok {
		cfg.mu.RLock()
		return cfg.entries, cfg.textOnly, cfg.mu.RUnlock
	}
	return nil, s.profiles.TextOnlyModels(), func() {}
}

// fn must not re-enter the registry or use the network.
func (s *Service) withConversationProfile(name contract.ProfileName, fn func(conversationProfile) error) error {
	entries, models, release := s.readProfiles()
	defer release()
	target, err := s.profileTarget(entries, name)
	if err != nil {
		return err
	}
	v := entries[name]
	if entries == nil {
		v.CompactTokens, v.MaxConcurrent = s.profiles.CompactionTokens(name), s.profiles.MaxConcurrent(name)
	}
	return fn(conversationProfile{admitTarget: target, CompactTokens: v.CompactTokens, MaxConcurrent: v.MaxConcurrent, TextOnlyModels: models})
}
