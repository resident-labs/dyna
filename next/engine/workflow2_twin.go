package engine

import (
	"encoding/json"
	"strings"

	"github.com/resident-labs/dyna/contract"
)

// Workflows v2's box messages and box methods are known by two names, workflow2.* and workflow.*, while boxes of both builds
// may be up: the switch to v2 renames them, and a box keeps the binary it started with until it restarts, before or after the
// engine's deploy (or its revert). So each box message goes under both names, and each box skips the one it does not know
// (contract.ErrUnknownBoxMessage); the API serves the box methods under both names likewise. Remove only when every old box has been refreshed.

// twinMessage is a v2 box message under its other name.
type twinMessage struct{ contract.BoxMessageBody }

func (t twinMessage) BoxMessageType() contract.BoxMessageType {
	return contract.BoxMessageType(twinName(string(t.BoxMessageBody.BoxMessageType())))
}

func (t twinMessage) MarshalJSON() ([]byte, error) { return json.Marshal(t.BoxMessageBody) }

// twinName turns workflow2.X into workflow.X, and workflow.X into workflow2.X.
func twinName(name string) string {
	if rest, ok := strings.CutPrefix(name, "workflow2."); ok {
		return "workflow." + rest
	}
	return "workflow2." + strings.TrimPrefix(name, "workflow.")
}

// sendWorkflow2 sends a v2 box message to the owner's box under both its names, and says whether the first was sent.
func (s *Service) sendWorkflow2(session contract.SessionID, body contract.BoxMessageBody) bool {
	sent := s.sendAgent(session, body)
	s.sendAgent(session, twinMessage{body})
	return sent
}
