package private

import "github.com/resident-labs/dyna/contract"

// Activation is the one account a provider serves with across the installation, as the engine published it. Generation
// comes from one installation-wide sequence and is never reused, so switching from A to B and back to A gives a new
// generation, a fresh runtime and fresh conversations. A zero Activation means the provider is not governed yet: its
// requests still run on the legacy per-request account choice, with no guarantee of who owns a conversation. It never
// crosses to compute.
type Activation struct {
	Provider   contract.AccountProvider
	Account    contract.AccountID
	Generation int64
}

// RefreshOwner identifies a claimed native conversation on a single source
// activation. Agent is the persistent workflow key, empty for the session.
// Generation belongs to the conversation, not the provider runtime.
type RefreshOwner struct {
	Session           contract.SessionID
	Agent, Generation string
	Harness           contract.Harness
	Provider          contract.ModelProvider
	Model             string
}

// CheckRefresh adds the exact basename and size of the bound native file.
// Keep this observation through recovery so the file cannot change or shrink.
type RefreshWorker struct {
	RefreshOwner
	Native contract.TranscriptFile
}
