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

func (s *accountStatusService) AgyStopHeld(context.Context, contract.Principal, contract.AgyStopHeldRequest) (contract.AgyStopHeldResponse, *contract.Error) {
	s.called = true
	return contract.AgyStopHeldResponse{}, nil
}

func (s *accountStatusService) AccountsRefresh(context.Context, contract.Principal, contract.AccountsRefreshRequest) (contract.AccountsRefreshResponse, *contract.Error) {
	s.called = true
	return contract.AccountsRefreshResponse{}, nil
}

func TestAgyStopHeldOwnerSocketOnly(t *testing.T) {
	s := &accountStatusService{}
	a := New(s, nil)
	const path = "/v1/agy.stop_held"
	const confirm = `{"confirm":true,"account":"agy_A","generation":17}`
	owner := Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}}
	web := Caller{Principal: owner.Principal, Web: true, Scopes: []contract.Scope{contract.ScopeAdmin, contract.ScopeRead}}
	for _, c := range []Caller{web, boxCaller()} {
		for _, body := range []string{`{}`, confirm} {
			if w := request(a.handler(c), path, body); w.Code != http.StatusForbidden || s.called {
				t.Fatalf("non-local owner reached maintenance: %d", w.Code)
			}
		}
	}
	if w := request(a.handler(owner), path, `{"whenIdle":true}`); w.Code != http.StatusBadRequest || s.called {
		t.Fatalf("accepted activation option: %d", w.Code)
	}
	if w := request(a.handler(owner), path, confirm); w.Code != http.StatusOK || !s.called {
		t.Fatalf("owner socket: %d", w.Code)
	}
}

func (s *accountStatusService) AccountsActivate(ctx context.Context, caller contract.Principal, req contract.AccountsActivateRequest) (contract.AccountsActivateResponse, *contract.Error) {
	_, bounded := ctx.Deadline()
	s.called = caller.Kind == contract.PrincipalOwner && req.Account == "studio" && !bounded
	return contract.AccountsActivateResponse{}, nil
}

func TestAccountActivationRequiresOwnerAdmin(t *testing.T) {
	for _, body := range []string{`{"account":"studio"}`, `{"account":"studio","confirm":true}`} {
		s := &accountStatusService{}
		a := New(s, nil)
		const path = "/v1/accounts.activate"
		device := Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}, Web: true, Scopes: []contract.Scope{contract.ScopeRead, contract.ScopeOperate}}
		for _, caller := range []Caller{boxCaller(), device} {
			if w := request(a.handler(caller), path, body); w.Code != http.StatusForbidden || s.called {
				t.Fatalf("unauthorized activation: %d", w.Code)
			}
		}
		device.Scopes = []contract.Scope{contract.ScopeAdmin}
		if w := request(a.handler(device), path, body); w.Code != http.StatusOK || !s.called {
			t.Fatalf("expected unbounded owner activation for %s: %d", body, w.Code)
		}
	}
}

func TestAccountsRefreshOwnerSocketOnly(t *testing.T) {
	s := &accountStatusService{}
	a := New(s, nil)
	const path = "/v1/accounts.refresh"
	const confirm = `{"account":"a","generation":7,"confirm":true}`
	owner := Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}}
	admin := Caller{Principal: owner.Principal, Web: true, Scopes: []contract.Scope{contract.ScopeAdmin, contract.ScopeRead, contract.ScopeOperate}}
	for _, c := range []Caller{admin, boxCaller()} {
		for _, body := range []string{`{"account":"a"}`, confirm} {
			if w := request(a.handler(c), path, body); w.Code != http.StatusForbidden || s.called {
				t.Fatalf("non-local owner reached refresh: %d", w.Code)
			}
		}
	}
	if w := request(a.handler(owner), path, `{"account":"a","force":true}`); w.Code != http.StatusBadRequest || s.called {
		t.Fatalf("accepted force: %d", w.Code)
	}
	if w := request(a.handler(owner), path, confirm); w.Code != http.StatusOK || !s.called {
		t.Fatalf("owner socket: %d", w.Code)
	}
}

func (s *accountStatusService) VibeImport(context.Context, contract.Principal, contract.VibeImportRequest) (contract.VibeImportResponse, *contract.Error) {
	s.called = true
	return contract.VibeImportResponse{Account: "vibe_x"}, nil
}

func TestVibeImportOwnerSocketOnly(t *testing.T) {
	s := &accountStatusService{}
	a := New(s, nil)
	const path = "/v1/vibe.import"
	const body = `{"label":"First","file":"first"}`
	owner := Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}}
	web := Caller{Principal: owner.Principal, Web: true, Scopes: []contract.Scope{contract.ScopeAdmin}}
	for _, c := range []Caller{web, boxCaller()} {
		if w := request(a.handler(c), path, body); w.Code != http.StatusForbidden || s.called {
			t.Fatalf("non-local owner reached import: %d", w.Code)
		}
	}
	for _, bad := range []string{`{"label":"First","file":"first","active":true}`, `{"label":"First","credential":"synthetic"}`} {
		if w := request(a.handler(owner), path, bad); w.Code != http.StatusBadRequest || s.called {
			t.Fatalf("accepted unsupported input: %d", w.Code)
		}
	}
	if w := request(a.handler(owner), path, body); w.Code != http.StatusOK || !s.called {
		t.Fatalf("owner socket: %d", w.Code)
	}
}
