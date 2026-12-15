package mcpfs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Invocation is CLI input, never authority. The engine must authorize the
// server and tool against the caller's current scope, even for mounted scripts.
type Invocation struct {
	Server, Tool, Binding string
	Pretty                bool
	Arguments             json.RawMessage
}

const maxInput = 8 << 20

// ParseInvoke parses argv after `dyna mcp invoke`. Drivers should report
// usage errors on stderr with status 2 and pass Arguments unchanged to MCP.
func ParseInvoke(args []string, stdin io.Reader) (Invocation, error) {
	if len(args) < 4 || args[0] != "--server" || args[1] == "" || args[2] != "--tool" || args[3] == "" {
		return Invocation{}, errors.New("expected --server SERVER --tool TOOL")
	}
	call := Invocation{Server: args[1], Tool: args[3]}
	args = args[4:]
	if len(args) >= 2 && args[0] == "--binding" {
		if args[1] == "" {
			return Invocation{}, errors.New("expected non-empty --binding value")
		}
		call.Binding = args[1]
		args = args[2:]
	}
	if len(args) > 0 && args[0] == "--pretty" {
		call.Pretty = true
		args = args[1:]
	}
	var err error
	switch {
	case len(args) == 0:
		call.Arguments = json.RawMessage(`{}`)
	case args[0] == "--fields":
		call.Arguments, err = namedInput(args[1:])
	case len(args) != 1:
		err = errors.New("expected one JSON object or - for stdin")
	case args[0] == "-" || args[0] == "--stdin-or-empty":
		call.Arguments, err = io.ReadAll(io.LimitReader(stdin, maxInput+1))
		if err == nil && len(call.Arguments) == 0 && args[0] == "--stdin-or-empty" {
			call.Arguments = json.RawMessage(`{}`)
		}
	default:
		call.Arguments = json.RawMessage(args[0])
	}
	if err != nil {
		return Invocation{}, err
	}
	if len(call.Arguments) > maxInput {
		return Invocation{}, errors.New("tool arguments exceed 8 MiB")
	}
	if len(args) == 1 {
		data := bytes.TrimSpace(call.Arguments)
		if len(data) == 0 || data[0] != '{' || !utf8.Valid(data) || !json.Valid(call.Arguments) {
			return Invocation{}, errors.New("expected a JSON object (use {} for a call with no arguments)")
		}
	}
	return call, nil
}

func namedInput(fields []string) ([]byte, error) {
	if len(fields) == 0 || len(fields)%3 != 0 {
		return nil, errors.New("expected --fields NAME TYPE VALUE triples")
	}
	obj := make(map[string]json.RawMessage, len(fields)/3)
	for len(fields) > 0 {
		name, hint, value := fields[0], fields[1], fields[2]
		fields = fields[3:]
		if name == "" || !utf8.ValidString(name) || !utf8.ValidString(value) {
			return nil, errors.New("expected UTF-8 option name and value")
		}
		if _, ok := obj[name]; ok {
			return nil, fmt.Errorf("duplicate option --%s", name)
		}
		if hint == "forbidden" {
			return nil, fmt.Errorf("unknown option --%s", name)
		}
		kinds := "|" + hint + "|"
		raw := bytes.Trim([]byte(value), " \t\r\n")
		if hint != "string" && json.Valid(raw) {
			kind := jsonType(raw)
			if hint == "auto" || strings.Contains(kinds, "|"+kind+"|") || kind == "integer" && strings.Contains(kinds, "|number|") {
				obj[name] = raw
				continue
			}
		}
		if hint == "auto" || strings.Contains(kinds, "|string|") {
			obj[name], _ = json.Marshal(value)
		} else {
			return nil, fmt.Errorf("--%s expects a JSON value of type %s", name, strings.ReplaceAll(hint, "|", " or "))
		}
	}
	return json.Marshal(obj)
}

// Classify valid JSON without round-tripping integers through float64.
func jsonType(raw []byte) string {
	switch raw[0] {
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	case '"':
		return "string"
	case '{':
		return "object"
	case '[':
		return "array"
	}
	// An exponent or decimal point need not make a number fractional.
	n := string(raw)
	exp := 0
	if i := strings.IndexAny(n, "eE"); i >= 0 {
		exp, _ = strconv.Atoi(n[i+1:])
		n = n[:i]
	}
	whole, frac, _ := strings.Cut(n, ".")
	digits := strings.TrimRight(strings.TrimPrefix(whole, "-")+frac, "0")
	if digits == "" || len(digits)-len(strings.TrimPrefix(whole, "-")) <= exp {
		return "integer"
	}
	return "number"
}
