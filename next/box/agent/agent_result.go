package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/resident-labs/dyna/contract"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The result of an agent with a schema: the StructuredOutput tool, its validation, and the reading of a closing message that
// carries the result instead. Workflow agents and crew workers share it.

const (
	pigResultTool = "StructuredOutput"
	acpResultTool = "dyna.structured_output"
	// schemaAttempts is how many turns an agent with a schema gets if it stops without a result.
	schemaAttempts = 3
	// stepResultBytes bounds what one result stores. The rest of a long output belongs in a file in the tree.
	stepResultBytes = 1 << 20
)

// schemaInstructions tells an agent with a schema how to return its result. The schema goes in the prompt because providers
// don't support arbitrary JSON Schemas as tool parameters.
func schemaInstructions(schema json.RawMessage) string {
	return `Return your answer by calling StructuredOutput once, with the result matching the schema below: the script reads only that call, not a text response or a post. If the result does not validate, the tool error says why; call it again with a corrected one. A successful call ends the turn.

Result schema:
` + string(schema) + "\n"
}

// resultTurns is what the turns of one agent call came to.
type resultTurns struct {
	ended   contract.TurnEnded // the last turn's
	usage   contract.Usage     // every turn's, on the last turn's model
	value   json.RawMessage    // the validated result: the StructuredOutput call, or a closing message that held it
	rawText string             // the latest assistant text, even an incomplete one
	problem string             // why no result was accepted
	err     error
}

// runForResult runs the agent's turn, and with a schema further turns until one gives a result that validates, up to
// schemaAttempts in all; each further turn tells the agent why its result was not accepted. It stops when ctx ends.
func runForResult(ctx context.Context, schema *jsonschema.Schema, prompt, tool string, start func(text string) (contract.TurnEnded, error)) (out resultTurns) {
	input := prompt
	for turns := 1; ; turns++ {
		out.ended, out.err = start(input)
		ended := out.ended
		out.usage.InputTokens, out.usage.OutputTokens, out.usage.CacheReadTokens, out.usage.CacheWriteTokens = out.usage.InputTokens+ended.Usage.InputTokens, out.usage.OutputTokens+ended.Usage.OutputTokens, out.usage.CacheReadTokens+ended.Usage.CacheReadTokens, out.usage.CacheWriteTokens+ended.Usage.CacheWriteTokens
		out.usage.Model = ended.Usage.Model
		out.rawText = cmp.Or(ended.LastText, out.rawText)
		if ended.ToolResult != nil {
			out.value = ended.ToolResult
		}
		tooLarge := ended.Outcome == contract.TurnFailed && ended.Cause == contract.CauseOutputLimit
		if schema == nil || out.value != nil || out.err != nil || context.Cause(ctx) != nil || (ended.Outcome != contract.TurnCompleted && ended.Outcome != contract.TurnFailed) {
			return out
		}
		out.problem = "the worker ended without a " + tool + " call or a closing message"
		// Don't read the combined Final or truncated text. A steer can follow a complete reply, so check those replies
		// even when the last model request failed or hit its output limit.
		for i, text := range slices.Backward(ended.ClosingTexts) {
			data, mismatch := readResult(schema, text)
			if mismatch == "" {
				out.value = data
				break
			}
			if i == len(ended.ClosingTexts)-1 {
				out.problem = mismatch
			}
		}
		if tooLarge {
			out.problem = "the reply reached the output limit before it ended"
		}
		if out.value != nil || (ended.Outcome == contract.TurnFailed && !tooLarge) || turns >= schemaAttempts {
			return out
		}
		input = "Your result was not accepted: " + out.problem + ".\n\n"
		if tooLarge {
			input += "The result is too large to return directly. Write it to a file in your working folder and return its path with " + tool + ", in the shape the schema allows."
		} else {
			input += "Call " + tool + " with a result matching the schema."
		}
	}
}

func structuredOutput(schema *jsonschema.Schema) *extension.ToolDefinition {
	// Providers don't accept the full JSON Schema dialect that workflow scripts can use,
	// so keep the wrapper minimal while hinting a single top-level type when present.
	// Avoid bare {"type":"object"} here: Antigravity's schema cleaner injects a synthetic
	// required "reason" property into property-less object schemas and strips "reason" back
	// out of tool arguments, which corrupts schemas that declare a real "reason" field.
	resultType := `{}`
	if schema.Types != nil {
		if types := schema.Types.ToStrings(); len(types) == 1 {
			switch types[0] {
			case "object":
				resultType = `{"description":"JSON object matching the result schema."}`
			case "string", "number", "integer", "boolean":
				resultType = `{"type":"` + types[0] + `"}`
			case "array":
				resultType = `{"type":"array","items":{}}`
			}
		}
	}
	return &extension.ToolDefinition{
		Name:        pigResultTool,
		Exposure:    extension.ToolExposureModelOnly, // a nested call can't end the worker's turn
		Description: "Return your final answer in result, matching the workflow step's schema. A valid call ends the step; if the call reports a validation error, fix it and call again.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"result":` + resultType + `},"required":["result"],"additionalProperties":false}`),
		// Unwrap a string-encoded JSON result before PiG validates against Parameters.
		PrepareArguments: func(raw json.RawMessage) (json.RawMessage, error) {
			var obj map[string]json.RawMessage
			if json.Unmarshal(raw, &obj) != nil {
				return raw, nil
			}
			res, ok := obj["result"]
			if !ok {
				return raw, nil
			}
			var encoded string
			if json.Unmarshal(res, &encoded) != nil {
				return raw, nil
			}
			if _, err := validateResult(schema, res); err == nil {
				return raw, nil
			}
			decoded, err := validateResult(schema, []byte(encoded))
			if err != nil {
				return raw, nil
			}
			obj["result"] = decoded
			out, err := json.Marshal(obj)
			if err != nil {
				return raw, nil
			}
			return out, nil
		},
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Result json.RawMessage `json:"result"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, err
			}
			if input.Result == nil {
				return extension.AgentToolResult{}, errors.New("put your answer in the result argument")
			}
			data, err := validateResult(schema, input.Result)
			if err != nil {
				var encoded string
				if json.Unmarshal(input.Result, &encoded) == nil {
					if decoded, err2 := validateResult(schema, []byte(encoded)); err2 == nil {
						data, err = decoded, nil
					}
				}
			}
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			return extension.AgentToolResult{
				Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Accepted."}},
				Details: data,
			}, nil
		},
	}
}

func validateResult(schema *jsonschema.Schema, raw []byte) (json.RawMessage, error) {
	if len(raw) > stepResultBytes {
		return nil, fmt.Errorf("the result is %d bytes, over the limit of %d; write it to a file and return its path in the shape the schema allows", len(raw), stepResultBytes)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("it is not JSON: %w", err)
	}
	if err := schema.Validate(value); err != nil {
		return nil, err
	}
	data, err := json.Marshal(value)
	if len(data) > stepResultBytes {
		return nil, fmt.Errorf("the encoded result is %d bytes, over the limit of %d; write it to a file and return its path in the shape the schema allows", len(data), stepResultBytes)
	}
	return data, err
}

// readResult reads a schema step's final text as its result: first the whole text,
// then the last fenced block, then the last balanced top-level JSON object or array.
// What is wrong comes back as the problem to tell the worker.
func readResult(schema *jsonschema.Schema, text string) (json.RawMessage, string) {
	text = strings.TrimSpace(text)
	raw := []byte(text)
	value, err := validateResult(schema, raw)
	if err == nil {
		return value, ""
	}
	problem := err
	block, hasBlock := lastFencedBlock(text)
	if hasBlock {
		if value, err := validateResult(schema, []byte(block)); err == nil {
			return value, ""
		} else {
			problem = err
		}
	}
	if candidate, ok := lastJSONContainer(raw); ok && len(candidate) != len(raw) && (!hasBlock || string(candidate) != block) {
		if value, err := validateResult(schema, candidate); err == nil {
			return value, ""
		} else {
			problem = err
		}
	}
	return nil, problem.Error()
}

// lastFencedBlock returns the trimmed body of the last closed backtick-fenced block in text.
func lastFencedBlock(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	var last string
	var found bool
	fenceLen := 0
	startLine := 0
	for i, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimLeft(line, " \t")
		ticks := 0
		for ticks < len(trimmed) && trimmed[ticks] == '`' {
			ticks++
		}
		if fenceLen == 0 {
			if ticks >= 3 && !strings.ContainsRune(trimmed[ticks:], '`') {
				fenceLen = ticks
				startLine = i + 1
			}
			continue
		}
		if ticks >= fenceLen && strings.TrimSpace(trimmed[ticks:]) == "" {
			last = strings.TrimSpace(strings.Join(lines[startLine:i], "\n"))
			found = true
			fenceLen = 0
		}
	}
	return last, found
}

// lastJSONContainer scans from the end for the last balanced top-level JSON object or array in raw.
// Work is bounded linearly so adversarial input (unmatched quotes or nested non-JSON brackets)
// cannot go quadratic in the shared box agent process.
func lastJSONContainer(raw []byte) ([]byte, bool) {
	firstOpen := bytes.IndexAny(raw, "{[")
	if firstOpen < 0 {
		return nil, false
	}
	totalOpens := bytes.Count(raw[firstOpen:], []byte{'{'}) + bytes.Count(raw[firstOpen:], []byte{'['})
	budget := min(max(len(raw)*4, 4096), 8<<20)
	var stack []byte
	for end := len(raw) - 1; end > firstOpen && budget > 0; end-- {
		if raw[end] != '}' && raw[end] != ']' {
			continue
		}
		stack = stack[:0]
		inString := false
		start := -1
	scan:
		for i := end; i >= firstOpen; i-- {
			budget--
			if budget <= 0 {
				break scan
			}
			c := raw[i]
			if c == '"' {
				slashes := 0
				for j := i - 1; j >= firstOpen && raw[j] == '\\'; j-- {
					slashes++
				}
				if slashes%2 == 0 {
					inString = !inString
				}
				i -= slashes
				budget -= slashes
				continue
			}
			if inString {
				continue
			}
			switch c {
			case '}':
				stack = append(stack, '{')
				if len(stack) > totalOpens {
					break scan
				}
			case ']':
				stack = append(stack, '[')
				if len(stack) > totalOpens {
					break scan
				}
			case '{', '[':
				if len(stack) == 0 || stack[len(stack)-1] != c {
					break scan
				}
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					start = i
					break scan
				}
			}
		}
		if start >= 0 {
			candidate := raw[start : end+1]
			budget -= len(candidate)
			if json.Valid(candidate) {
				return candidate, true
			}
		}
	}
	return nil, false
}

func compileSchema(raw json.RawMessage) (*jsonschema.Schema, error) {
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("schema.json", document); err != nil {
		return nil, err
	}
	return compiler.Compile("schema.json")
}
