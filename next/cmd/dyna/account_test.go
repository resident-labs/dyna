package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

func (f *fakeClient) AccountsList(context.Context, contract.AccountsListRequest) (contract.AccountsListResponse, error) {
	return contract.AccountsListResponse{}, nil
}
func (f *fakeClient) AccountsQuota(context.Context, contract.AccountsQuotaRequest) (contract.AccountsQuotaResponse, error) {
	return contract.AccountsQuotaResponse{}, nil
}
func (f *fakeClient) AccountsSetLimits(context.Context, contract.AccountsSetLimitsRequest) (contract.AccountsSetLimitsResponse, error) {
	return contract.AccountsSetLimitsResponse{}, nil
}
func (f *fakeClient) AccountsRemove(context.Context, contract.AccountsRemoveRequest) (contract.AccountsRemoveResponse, error) {
	return contract.AccountsRemoveResponse{}, nil
}
func (f *fakeClient) AccountsResume(context.Context, contract.AccountsResumeRequest) (contract.AccountsResumeResponse, error) {
	return contract.AccountsResumeResponse{}, nil
}
func (f *fakeClient) AccountsActivate(context.Context, contract.AccountsActivateRequest) (contract.AccountsActivateResponse, error) {
	return contract.AccountsActivateResponse{}, nil
}

func (f *fakeClient) AccountsRefresh(context.Context, contract.AccountsRefreshRequest) (contract.AccountsRefreshResponse, error) {
	return contract.AccountsRefreshResponse{}, nil
}
func (f *fakeClient) SessionSetAccount(context.Context, contract.SessionSetAccountRequest) (contract.SessionSetAccountResponse, error) {
	return contract.SessionSetAccountResponse{}, nil
}
func (f *fakeClient) AddonSetEnabled(context.Context, contract.AddonSetEnabledRequest) (contract.AddonSetEnabledResponse, error) {
	return contract.AddonSetEnabledResponse{}, nil
}
func (f *fakeClient) AddonSetRootOnly(context.Context, contract.AddonSetRootOnlyRequest) (contract.AddonSetRootOnlyResponse, error) {
	return contract.AddonSetRootOnlyResponse{}, nil
}

func TestSocketEnvironment(t *testing.T) {
	t.Setenv("DYNA_SOCKET", "/tmp/owner-test.sock")
	if defaultSocket() != "/tmp/owner-test.sock" {
		t.Fatal(defaultSocket())
	}
}

type guidanceTransport func(*http.Request) (*http.Response, error)

func (f guidanceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestAccountAndAddonRequests(t *testing.T) {
	var calls []string
	c := &socketClient{http: &http.Client{Transport: guidanceTransport(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, r.URL.Path+" "+string(b))
		body := `{}`
		if r.URL.Path == "/v1/accounts.list" {
			body = `{"accounts":[{"id":"acc","label":"primary","rooms":["r"],"preferred":["r"]}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
		want string
	}{
		{accountCommand(func() client { return c }), []string{"remove", "vibe_fixture", "--confirm"}, `/v1/accounts.remove {"accountId":"vibe_fixture","stopLast":true}`},
		{accountCommand(func() client { return c }), []string{"list"}, "/v1/accounts.list {}"},
		{accountCommand(func() client { return c }), []string{"activate", "primary", "--confirm", "--when-idle"}, `/v1/accounts.activate {"account":"acc","confirm":true,"whenIdle":true}`},
		{accountCommand(func() client { return c }), []string{"refresh", "agy_fixture"}, `/v1/accounts.refresh {"account":"agy_fixture","recreate":false}`},
		{accountCommand(func() client { return c }), []string{"refresh", "agy_fixture", "8", "--confirm"}, `/v1/accounts.refresh {"account":"agy_fixture","generation":8,"confirm":true,"recreate":false}`},
		{accountCommand(func() client { return c }), []string{"recreate", "agy_fixture"}, `/v1/accounts.refresh {"account":"agy_fixture","recreate":true}`},
		{accountCommand(func() client { return c }), []string{"recreate", "agy_fixture", "8", "--confirm"}, `/v1/accounts.refresh {"account":"agy_fixture","generation":8,"confirm":true,"recreate":true}`},
		{accountCommand(func() client { return c }), []string{"quota"}, "/v1/accounts.quota {}"},
		{accountCommand(func() client { return c }), []string{"limit", "primary", "--rooms", "all", "--prefer", "none"}, `/v1/accounts.set_limits {"accountId":"acc","rooms":null,"preferred":null}`},
		{accountCommand(func() client { return c }), []string{"resume", "primary"}, `/v1/accounts.resume {"accountId":"acc"}`},
		{setAccountCommand(func() client { return c }), []string{"ses", "primary"}, `/v1/session.set_account {"session":"ses","account":"acc"}`},
		{setAccountCommand(func() client { return c }), []string{"ses", "auto"}, `/v1/session.set_account {"session":"ses"}`},
		{addonCommand(func() client { return c }), []string{"set", "skill", "test", "--room", "r", "--enabled", "off", "--root-only", "on"}, `/v1/addon.set_root_only {"kind":"skill","name":"test","room":"r","rootOnly":true}`},
	} {
		tc.cmd.SetArgs(tc.args)
		if err := tc.cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		if got := calls[len(calls)-1]; got != tc.want {
			t.Fatalf("got %s want %s", got, tc.want)
		}
	}
}

func TestAccountLimitRequiresFlag(t *testing.T) {
	cmd := accountCommand(func() client { t.Fatal("no request expected"); return nil })
	cmd.SetArgs([]string{"limit", "primary"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "give --rooms or --prefer") {
		t.Fatalf("%v", err)
	}
}
func TestAccountListEmptyScopes(t *testing.T) {
	cmd := accountCommand(func() client {
		return &socketClient{http: &http.Client{Transport: guidanceTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"accounts":[{"id":"a","label":"primary"}]}`))}, nil
		})}}
	})
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"list"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "rooms=all\tprefer=none") {
		t.Fatal(out.String())
	}
}

func TestAccountListRuntimes(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{}`, "No provider activations recorded.\n"},
		{`{"accounts":[{"id":"other"}],"activations":[
			{"provider":"agy","state":"held","target":"first","detail":"launch failed"},
			{"provider":"anthropic","state":"draining","account":"old","target":"new"},
			{"provider":"openai","state":"active","account":"current"}]}`,
			"agy\theld\ttarget=first\tlaunch failed\nanthropic\tdraining\tpublished=old\ttarget=new\nopenai\tactive\tpublished=current\n"},
	} {
		cmd := accountCommand(func() client {
			return &socketClient{http: &http.Client{Transport: guidanceTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/v1/accounts.list" {
					t.Fatal(r.URL.Path)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}}
		})
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"list", "--runtimes"})
		if err := cmd.Execute(); err != nil || out.String() != tc.want {
			t.Fatalf("got %q, %v; want %q", out.String(), err, tc.want)
		}
	}
}

func TestAccountRefreshRejectsIncompleteConfirmation(t *testing.T) {
	for _, args := range [][]string{{"a", "--confirm"}, {"a", "7"}, {"a", "0", "--confirm"}, {"a", "7", "--confirm", "--when-idle"}} {
		cmd := accountCommand(func() client { t.Fatal("no request expected"); return nil })
		cmd.SetArgs(append([]string{"refresh"}, args...))
		if err := cmd.Execute(); err == nil {
			t.Fatal(args)
		}
	}
}

func TestAccountRefreshBusyPreviewAndWait(t *testing.T) {
	socket := newClient("unused")
	if socket.http.Timeout != 0 {
		t.Fatal("owner client imposes its own deadline")
	}
	socket.http.Transport = guidanceTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/accounts.refresh" {
			t.Fatal(r.URL.Path)
		}
		if _, ok := r.Context().Deadline(); ok {
			t.Fatal("CLI shortened the quiet window")
		}
		var req contract.AccountsRefreshRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		body := `{"account":"a","generation":7,"busy":true}`
		if req.Confirm {
			if req.Account != "a" || req.Generation != 7 || req.Wait != "1h" || req.Recreate {
				t.Fatal(req)
			}
			body = `{"account":"a","generation":9,"unavailable":5}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"refresh", "a"}, "availability was not checked.\nExpired conversations start fresh. To wait for idle and refresh: dyna account refresh a 7 --confirm --wait 5m"},
		{[]string{"refresh", "a", "7", "--confirm", "--wait", "60m"}, "Conversations already unavailable before refresh: 5\na: refreshed runtime, generation 9"},
	} {
		cmd := accountCommand(func() client { return socket })
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetArgs(tc.args)
		if err := cmd.Execute(); err != nil || !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), "unavailable before refresh: 0") {
			t.Fatal(out.String(), err)
		}
	}
	for _, args := range [][]string{{"refresh", "a", "--wait", "1m"}, {"refresh", "a", "7", "--confirm", "--wait", "0"}, {"recreate", "a", "7", "--confirm", "--wait", "1m"}} {
		cmd := accountCommand(func() client { t.Fatal("unexpected request"); return nil })
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Fatal(args)
		}
	}
}
