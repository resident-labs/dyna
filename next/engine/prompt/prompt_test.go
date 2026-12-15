package prompt

import (
	_ "embed"
	"strings"
	"testing"
)

//go:embed testdata/core.txt
var approvedCore string

func TestCoreMatchesApprovedText(t *testing.T) {
	want := strings.TrimSuffix(approvedCore, "\n")
	if Core != want {
		t.Fatalf("Core does not match the approved text:\ngot:\n%s\nwant:\n%s", Core, want)
	}
}

func TestSessionPrefixHasOnlySharedRecoveryInstructions(t *testing.T) {
	for _, command := range []string{"dyna context show preamble", "dyna context show skills"} {
		if !strings.Contains(SessionPrefix, command) || strings.Contains(Core, command) {
			t.Fatalf("%s must be available to sessions but not workflow agents", command)
		}
	}
	for _, role := range []Role{Root, Lead, Worker} {
		v := Vars{Role: role, Name: "worker", Host: "engine-host", RoomRules: "/private/room-rules", GlobalRules: "/private/global-rules"}
		head := Session(v)
		if !strings.HasPrefix(head, SessionPrefix+"\n\n") || strings.Count(head, SessionPrefix) != 1 {
			t.Errorf("%s must start with the shared prefix once", role)
		}
		for _, detail := range []string{v.Host, v.RoomRules, v.GlobalRules} {
			if strings.Contains(SessionPrefix, detail) || strings.Contains(head, detail) != (role == Root) {
				t.Errorf("wrong scope for %s in %s", detail, role)
			}
		}
	}
}
