package engine

import (
	"context"
	"log"

	"github.com/resident-labs/dyna/contract"
)

// AccountServed takes the proxy credential that answered one of a session's model requests, with the request's affinity
// (the session, or the session and its worker). When another credential answered the affinity's last request, it records
// session.account_changed in the background, so the response is not held up. The engine keeps the last credential in memory
// only: the first request after it starts notes the credential and records nothing.
func (s *Service) AccountServed(ctx context.Context, room contract.RoomID, session contract.SessionID, affinity, proxyID string) {
	s.servedMu.Lock()
	previous := s.served[affinity]
	if s.served == nil {
		s.served = map[string]string{}
	}
	s.served[affinity] = proxyID
	s.servedMu.Unlock()
	if previous == "" || previous == proxyID {
		return
	}
	go func() {
		account, label, err := s.store.AccountOfProxyID(ctx, proxyID)
		if err != nil {
			log.Printf("session %s moved to credential %s: %v", session, proxyID, err)
			return
		}
		// An account removed meanwhile is named by nobody.
		was, wasLabel, _ := s.store.AccountOfProxyID(ctx, previous)
		s.recordAccountChanged(ctx, room, contract.SessionAccountChanged{Session: session, Account: account, Label: label, Previous: was, PreviousLabel: wasLabel})
	}()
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
