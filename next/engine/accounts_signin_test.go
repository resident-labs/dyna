package engine

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

// A refused renewal reads "sign in again before" while the token serves, and expired only once it has ended.
func TestAccountsListSaysWhenARefusedSignInStopsServing(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, id := range []string{"serving", "ended"} {
		if err := st.SaveProxyAuth(ctx, store.ProxyAuth{ID: id, Provider: "claude", Record: []byte(`{}`)}, true); err != nil {
			t.Fatal(err)
		}
		if err := st.BindAccount(ctx, contract.AccountID(id), id, contract.ProviderAnthropic, id); err != nil {
			t.Fatal(err)
		}
	}
	proxy, err := model.NewProxy(t.TempDir(), t.TempDir(), "invented-management-key")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"credentials":[
			{"id":"serving","auth_index":"1","provider":"claude","state":"sign_in_needed","sign_in_by":"2026-11-30T18:38:07-06:00",
			 "renewal_error":{"code":"refresh_token_expired","http_status":400,"message":"token refresh failed","at":"2026-11-30T14:38:07-06:00"}},
			{"id":"ended","auth_index":"2","provider":"claude","state":"sign_in_expired","renewal_error":{"code":"unauthorized","http_status":401}}]}`))
	})}
	go func() { _ = server.Serve(proxy.Listener) }()
	defer server.Close()
	actions := NewAccountActions(New(st, nil, nil, time.Now), proxy.Connections("invented-management-key", st, time.Now), proxy.Quotas("invented-management-key", st, time.Now))
	listed, problem := actions.AccountsList(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.AccountsListRequest{})
	if problem != nil {
		t.Fatal(problem)
	}
	byID := map[contract.AccountID]contract.Account{}
	for _, account := range listed.Accounts {
		byID[account.ID] = account
	}
	serving, ended := byID["serving"], byID["ended"]
	end := time.Date(2026, 11, 30, 18, 38, 7, 0, time.FixedZone("", -6*3600))
	refused := end.Add(-4 * time.Hour)
	if serving.State != contract.AccountSignInNeeded || serving.Reason != contract.AccountSignInRejected || serving.SignInBy == nil || !serving.SignInBy.Equal(end) {
		t.Fatalf("serving account = %+v", serving)
	}
	if failure := serving.RenewalError; failure == nil || failure.Code != "refresh_token_expired" || failure.HTTPStatus != 400 || failure.At == nil || !failure.At.Equal(refused) {
		t.Fatalf("serving renewal error = %+v", serving.RenewalError)
	}
	if ended.State != contract.AccountSignInExpired || ended.SignInBy != nil || ended.RenewalError == nil || ended.RenewalError.HTTPStatus != 401 || ended.RenewalError.At != nil {
		t.Fatalf("ended account = %+v, renewal error %+v", ended, ended.RenewalError)
	}
}
