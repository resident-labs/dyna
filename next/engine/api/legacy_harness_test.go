package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
)

type harnessService struct {
	takeService
	harness  contract.Harness
	err      error
	lookedUp contract.BoxID
	cutover  bool
}

func (s *harnessService) AgyCutoverBegun(context.Context) (bool, error) { return s.cutover, nil }

func (s *harnessService) BoxHarness(_ context.Context, id contract.BoxID) (contract.Harness, error) {
	s.lookedUp = id
	return s.harness, s.err
}

func (s *harnessService) SkillList(context.Context, contract.Principal, contract.AddonListRequest) (contract.AddonListResponse, *contract.Error) {
	return contract.AddonListResponse{}, nil
}

func (s *harnessService) TranscriptDigest(context.Context, contract.Principal, contract.TranscriptDigestRequest) (contract.TranscriptDigestResponse, *contract.Error) {
	return contract.TranscriptDigestResponse{}, nil
}

func TestBoxRoutesFollowTheLastHello(t *testing.T) {
	f := &harnessService{}
	models := 0
	a := New(f, func(Caller) http.Handler {
		models++
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	})
	a.SetLocalModelRoute(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("box reached owner model route") }))
	a.SetConversationModelRoute(func(Conversation, Pin) http.Handler {
		t.Fatal("box reached runtime model route")
		return nil
	})
	c := boxCaller()
	h := a.handler(c)
	for _, tc := range []struct {
		name    string
		harness contract.Harness
		err     error
		want    int
	}{
		{"before hello", "", nil, http.StatusForbidden},
		{"legacy PiG", contract.HarnessPig, nil, http.StatusOK},
		{"compute only", "", nil, http.StatusForbidden},
		{"legacy agy", contract.HarnessAgy, nil, http.StatusOK},
		{"unknown", "new", nil, http.StatusForbidden},
		{"lookup failed", contract.HarnessPig, errors.New("unavailable"), http.StatusForbidden},
	} {
		f.harness, f.err = tc.harness, tc.err
		f.caller, models = contract.Principal{}, 0
		for _, path := range []string{"/v1/turn.output", "/model/v1/messages", "/model/v1/chat/completions", "/model/v1/responses"} {
			f.lookedUp = ""
			if got := request(h, path, `{}`); got.Code != tc.want || f.lookedUp != c.Box {
				t.Fatalf("%s %s: status %d, looked up %q", tc.name, path, got.Code, f.lookedUp)
			}
		}
		if tc.want == http.StatusForbidden && (models != 0 || f.caller.Session != "") {
			t.Fatalf("%s reached a handler: models %d caller %+v", tc.name, models, f.caller)
		}
	}
}

func TestComputeOnlyBoxKeepsToolsButNotHarnessMethods(t *testing.T) {
	f := &harnessService{}
	h := New(f, nil).handler(boxCaller())
	for _, m := range []contract.Method{contract.MethodSessionList, contract.MethodSkillList, contract.MethodTranscriptDigest, contract.MethodWorkflow2Take} {
		if got := request(h, "/v1/"+string(m), `{}`); got.Code != http.StatusOK || f.lookedUp != "" {
			t.Fatalf("%s: status %d, looked up %q", m, got.Code, f.lookedUp)
		}
	}
	for _, m := range []contract.Method{contract.MethodBoxCompacted, contract.MethodTurnOutput, contract.MethodTurnActivity, contract.MethodDeliveryDone, contract.MethodTranscriptAppend, contract.MethodTranscriptFetch} {
		if got := request(h, "/v1/"+string(m), `{}`); got.Code != http.StatusForbidden {
			t.Errorf("%s: status %d", m, got.Code)
		}
	}
	// The legacy handler does not mount handoff.result. A future registration must not grant it to compute.
	if rule, ok := tools.MethodRule(contract.MethodHandoffResult); !ok || rule.Access != tools.LegacyHarnessAccess {
		t.Fatal("handoff.result must require a harness")
	}
	if got := request(h, "/v1/handoff.result", `{}`); got.Code != http.StatusNotFound {
		t.Errorf("unexpected box handoff route: %d", got.Code)
	}
}
