package sandboxmcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
)

func TestEnableCoreToolsMarksFiveEagerAndSelfContainedBash(t *testing.T) {
	coreSrv := New(compute.Tools(compute.New(nil).Bind(contract.ToolScope{}), false, nil), func() contract.TurnID { return "t1" })
	coreSrv.EnableCoreTools()

	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	req := httptest.NewRequest(http.MethodPost, "/", body)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	coreSrv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("tools/list status = %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				Meta        map[string]any `json:"_meta"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(resp.Result.Tools) != len(contract.CoreTools) {
		t.Fatalf("tools count = %d, want %d: %+v", len(resp.Result.Tools), len(contract.CoreTools), resp.Result.Tools)
	}
	var bashDesc string
	for _, tool := range resp.Result.Tools {
		if !slices.Contains(contract.CoreTools, tool.Name) {
			t.Fatalf("unexpected tool %q", tool.Name)
		}
		if always, _ := tool.Meta["antigravity/alwaysLoad"].(bool); !always {
			t.Fatalf("tool %q missing _meta[antigravity/alwaysLoad]=true: %+v", tool.Name, tool.Meta)
		}
		if tool.Name == "bash" {
			bashDesc = tool.Description
		}
	}
	for _, want := range []string{"dyna --help", "gh -R owner/repo", "dyna web QUERY", "dyna mcp search", contract.SessionRecovery} {
		if !strings.Contains(bashDesc, want) {
			t.Fatalf("core bash description missing %q: %q", want, bashDesc)
		}
	}

	// Narrow roles do not receive main-session guidance.
	narrowSrv := New(compute.Tools(compute.New(nil).Bind(contract.ToolScope{}), false, contract.AgentTools), func() contract.TurnID { return "t1" })
	for _, tool := range narrowSrv.Tools() {
		if strings.Contains(tool.Description, contract.SessionRecovery) {
			t.Fatalf("session recovery leaked into agent tool %q", tool.Name)
		}
		if tool.Meta["antigravity/alwaysLoad"] != nil {
			t.Fatalf("narrow tool %q loads eagerly: %+v", tool.Name, tool.Meta)
		}
	}
}
