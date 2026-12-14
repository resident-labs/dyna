package acp

import (
	"encoding/json"
	"strings"
)

// Handler serves the agent on the reading goroutine. No callback may block
// or call the client. Missing callbacks never grant permission.
type Handler struct {
	Active func(sessionID string) bool
	Allow  func(name string, input json.RawMessage) bool
	Notify func(method string, params json.RawMessage)
}

// Request is the whole client capability surface. Filesystem, terminal and
// future extension methods are not delegated. Even an authorized call only
// gets permission once; there is no grant for future turns.
func (h Handler) Request(method string, raw json.RawMessage) (any, error) {
	switch method {
	case "elicitation/create", "session/elicitation":
		return elicitation(method, raw), nil
	case "session/request_permission":
	default:
		return nil, &Error{Code: MethodNotFound, Message: "method not found: " + method}
	}
	var req struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ID       string          `json:"toolCallId"`
			Name     string          `json:"name"`
			RawInput json.RawMessage `json:"rawInput"`
		} `json:"toolCall"`
		Options []struct {
			ID   string `json:"optionId"`
			Kind string `json:"kind"`
		} `json:"options"`
	}
	cancelled := map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	if json.Unmarshal(raw, &req) != nil || req.SessionID == "" || req.ToolCall.ID == "" || strings.HasPrefix(req.ToolCall.ID, "interaction_") || h.Active == nil || !h.Active(req.SessionID) {
		return cancelled, nil
	}
	wanted := "reject_once"
	if req.ToolCall.Name != "" && h.Allow != nil && h.Allow(req.ToolCall.Name, req.ToolCall.RawInput) {
		wanted = "allow_once"
	}
	for _, o := range req.Options {
		if o.Kind == wanted && o.ID != "" {
			return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": o.ID}}, nil
		}
	}
	return cancelled, nil
}

// elicitation answers agy's request for input as T3 answers one nobody responds to: a form is cancelled, any other mode is declined
// (adapter.ts:8423-8544). The wire shape is flat for elicitation/create and nested under "action" for the legacy session/elicitation
// (effect-acp client.test.ts:1691-1723). T3 shows the form to the user; Dyna cannot ask, so it is always cancelled. The agent is told in
// its instructions to ask the owner through Dyna's question tool.
func elicitation(method string, raw json.RawMessage) any {
	var req struct {
		Mode string `json:"mode"`
	}
	_ = json.Unmarshal(raw, &req)
	action := "decline"
	if req.Mode == "form" {
		action = "cancel"
	}
	if method == "session/elicitation" {
		return map[string]any{"action": map[string]any{"action": action}}
	}
	return map[string]any{"action": action}
}
