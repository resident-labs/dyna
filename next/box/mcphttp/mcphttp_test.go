package mcphttp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStructuredContentOnWire(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"", ""}, {`null`, ""}, {`"same"`, ""},
		{`"different"`, `{"result":"different"}`},
		{` [1,"two"] `, `{"result":[1,"two"]}`},
		{`false`, `{"result":false}`}, {`9007199254740993`, `{"result":9007199254740993}`},
		{` {"job":"j1"} `, `{"job":"j1"}`},
	} {
		r := Result{Content: []Content{{Type: "text", Text: "same"}}, IsError: true, StructuredContent: json.RawMessage(tc.raw)}
		var got Result
		if err := json.Unmarshal(r.wire(), &got); err != nil {
			t.Fatal(err)
		}
		if string(got.StructuredContent) != tc.want || !got.IsError || len(got.Content) != 1 || got.Content[0] != r.Content[0] || string(r.StructuredContent) != tc.raw {
			t.Errorf("input %q: %+v", tc.raw, got)
		}
	}
}

func TestStructuredContentOnProgressStream(t *testing.T) {
	var transport Transport
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"progressToken":"progress"}}}`))
	req.Header.Set("Accept", "text/event-stream")
	rec := httptest.NewRecorder()
	transport.Serve(rec, req, Endpoint{ParseCall: func(json.RawMessage) (func(context.Context) Result, bool) {
		return func(context.Context) Result {
			return Result{Content: []Content{{Type: "text", Text: "notes"}}, StructuredContent: json.RawMessage(`"notes"`)}
		}, true
	}})
	body := rec.Body.String()
	if !strings.Contains(body, `"method":"notifications/progress"`) || !strings.Contains(body, `"text":"notes"`) || strings.Contains(body, `"structuredContent"`) {
		t.Fatal(body)
	}
}
