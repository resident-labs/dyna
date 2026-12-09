package contract

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHostexecGrantReason(t *testing.T) {
	for _, tc := range []struct {
		reason string
		valid  bool
	}{
		{"Inspect host logs", true}, {"", false}, {"two\nlines", false}, {strings.Repeat("x", 301), false},
	} {
		data, err := json.Marshal(struct {
			Room   RoomID     `json:"room"`
			To     Principal  `json:"to"`
			Hosts  []HostName `json:"hosts"`
			Reason string     `json:"reason"`
		}{"room", Principal{Kind: PrincipalSession, Session: "s"}, []HostName{"host"}, tc.reason})
		if err != nil {
			t.Fatal(err)
		}
		var args HostexecGrantArgs
		err = json.Unmarshal(data, &args)
		if (err == nil) != tc.valid {
			t.Fatalf("reason %q: %v", tc.reason, err)
		}
	}
}

func TestHostexecGrantUnmarshalToAndErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		raw    string
		wantTo Principal
	}{
		"string-name":   {`{"to":"m4-3dec-impl","hosts":["desktop"],"reason":"run tests"}`, Principal{Kind: PrincipalSession, Session: "m4-3dec-impl"}},
		"string-id":     {`{"to":"ses_123","hosts":["desktop"],"reason":"run tests"}`, Principal{Kind: PrincipalSession, Session: "ses_123"}},
		"string-empty":  {`{"to":"","hosts":["desktop"],"reason":"run tests"}`, Principal{}},
		"omitted-to":    {`{"hosts":["desktop"],"reason":"run tests"}`, Principal{}},
		"null-to":       {`{"to":null,"hosts":["desktop"],"reason":"run tests"}`, Principal{}},
		"object-to":     {`{"to":{"kind":"session","session":"ses_456"},"hosts":["desktop"],"reason":"run tests"}`, Principal{Kind: PrincipalSession, Session: "ses_456"}},
		"object-nokind": {`{"to":{"session":"child"},"hosts":["desktop"],"reason":"run tests"}`, Principal{Session: "child"}},
	} {
		var args HostexecGrantArgs
		if err := json.Unmarshal([]byte(tc.raw), &args); err != nil {
			t.Fatalf("%s: unexpected error: %v", name, err)
		}
		if args.To != tc.wantTo {
			t.Fatalf("%s: to = %+v, want %+v", name, args.To, tc.wantTo)
		}
	}

	for name, tc := range map[string]struct {
		raw  string
		want string
	}{
		"non-session-principal": {`{"to":{"kind":"owner"},"hosts":["desktop"],"reason":"run tests"}`, "to must be a session name, ID, or session principal"},
		"non-string-to":         {`{"to":123,"hosts":["desktop"],"reason":"run tests"}`, "to must be a session name, ID, or session principal"},
		"missing-hosts":         {`{"to":"child","reason":"run tests"}`, "hosts is required (a list of host names)"},
		"empty-hosts":           {`{"to":"child","hosts":[],"reason":"run tests"}`, "hosts is required (a list of host names)"},
		"missing-reason":        {`{"to":"child","hosts":["desktop"]}`, "reason is required (one line, at most 300 characters)"},
		"multiline-reason":      {`{"to":"child","hosts":["desktop"],"reason":"line1\nline2"}`, "reason must be one line of at most 300 characters"},
		"long-reason":           {`{"to":"child","hosts":["desktop"],"reason":"` + strings.Repeat("x", 301) + `"}`, "reason must be one line of at most 300 characters"},
		"unknown-field":         {`{"command":"ls","hosts":["desktop"],"reason":"run"}`, `unknown field "command"`},
	} {
		var args HostexecGrantArgs
		err := json.Unmarshal([]byte(tc.raw), &args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
