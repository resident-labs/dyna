package harness

import (
	"bytes"
	"encoding/json/jsontext"
	"regexp"
	"strings"
)

const masked = "[masked]"

// shapes are tokens that are secret wherever they appear.
var shapes = regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}|\bgithub_pat_[A-Za-z0-9_]{20,}|\bsk-[A-Za-z0-9_-]{20,}|\bxox[bp]-[A-Za-z0-9-]{10,}|\b(?:AKIA|ASIA)[0-9A-Z]{16}\b|\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)

const secretSuffix = `(?:token|secret|password|passwd|_key|\bkey)`

var secretName = regexp.MustCompile(`(?i)` + secretSuffix + `$`)

// assignments are `NAME=value` or `"name": "value"` where the name ends in a secret word.
var assignments = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*` + secretSuffix + `["']?\s*[=:]\s*)("[^"\n]*"|'[^'\n]*'|[^\s"',;]+)`)

// credential is a run of at least 12 token characters.
var credential = regexp.MustCompile(`^[A-Za-z0-9_\-+/=.~]{12,}$`)

// identifier is a bare name with no digit, such as `some_long_name`: code, not a credential.
var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z_.]*$`)

// Mask hides secrets in command output. The pattern list is fixed. An assignment is masked only when its value
// looks like a credential, so `key: &T` and `let key = (x, y)` stay as written.
func Mask(text string) string {
	return assignments.ReplaceAllStringFunc(shapes.ReplaceAllString(text, masked), func(match string) string {
		parts := assignments.FindStringSubmatch(match)
		name, value := parts[1], parts[2]
		quoted := value[0] == '"' || value[0] == '\''
		if quoted {
			value = value[1 : len(value)-1]
		}
		if !credential.MatchString(value) || (!quoted && identifier.MatchString(value)) {
			return match
		}
		return name + masked
	})
}

// MaskPreview returns Mask(text) clipped to limit bytes and whether it was clipped.
// Finish the line containing the cut: shapes and assignment values never cross LF.
// An assignment's whitespace may span lines, but Mask preserves that prefix verbatim.
func MaskPreview(text string, limit int) (string, bool) {
	end := len(text)
	if limit < end {
		if lf := strings.IndexByte(text[limit:], '\n'); lf >= 0 {
			end = limit + lf + 1
		}
	}
	shown := Mask(text[:end])
	if end < len(text) && len(shown) <= limit {
		// A replacement shortened the prefix. Read on for the preview and its overflow bit.
		shown = Mask(text)
	}
	if len(shown) <= limit {
		return shown, false
	}
	return strings.ToValidUTF8(shown[:limit], ""), true
}

// MaskJSON masks one JSON value for display. Walk tokens rather than decoding into a map so numbers,
// member order and duplicate names survive. A replacement is always a JSON string, never bare [masked].
func MaskJSON(data jsontext.Value) jsontext.Value {
	if len(data) == 0 {
		return data
	}
	dec := jsontext.NewDecoder(bytes.NewBuffer(data), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	var out bytes.Buffer
	enc := jsontext.NewEncoder(&out, jsontext.AllowDuplicateNames(true), jsontext.PreserveRawStrings(true), jsontext.AllowInvalidUTF8(true))
	secret := false
	for {
		parent, index := dec.StackIndex(dec.StackDepth())
		token, err := dec.ReadToken()
		if err != nil {
			break
		}
		// Even object indices are names. A name applies only to the very next token, never to children.
		nextSecret := false
		if token.Kind() == jsontext.KindString || secret && token.Kind() == jsontext.KindNumber {
			text := token.String()
			nextSecret = parent == jsontext.KindBeginObject && index%2 == 0 && secretName.MatchString(text)
			if secret && credential.MatchString(text) {
				token = jsontext.String(masked)
			} else if shown := Mask(text); shown != text {
				token = jsontext.String(shown)
			}
		}
		secret = nextSecret
		if err := enc.WriteToken(token); err != nil {
			break
		}
		if dec.StackDepth() == 0 {
			return bytes.TrimSpace(out.Bytes())
		}
	}
	// Never show unmasked input or a partial JSON value on a decoding or encoding error.
	return jsontext.Value(`"` + masked + `"`)
}
