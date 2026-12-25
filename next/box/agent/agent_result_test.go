package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestReadResultEnforcesSizeLimitAndRejectsWrongTypes(t *testing.T) {
	schema, err := compileSchema([]byte(`{"type":"object","required":["count"]}`))
	if err != nil {
		t.Fatal(err)
	}
	const head, tail = `{"count":1,"pad":"`, `"}`
	for size, wantProblem := range map[int]bool{stepResultBytes: false, stepResultBytes + 1: true} {
		value, problem := readResult(schema, head+strings.Repeat("x", size-len(head)-len(tail))+tail)
		if (problem != "") != wantProblem || (value == nil) != wantProblem {
			t.Errorf("%d bytes: value %v, problem %q", size, value != nil, problem)
		}
	}
	for text, ok := range map[string]bool{"```\n{\"count\":1}\n```": true, "```json {\"count\":1}```": true, "ok ```{\"count\":1}```": true, "[1]": false, "": false} {
		if _, problem := readResult(schema, text); (problem == "") != ok {
			t.Errorf("%q: problem %q", text, problem)
		}
	}
}

func TestStructuredOutputAcceptsStringEncodedJSONAndKeepsStringSchemasAsStrings(t *testing.T) {
	horizonSchema, err := compileSchema([]byte(`{
		"type": "object",
		"required": ["status", "reason", "body_path", "tests"],
		"properties": {
			"status": {"type": "string", "enum": ["ok", "fail"]},
			"reason": {"type": "string"},
			"body_path": {"type": "string"},
			"tests": {"type": "array", "items": {"type": "string"}}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	tool := structuredOutput(horizonSchema)
	// Claude often sends an untyped object parameter as a JSON-encoded string.
	args, err := tool.PrepareArguments([]byte(`{"result":"{\"status\":\"ok\",\"reason\":\"done\",\"body_path\":\"out.md\",\"tests\":[\"a\"]}"}`))
	if err != nil {
		t.Fatal(err)
	}
	res := tool.Run(t.Context(), contract.ToolRequest{Args: args})
	if res.Error != "" {
		t.Fatalf("string-encoded object rejected: %v", res.Error)
	}
	if !strings.Contains(string(tool.Parameters), `"result":{"description":`) || strings.Contains(string(tool.Parameters), `"result":{"type":"object"}`) || strings.Contains(string(tool.Parameters), `"body_path"`) {
		t.Fatalf("object parameters = %s", tool.Parameters)
	}
	var got map[string]any
	if err := json.Unmarshal(res.Details, &got); err != nil {
		t.Fatal(err)
	}
	if got["status"] != "ok" || got["body_path"] != "out.md" {
		t.Fatalf("decoded result = %v", got)
	}

	// An invalid string-encoded value is still rejected.
	if res := tool.Run(t.Context(), contract.ToolRequest{Args: []byte(`{"result":"{\"status\":\"bogus\"}"}`)}); res.Error == "" {
		t.Fatal("invalid string-encoded object was accepted")
	}
	if res := tool.Run(t.Context(), contract.ToolRequest{Args: []byte(`{"result":"not json"}`)}); res.Error == "" {
		t.Fatal("plain string for object schema was accepted")
	}

	// A schema of type string still receives the plain string directly, even if its text looks like JSON.
	stringSchema, err := compileSchema([]byte(`{"type":"string"}`))
	if err != nil {
		t.Fatal(err)
	}
	stringTool := structuredOutput(stringSchema)
	if !strings.Contains(string(stringTool.Parameters), `"result":{"type":"string"}`) {
		t.Fatalf("string parameters = %s", stringTool.Parameters)
	}
	for _, raw := range []string{`"plain text"`, `"{\"status\":\"ok\"}"`} {
		res := stringTool.Run(t.Context(), contract.ToolRequest{Args: []byte(`{"result":` + raw + `}`)})
		if res.Error != "" {
			t.Fatalf("string %s rejected: %v", raw, res.Error)
		}
		if string(res.Details) != raw {
			t.Fatalf("string %s decoded as %s", raw, res.Details)
		}
	}

	// A failing string schema reports the string constraint error, not a decoded-number type mismatch.
	minLenSchema, err := compileSchema([]byte(`{"type":"string","minLength":5}`))
	if err != nil {
		t.Fatal(err)
	}
	if res := structuredOutput(minLenSchema).Run(t.Context(), contract.ToolRequest{Args: []byte(`{"result":"123"}`)}); !strings.Contains(res.Error, "minLength") {
		t.Fatalf("minLength error = %v", res.Error)
	}
}

func TestStructuredOutputParameterTypeHints(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema string
		want   string
	}{
		{"object", `{"type":"object","properties":{"a":{"type":"string"}}}`, `"result":{"description":"JSON object matching the result schema."}`},
		{"array", `{"type":"array","items":{"type":"string"}}`, `"result":{"type":"array","items":{}}`},
		{"string", `{"type":"string"}`, `"result":{"type":"string"}`},
		{"number", `{"type":"number"}`, `"result":{"type":"number"}`},
		{"integer", `{"type":"integer"}`, `"result":{"type":"integer"}`},
		{"boolean", `{"type":"boolean"}`, `"result":{"type":"boolean"}`},
		{"null", `{"type":"null"}`, `"result":{}`},
		{"union", `{"type":["object","null"]}`, `"result":{}`},
		{"untyped", `{"anyOf":[{"type":"object"},{"type":"string"}]}`, `"result":{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := compileSchema([]byte(tc.schema))
			if err != nil {
				t.Fatal(err)
			}
			params := string(structuredOutput(s).Parameters)
			if !strings.Contains(params, tc.want) {
				t.Errorf("parameters = %s, want substring %s", params, tc.want)
			}
		})
	}
}

func TestReadResultExtractsLastFencedBlockOrJSONAfterProse(t *testing.T) {
	objSchema, err := compileSchema([]byte(`{"type":"object","required":["count"],"properties":{"count":{"type":"number"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		text string
		want float64
	}{
		{"prose before object", "The changes are complete.\n\n{\"count\": 3}", 3},
		{"prose before and after object", "Here is the result:\n{\"count\": 4}\nAll tests pass.", 4},
		{"prose before fenced block", "The changes are complete.\n```json\n{\"count\": 5}\n```", 5},
		{"prose around fenced block", "Summary:\n```json\n{\"count\": 6}\n```\nDone.", 6},
		{"two fenced blocks", "```go\nfunc f() {}\n```\n```json\n{\"count\": 7}\n```", 7},
		{"two json fenced blocks takes last", "```\n{\"count\": 1}\n```\n```\n{\"count\": 2}\n```", 2},
		{"fenced shell then bare json", "```sh\ngo test ./...\n```\n{\"count\": 8}", 8},
		{"fenced json then fenced shell", "```json\n{\"count\": 9}\n```\n```sh\ngo test ./...\n```", 9},
		{"backticks inside json string in fence", "```json\n{\"count\": 10, \"note\": \"```go\\nx\\n```\"}\n```", 10},
		{"braces and escaped quotes in string", `Done: {"count": 11, "note": "a } \"b\" \\"}`, 11},
		{"unmatched quote before json", `Fixed 24" monitor bug: {"count": 12}`, 12},
		{"unmatched quote after json", `Result: {"count": 13} on 24" monitor.`, 13},
		{"trailing non-json braces and markdown link", "Result: {\"count\": 14}\nSee [docs](https://example.com) and {placeholder}.", 14},
		{"crlf fenced block", "Done.\r\n```json\r\n{\"count\": 15}\r\n```\r\n", 15},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, problem := readResult(objSchema, tc.text)
			if problem != "" {
				t.Fatalf("unexpected problem: %s", problem)
			}
			var got map[string]any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if got["count"] != tc.want {
				t.Fatalf("count = %v, want %v", got["count"], tc.want)
			}
		})
	}

	arrSchema, err := compileSchema([]byte(`{"type":"array","items":{"type":"integer"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if raw, problem := readResult(arrSchema, "Found these IDs:\n[1, 2, 3]"); problem != "" || string(raw) != "[1,2,3]" {
		t.Fatalf("array after prose: raw=%s problem=%q", raw, problem)
	}

	// Refusal cases: invalid JSON, wrong shape, nested object inside invalid top-level object.
	for _, tc := range []struct {
		name        string
		text        string
		wantContain string
	}{
		{"plain prose", "Done.", "not JSON"},
		{"invalid json after prose", "Here is the result: {count: 3}", "not JSON"},
		{"invalid json in fence", "```json\n{bad}\n```", "not JSON"},
		{"wrong shape after prose", `Here is the result: {"count": "many"}`, "want number"},
		{"wrong shape in fence", "```json\n{\"count\": \"many\"}\n```", "want number"},
		{"nested object not plucked from top-level object", `Result: {"outer": {"count": 1}}`, "missing property"},
		{"adversarial unmatched quote and closers", `{"` + strings.Repeat("}", 100_000), "not JSON"},
		{"adversarial nested non-json brackets", strings.Repeat("[", 50_000) + "x" + strings.Repeat("]", 50_000), "not JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, problem := readResult(objSchema, tc.text)
			if raw != nil || problem == "" || !strings.Contains(problem, tc.wantContain) {
				t.Fatalf("raw=%s problem=%q, want substring %q", raw, problem, tc.wantContain)
			}
		})
	}
}
