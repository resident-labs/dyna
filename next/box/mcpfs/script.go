package mcpfs

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
)

//go:embed tool.sh
var toolBody string

func quote(word string) string { return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'" }

// Keep arguments as individual shell words. Neither remote names nor schema
// strings are ever evaluated, used as shell identifiers or used as formats.
func command(words []string) string {
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = quote(word)
	}
	return strings.Join(quoted, " ")
}

const scriptLimit = 64 << 10

func toolScript(driver, server, binding string, tool Tool) []byte {
	header, table, empty := toolOptions(tool)
	var script bytes.Buffer
	script.WriteString("#!/bin/bash\n")
	for line := range strings.SplitSeq(strings.TrimSuffix(header, "\n"), "\n") {
		// Even a newline in a description must start a fresh comment. Strip
		// terminal controls and NULs before Bash ever reads the file.
		line = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, line)
		fmt.Fprintf(&script, "# %s\n", line)
	}
	if binding != "" {
		fmt.Fprintf(&script, "\ncommand=(%s invoke --server %s --tool %s --binding %s)\nempty_ok=%s\n", driver, quote(server), quote(tool.Name), quote(binding), empty)
	} else {
		fmt.Fprintf(&script, "\ncommand=(%s invoke --server %s --tool %s)\nempty_ok=%s\n", driver, quote(server), quote(tool.Name), empty)
	}
	fmt.Fprintf(&script, "field_type() {\n    case \"$1\" in\n%s    esac\n}\n", table)
	script.WriteString(toolBody)
	return script.Bytes()
}

// These hints are only for CLI conversion. MCP still validates the complete
// schema. Leave ambiguous references and conditional schemas to JSON input.
type field struct {
	Type        json.RawMessage   `json:"type"`
	Enum        []json.RawMessage `json:"enum"`
	Const       json.RawMessage   `json:"const"`
	Description string            `json:"description"`
	Default     json.RawMessage   `json:"default"`
	Examples    json.RawMessage   `json:"examples"`
	Ref         string            `json:"$ref"`
	AnyOf       []field           `json:"anyOf"`
	OneOf       []field           `json:"oneOf"`
	AllOf       []field           `json:"allOf"`
	If          json.RawMessage   `json:"if"`
}

func (f field) hint() string {
	var types []string
	switch {
	case len(f.Type) > 0:
		if f.Type[0] == '"' {
			var kind string
			if json.Unmarshal(f.Type, &kind) != nil {
				return "json-only"
			}
			types = []string{kind}
		} else if json.Unmarshal(f.Type, &types) != nil {
			return "json-only"
		}
	case len(f.AnyOf)+len(f.OneOf) > 0:
		for _, choice := range append(f.AnyOf, f.OneOf...) {
			types = append(types, strings.Split(choice.hint(), "|")...)
		}
	case f.Ref != "" || f.If != nil || f.AllOf != nil:
		return "json-only"
	case len(f.Enum) > 0:
		for _, v := range f.Enum {
			types = append(types, jsonType(v))
		}
	case f.Const != nil:
		return jsonType(f.Const)
	default:
		return "auto"
	}
	for _, kind := range types {
		switch kind {
		case "number", "integer", "string", "object", "array", "boolean", "null":
		default:
			return "json-only"
		}
	}
	if len(types) == 0 {
		return "json-only"
	}
	slices.Sort(types)
	return strings.Join(slices.Compact(types), "|")
}

func toolOptions(tool Tool) (header, table, empty string) {
	const short = "Pass one JSON object as an argument or on stdin. Use --pretty to indent JSON output.\nDetailed help unavailable for this schema."
	const noFlags = "        *) hint=json-only ;;\n"
	var schema struct {
		Type          string                     `json:"type"`
		Properties    map[string]field           `json:"properties"`
		Required      []string                   `json:"required"`
		Additional    json.RawMessage            `json:"additionalProperties"`
		Patterns      map[string]json.RawMessage `json:"patternProperties"`
		Ref           string                     `json:"$ref"`
		OneOf         json.RawMessage            `json:"oneOf"`
		AnyOf         json.RawMessage            `json:"anyOf"`
		AllOf         json.RawMessage            `json:"allOf"`
		If            json.RawMessage            `json:"if"`
		MinProperties int                        `json:"minProperties"`
	}
	input := tool.InputSchema
	if len(input) == 0 {
		input = json.RawMessage(`{"type":"object"}`)
	}
	if len(input) > scriptLimit || json.Unmarshal(input, &schema) != nil {
		return short, noFlags, "no"
	}
	fallback := "auto"
	composed := schema.Ref != "" || schema.OneOf != nil || schema.AnyOf != nil || schema.AllOf != nil || schema.If != nil || len(schema.Patterns) > 0
	switch {
	case composed:
		fallback = "json-only"
	case string(schema.Additional) == "false":
		fallback = "forbidden"
	case len(schema.Additional) > 0 && schema.Additional[0] == '{':
		var extra field
		if json.Unmarshal(schema.Additional, &extra) != nil {
			return short, noFlags, "no"
		}
		fallback = extra.hint()
	}
	empty = "no"
	if !composed && schema.Type == "object" && len(schema.Properties)+len(schema.Required) == 0 && schema.MinProperties == 0 && (schema.Additional == nil || string(schema.Additional) == "true" || string(schema.Additional) == "false") {
		empty = "yes"
	}
	var h, t strings.Builder
	detailed := len(tool.Name)+len(tool.Description)+len(input)+len(tool.OutputSchema) <= scriptLimit
	if detailed {
		fmt.Fprintf(&h, "NAME\n  %s\n\nDESCRIPTION\n  %s\n\n", tool.Name, tool.Description)
		fmt.Fprintf(&h, `USAGE
  %s [--pretty] [--name VALUE | --name=VALUE ...]
  Pass one JSON object as an argument or pipe it on stdin instead.
  --help  Show this page.
  --pretty[=true|false]  Indent JSON output.
  --  Pass remaining flags to the tool, including --help and --pretty.
`, component(tool.Name))
		if empty == "yes" {
			h.WriteString("  No declared parameters. Empty input sends {}.\n")
		}
		h.WriteString("\nINPUT SCHEMA\n")
	}
	for _, name := range slices.Sorted(maps.Keys(schema.Properties)) {
		f := schema.Properties[name]
		hint := f.hint()
		if hint == "auto" && composed || name == "" || strings.ContainsAny(name, "=\x00") {
			hint = "json-only"
		}
		if hint != fallback && !strings.ContainsRune(name, 0) {
			fmt.Fprintf(&t, "        %s) hint=%s ;;\n", quote(name), quote(hint))
		}
		if !detailed {
			continue
		}
		if hint == "json-only" {
			fmt.Fprintf(&h, "  %q (JSON object only)", name)
		} else {
			fmt.Fprintf(&h, "  --%s %s", name, hint)
		}
		if slices.Contains(schema.Required, name) {
			h.WriteString(" (required)")
		}
		if f.Description != "" {
			fmt.Fprintf(&h, "  %s", f.Description)
		}
		if f.Enum != nil {
			data, _ := json.Marshal(f.Enum)
			fmt.Fprintf(&h, "  enum: %s", data)
		}
		if f.Default != nil {
			fmt.Fprintf(&h, "  default: %s", f.Default)
		}
		if f.Examples != nil {
			fmt.Fprintf(&h, "  examples: %s", f.Examples)
		}
		h.WriteByte('\n')
	}
	fmt.Fprintf(&t, "        *) hint=%s ;;\n", quote(fallback))
	if t.Len() > scriptLimit {
		return short, noFlags, empty
	}
	if !detailed {
		return short, t.String(), empty
	}
	fmt.Fprintf(&h, "  %s\n", input)
	if len(tool.OutputSchema) > 0 {
		fmt.Fprintf(&h, "\nOUTPUT SCHEMA\n  %s\n", tool.OutputSchema)
	}
	if h.Len()+2*strings.Count(h.String(), "\n") > scriptLimit {
		return short, t.String(), empty
	}
	return h.String(), t.String(), empty
}
