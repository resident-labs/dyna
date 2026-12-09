package engine

import (
	"context"
	"log"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// servedKey is one chain of accounts: a session's requests, or one of its workers' when the workers each keep their own
// account (the affinity), on one provider. A session that also calls another provider, as root's advisor does, has a chain
// on each, so moving between providers is no switch.
type servedKey struct {
	session  contract.SessionID
	affinity string
	provider contract.AccountProvider
}

// AccountServed takes the proxy credential that answered one of a session's model requests, with the request's affinity.
// When another account of the same provider answered the chain's last request, it records session.account_changed. The
// engine keeps the last account in memory only: the first request after it starts notes the account and records nothing.
// A credential no account is bound to is not followed.
func (s *Service) AccountServed(ctx context.Context, room contract.RoomID, session contract.SessionID, affinity, proxyID string) {
	account, err := s.store.AccountOfProxyID(ctx, proxyID)
	if err != nil {
		return
	}
	key := servedKey{session: session, affinity: affinity, provider: account.Provider}
	s.servedMu.Lock()
	previous, seen := s.served[key]
	if s.served == nil {
		s.served = map[servedKey]store.ProxyAccount{}
	}
	s.served[key] = account
	s.servedMu.Unlock()
	if seen && previous.ID != account.ID {
		// Recorded in the background, so the response is not held up.
		go s.recordAccountChanged(ctx, room, contract.SessionAccountChanged{Session: session, Account: account.ID, Label: account.Label, Previous: previous.ID, PreviousLabel: previous.Label})
	}
}

// recordAccountChanged records one session.account_changed, logging a failure: the move already happened.
func (s *Service) recordAccountChanged(ctx context.Context, room contract.RoomID, body contract.SessionAccountChanged) {
	event, err := s.event(room, contract.Principal{Kind: contract.PrincipalEngine}, body)
	if err == nil {
		err = s.store.RecordEvent(ctx, event)
	}
	if err != nil {
		log.Printf("session %s: record session.account_changed: %v", body.Session, err)
	}
}
