package engine

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

// A box message's copy under its other name reaches a box that knows that name, and a box of this build skips it, so it acts on
// each message once.
func TestAWorkflowBoxMessageTwinIsSkippedByThisBuild(t *testing.T) {
	steer := contract.Workflow2Steer{Run: "wf_1", Node: "abc", Text: "skip the generated files"}
	twin := contract.BoxMessageType(twinName(string(steer.BoxMessageType())))
	if twinName(string(twin)) != string(steer.BoxMessageType()) {
		t.Fatalf("%s and %s are not each other's twin", steer.BoxMessageType(), twin)
	}
	raw, err := json.Marshal(contract.BoxMessage{Body: twinMessage{steer}})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Type contract.BoxMessageType `json:"type"`
		Body contract.Workflow2Steer `json:"body"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil || wire.Type != twin || wire.Body != steer {
		t.Fatalf("twin: %s %v", raw, err)
	}
	var msg contract.BoxMessage
	if err := json.Unmarshal(raw, &msg); !errors.Is(err, contract.ErrUnknownBoxMessage) {
		t.Fatalf("this build decoded the twin: %v %#v", err, msg.Body)
	}
}
