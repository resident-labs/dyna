package api

import (
	"net/http"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestRuntimeUpgradeOnlyOnOwnerSocket(t *testing.T) {
	a := New(&fakeService{}, nil)
	a.SetRuntimeMaintenance(nil, "candidate", nil)
	owner := Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}}
	web := Caller{Principal: owner.Principal, Web: true, Scopes: []contract.Scope{contract.ScopeAdmin}}
	for name, h := range map[string]http.Handler{"owner": a.handler(owner), "box": a.handler(boxCaller()), "web": a.handler(web), "run": a.runHandler("sub", "room")} {
		got := request(h, "/v1/"+string(RuntimeMaintenance), `{"Mode":"invalid"}`)
		if (got.Code == http.StatusConflict) != (name == "owner") {
			t.Errorf("%s got %d: %s", name, got.Code, got.Body)
		}
	}
}
