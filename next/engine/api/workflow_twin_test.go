package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

type takeService struct {
	fakeService
	take contract.Workflow2TakeRequest
}

func (f *takeService) Workflow2Take(_ context.Context, c contract.Principal, r contract.Workflow2TakeRequest) (contract.Workflow2TakeResponse, *contract.Error) {
	f.caller, f.take = c, r
	return contract.Workflow2TakeResponse{}, nil
}

// A box method of workflows v2 answers under both its names, with the same authority.
func TestWorkflowBoxMethodsAnswerUnderBothNames(t *testing.T) {
	f := &takeService{}
	h := New(f, nil).handler(boxCaller())
	other := "workflow2." + strings.TrimPrefix(string(contract.MethodWorkflow2Take), "workflow.")
	if rest, ok := strings.CutPrefix(string(contract.MethodWorkflow2Take), "workflow2."); ok {
		other = "workflow." + rest
	}
	for _, path := range []string{"/v1/" + string(contract.MethodWorkflow2Take), "/v1/" + other} {
		f.take = contract.Workflow2TakeRequest{}
		w := request(h, path, `{"run":"wf_1","max":2}`)
		if w.Code != http.StatusOK || f.take.Run != "wf_1" || f.take.Max != 2 || f.caller.Kind != contract.PrincipalSession {
			t.Fatalf("%s: status %d %s, request %+v, caller %+v", path, w.Code, w.Body, f.take, f.caller)
		}
	}
	if w := request(New(f, nil).handler(Caller{Principal: contract.Principal{Kind: contract.PrincipalEngine}}), "/v1/"+other, `{"run":"wf_1"}`); w.Code == http.StatusOK {
		t.Fatalf("the other name skipped the method's access rule: %d", w.Code)
	}
}
