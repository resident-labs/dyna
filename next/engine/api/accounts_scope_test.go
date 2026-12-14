package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

type accountStatusService struct {
	Service
	called bool
}

func (s *accountStatusService) AccountsConnectStatus(context.Context, contract.Principal, contract.AccountsConnectStatusRequest) (contract.AccountsConnectStatusResponse, *contract.Error) {
	s.called = true
	return contract.AccountsConnectStatusResponse{Status: contract.ConnectConnected}, nil
}

func (s *accountStatusService) AccountsRename(context.Context, contract.Principal, contract.AccountsRenameRequest) (contract.AccountsRenameResponse, *contract.Error) {
	s.called = true
	return contract.AccountsRenameResponse{}, nil
}

func (s *accountStatusService) AccountsResume(context.Context, contract.Principal, contract.AccountsResumeRequest) (contract.AccountsResumeResponse, *contract.Error) {
	s.called = true
	return contract.AccountsResumeResponse{}, nil
}

func TestAccountResumeRequiresOwnerAdmin(t *testing.T) {
	for name, caller := range map[string]Caller{
		"read-only device": {Principal: contract.Principal{Kind: contract.PrincipalOwner}, Web: true, Scopes: []contract.Scope{contract.ScopeRead}},
		"session":          {Principal: contract.Principal{Kind: contract.PrincipalSession, Session: "invented"}, Scopes: []contract.Scope{contract.ScopeAdmin}},
	} {
		s := &accountStatusService{}
		w := request(New(s, nil).handler(caller), "/v1/accounts.resume", `{"accountId":"invented"}`)
		if w.Code != http.StatusForbidden || s.called {
			t.Fatalf("%s could resume an account: %d", name, w.Code)
		}
	}
}

func TestAccountRenameRequiresOwnerAdmin(t *testing.T) {
	for name, caller := range map[string]Caller{
		"read-only device": {Principal: contract.Principal{Kind: contract.PrincipalOwner}, Web: true, Scopes: []contract.Scope{contract.ScopeRead}},
		"session":          {Principal: contract.Principal{Kind: contract.PrincipalSession, Session: "invented"}, Scopes: []contract.Scope{contract.ScopeAdmin}},
	} {
		s := &accountStatusService{}
		w := request(New(s, nil).handler(caller), "/v1/accounts.rename", `{"accountId":"invented","label":"Work"}`)
		if w.Code != http.StatusForbidden || s.called {
			t.Fatalf("%s could rename an account: %d", name, w.Code)
		}
	}
}

func TestAccountCompletionRequiresAdmin(t *testing.T) {
	s := &accountStatusService{}
	caller := Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}, Web: true, Scopes: []contract.Scope{contract.ScopeRead}}
	w := request(New(s, nil).handler(caller), "/v1/accounts.connect_status", `{"attempt":"invented"}`)
	if w.Code != http.StatusForbidden || s.called {
		t.Fatal("read-only device could complete an account")
	}
}

func (s *accountStatusService) AgyInspect(context.Context, contract.Principal, contract.AgyInspectRequest) (contract.AgyInspectResponse, *contract.Error) {
	s.called = true
	return contract.AgyInspectResponse{}, nil
}

func TestAgyInspectRequiresOwnerAdmin(t *testing.T) {
	s := &accountStatusService{}
	a := New(s, nil)
	const path = "/v1/agy.inspect"
	c := Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}, Web: true, Scopes: []contract.Scope{contract.ScopeRead}}
	for _, caller := range []Caller{boxCaller(), c} {
		if w := request(a.handler(caller), path, `{}`); w.Code != http.StatusForbidden || s.called {
			t.Fatalf("unauthorized inspection: %d", w.Code)
		}
	}
	c.Scopes = []contract.Scope{contract.ScopeAdmin}
	for _, body := range []string{`{"host":"other"}`, `{"confirm":true}`, `{"account":"other"}`} {
		if w := request(a.handler(c), path, body); w.Code != http.StatusBadRequest || s.called {
			t.Fatalf("accepted %s: %d", body, w.Code)
		}
	}
	if w := request(a.handler(c), path, `{}`); w.Code != http.StatusOK || !s.called {
		t.Fatalf("owner inspection: %d", w.Code)
	}
}
