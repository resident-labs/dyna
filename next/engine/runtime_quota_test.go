package engine

import (
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

func TestConfirmedAgyModelQuota(t *testing.T) {
	now := time.Now()
	c := private.Conversation{Activation: private.Activation{Provider: contract.ProviderAgy, Account: "a", Generation: 4}, Model: contract.ModelChoice{ID: "gem"}}
	out := contract.TurnOutputRequest{Model: c.Model.ID, Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, ModelRetryAfterSeconds: 60, AgyModelQuotaUntil: now.Add(time.Minute).UnixMilli()}
	if !confirmedAgyModelQuota(c, out, now) {
		t.Fatal("confirmed model reset not recognized")
	}
	if confirmedAgyModelQuota(c, out, now.Add(time.Minute)) {
		t.Fatal("expired observation accepted")
	}
	for name, change := range map[string]func(*contract.TurnOutputRequest){
		"generic retry":   func(o *contract.TurnOutputRequest) { o.AgyModelQuotaUntil = 0 },
		"different model": func(o *contract.TurnOutputRequest) { o.Model = "other" },
		"wrong cause":     func(o *contract.TurnOutputRequest) { o.Cause = contract.CauseHarnessFailed },
		"wrong deadline":  func(o *contract.TurnOutputRequest) { o.AgyModelQuotaUntil = now.Add(time.Hour).UnixMilli() },
	} {
		invalid := out
		change(&invalid)
		if confirmedAgyModelQuota(c, invalid, now) {
			t.Error(name)
		}
	}
	c.Activation.Provider = contract.ProviderOpenAI
	if confirmedAgyModelQuota(c, out, now) {
		t.Fatal("other provider accepted")
	}
}
