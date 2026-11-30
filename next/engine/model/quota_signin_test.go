package model

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// The usage read hands a refused sign-in to the store with its name, its token's end and the proxy's reading.
func TestQuotaReadWarnsOfARefusedSignIn(t *testing.T) {
	state := "sign_in_needed"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/quota") {
			fmt.Fprint(w, `{"files":[{"auth_index":"invented","status_code":200,"windows":[]}]}`)
			return
		}
		fmt.Fprintf(w, `{"credentials":[{"id":"invented","auth_index":"invented","provider":"claude","state":%q,"sign_in_by":"2026-11-30T18:38:07-06:00",
			"renewal_error":{"code":"refresh_token_expired","http_status":400,"at":"2026-11-30T14:38:07-06:00"}}]}`, state)
	}))
	defer server.Close()
	st := quotaStore(t)
	ctx := context.Background()
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,0,0); INSERT INTO sessions(id,room,name,parent,profile,state,goal,created_at) VALUES('root','r','root',NULL,'p','open','',0)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	q := quotaProxy(server.URL, server.Client().Transport).Quotas("key", st, time.Now)
	warnings := func() []contract.AccountFailed {
		t.Helper()
		events, err := st.Events(ctx, "r", 0, 100, []contract.EventType{"account.failed"})
		if err != nil {
			t.Fatal(err)
		}
		var out []contract.AccountFailed
		for _, event := range events {
			out = append(out, event.Body.(contract.AccountFailed))
		}
		return out
	}
	for range 2 {
		q.Clear()
		if _, err := q.Read(ctx); err != nil {
			t.Fatal(err)
		}
	}
	got := warnings()
	end := time.Date(2026, 11, 30, 18, 38, 7, 0, time.FixedZone("", -6*3600))
	if len(got) != 1 || got[0].AccountID != "account" || got[0].Name != "Claude account Personal" || got[0].SignInBy == nil || !got[0].SignInBy.Equal(end) ||
		got[0].RenewalError == nil || got[0].RenewalError.Code != "refresh_token_expired" || got[0].RenewalError.HTTPStatus != 400 {
		t.Fatalf("warnings = %+v", got)
	}
	state = "connected"
	q.Clear()
	if _, err := q.Read(ctx); err != nil {
		t.Fatal(err)
	}
	state = "sign_in_expired"
	q.Clear()
	if _, err := q.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if got := warnings(); len(got) != 2 {
		t.Fatalf("a refusal after the account served again should warn again: %+v", got)
	}
}
