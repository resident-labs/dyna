package dynamcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box/mcphttp"
	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/contract"
)

// The calls a live root made for an hourly wake: each now goes through or says which field takes what.
func TestSubscriptionAddCallsSayWhatEachFieldTakes(t *testing.T) {
	var forwarded []byte
	server, err := New(func(_ context.Context, m contract.Method, body []byte) ([]byte, *contract.Error) {
		if m != contract.MethodSubscriptionAdd {
			t.Fatalf("forwarded %s", m)
		}
		forwarded = body
		return []byte(`{"id":"sub_a"}`), nil
	}, nil, post.Preparer{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, args, want string }{
		{"every in seconds", `{"action":"add","scope":"session","session":"ses_a","every":3600,"wake":"ses_a"}`,
			`every is a duration string such as "1h", "15m" or "90s", not the number 3600`},
		{"wake as an object", `{"action":"add","scope":"session","session":"ses_a","every":"1h","wake":{"session":"ses_a"}}`,
			`wake is a session name or ID as a string, such as "upstream-sync" or "ses_…", not an object`},
		{"the old milliseconds and principal", `{"action":"add","scope":"session","session":"ses_a","every":3600000,"wake":{"kind":"session","session":"ses_a"}}`,
			`every is a duration string such as "1h", "15m" or "90s", not the number 3600000`},
		{"session as an object", `{"action":"add","scope":"session","session":{"id":"ses_a"},"every":"1h","wake":"ses_a"}`,
			`session is a session name or ID as a string, such as "upstream-sync" or "ses_…", not an object`},
	} {
		forwarded = nil
		out := server.call(context.Background(), callParams{Name: "subscription", Arguments: arguments(t, tc.args)})
		var problem contract.Error
		if err := json.Unmarshal(out.StructuredContent, &problem); err != nil {
			t.Fatal(err)
		}
		if !out.IsError || problem.Code != contract.ErrInvalid || problem.Message != tc.want || forwarded != nil {
			t.Errorf("%s: %+v, forwarded %s", tc.name, problem, forwarded)
		}
	}
	out := server.call(context.Background(), callParams{Name: "subscription", Arguments: arguments(t, `{"action":"add","scope":"session","session":"upstream-sync","every":"1h","wake":"upstream-sync"}`)})
	if out.IsError {
		t.Fatalf("%+v", out)
	}
	var req contract.SubscriptionAddRequest
	if err := json.Unmarshal(forwarded, &req); err != nil {
		t.Fatal(err)
	}
	if req.Scope != contract.ScopeSession || req.Session != "upstream-sync" || req.Every != "1h" || req.Wake != "upstream-sync" {
		t.Fatalf("forwarded %+v", req)
	}
}

func TestSubscriptionFireDataHTTPBoundary(t *testing.T) {
	data := `"` + strings.Repeat("a", (1<<20)-2) + `"`
	forwarded := false
	server, err := New(func(_ context.Context, method contract.Method, body []byte) ([]byte, *contract.Error) {
		forwarded = true
		if method != contract.MethodSubscriptionFire {
			t.Fatalf("method %s", method)
		}
		var req contract.SubscriptionFireRequest
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatal(err)
		}
		if req.ID != "sub_a" || string(req.Data) != data {
			t.Fatal("payload changed in transit")
		}
		return []byte(`{}`), nil
	}, nil, post.Preparer{})
	if err != nil {
		t.Fatal(err)
	}
	rpc := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"subscription","arguments":{"action":"fire","id":"sub_a","data":` + data + `}}}`
	w := httptest.NewRecorder()
	server.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/dyna/", strings.NewReader(rpc)))
	var got mcphttp.Response
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !forwarded || got.Error != nil || strings.Contains(w.Body.String(), `"isError":true`) {
		t.Fatalf("forwarded %v, response %s", forwarded, w.Body.String())
	}
}

func TestSubscriptionFieldsAreDescribed(t *testing.T) {
	list, _, err := registry()
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range list {
		if item.Name != "subscription" {
			continue
		}
		for _, field := range []string{"scope", "room", "session", "on", "where", "every", "wake", "run", "workflow", "key", "latest", "parent"} {
			if item.InputSchema.Properties[field].Description == "" {
				t.Errorf("%s has no description", field)
			}
		}
		if description := item.InputSchema.Properties["key"].Description; !strings.Contains(description, "fire: Use this key as written") || !strings.Contains(description, "add: A key's events are handled") {
			t.Errorf("action-specific key descriptions lost: %s", description)
		}
		for _, field := range []string{"every", "wake", "session"} {
			if got := item.InputSchema.Properties[field].Type; got != "string" {
				t.Errorf("%s is %s", field, got)
			}
		}
		for _, field := range []string{"on", "every"} {
			desc := item.InputSchema.Properties[field].Description
			if !strings.HasSuffix(desc, "For add and update.") || strings.Contains(desc, "add: ") {
				t.Errorf("%s description: %s", field, desc)
			}
		}
		if !strings.Contains(item.Description, "on replaces event types") || !strings.Contains(item.Description, "every replaces the schedule") {
			t.Errorf("update help lacks on/every guidance: %s", item.Description)
		}
		return
	}
	t.Fatal("no subscription tool")
}

func TestSubscriptionUpdateCallsForwardOnAndEveryAndRefuseNumericEvery(t *testing.T) {
	var forwarded []byte
	server, err := New(func(_ context.Context, m contract.Method, body []byte) ([]byte, *contract.Error) {
		if m != contract.MethodSubscriptionUpdate {
			t.Fatalf("forwarded %s", m)
		}
		forwarded = body
		return []byte(`{}`), nil
	}, nil, post.Preparer{})
	if err != nil {
		t.Fatal(err)
	}
	out := server.call(context.Background(), callParams{Name: "subscription", Arguments: arguments(t, `{"action":"update","id":"sub_a","every":300}`)})
	var problem contract.Error
	if err := json.Unmarshal(out.StructuredContent, &problem); err != nil {
		t.Fatal(err)
	}
	if !out.IsError || problem.Code != contract.ErrInvalid || problem.Message != `every is a duration string such as "1h", "15m" or "90s", not the number 300` || forwarded != nil {
		t.Fatalf("numeric every: %+v, forwarded %s", problem, forwarded)
	}
	out = server.call(context.Background(), callParams{Name: "subscription", Arguments: arguments(t, `{"action":"update","id":"sub_a","on":["github.pr.changed","github.ci.finished"],"every":""}`)})
	if out.IsError {
		t.Fatalf("%+v", out)
	}
	var req contract.SubscriptionUpdateRequest
	if err := json.Unmarshal(forwarded, &req); err != nil {
		t.Fatal(err)
	}
	if req.ID != "sub_a" || req.On == nil || len(*req.On) != 2 || (*req.On)[1] != "github.ci.finished" || req.Every == nil || *req.Every != "" {
		t.Fatalf("forwarded %+v", req)
	}
}
