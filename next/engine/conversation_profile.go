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

// A profileView resolves every name from one revision. It must not acquire
// another registry lock: a queued edit would block the second read forever.
type profileView func(contract.ProfileName) (conversationProfile, error)

func (p profile) target(name contract.ProfileName, entries map[contract.ProfileName]profile) admitTarget {
	return admitTarget{Profile: name, Model: p.modelChoice(), Harness: p.Harness, AccountProvider: modelProvider(entries, p.Model)}
}

// readProfiles holds an editable registry through the caller's commit. The
// read-only web development resolver never needs a lock.
func (s *Service) readProfiles() (profileView, []contract.TextOnlyModel, func()) {
	if cfg, ok := s.profiles.(*ProfileConfig); ok {
		cfg.mu.RLock()
		entries, models := cfg.entries, cfg.textOnly
		return func(name contract.ProfileName) (conversationProfile, error) {
			v, ok := entries[name]
			if !ok {
				return conversationProfile{}, fmt.Errorf("unknown profile %q", name)
			}
			return conversationProfile{admitTarget: v.target(name, entries), CompactTokens: v.CompactTokens, MaxConcurrent: v.MaxConcurrent, TextOnlyModels: models}, nil
		}, models, cfg.mu.RUnlock
	}
	profiles := s.profiles
	models := profiles.TextOnlyModels()
	return func(name contract.ProfileName) (conversationProfile, error) {
		model, _, err := profiles.Model(name)
		if err != nil {
			return conversationProfile{}, err
		}
		target := admitTarget{Profile: name, Model: model, Harness: profiles.Harness(name), AccountProvider: profiles.ModelProvider(model.ID)}
		return conversationProfile{admitTarget: target, CompactTokens: profiles.CompactionTokens(name), MaxConcurrent: profiles.MaxConcurrent(name), TextOnlyModels: models}, nil
	}, models, func() {}
}

// fn must not re-enter the registry or use the network.
func (s *Service) withConversationProfile(name contract.ProfileName, fn func(conversationProfile) error) error {
	view, _, release := s.readProfiles()
	defer release()
	p, err := view(name)
	if err != nil {
		return err
	}
	return fn(p)
}
