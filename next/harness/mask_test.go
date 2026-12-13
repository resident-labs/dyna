package harness

import (
	"math/rand/v2"
	"strings"
	"testing"
)

func TestMask(t *testing.T) {
	unchanged := []string{
		"key: &EntityCapabilityKey<T>,",
		"let key = (pos.x, pos.y, pos.z);",
		"let token = Token::new();",
		"let password = String::new();",
		"fn get(&self, key: &str) -> Option<&V>",
		"{kind:\"day\",key:`day-${d}`}",
		"const key = items[0].id;",
		"const token: string = opts.token;",
		"key := fmt.Sprintf(\"%s/%s\", a, b)",
		"token = <redacted>",
		"password: $PASSWORD",
		"secret = some_long_identifier_name",
		"key: \"id\"",
		"(`{\"contract\": \"collect\", \"out\": \"output\", \"scope\": \"block\", \"key\": \"state\"}`): the key is a .",
		"'key' => 'state',",
		"\"key\" => \"a_long_array_key_name\",",
	}
	for _, in := range unchanged {
		if got := Mask(in); got != in {
			t.Errorf("Mask(%q) = %q, want unchanged", in, got)
		}
	}
	masks := map[string]string{
		"GITHUB_TOKEN=ghp_abcdefghijklmnopqrstuvwxyz0123":             "GITHUB_TOKEN=[masked]",
		"API_KEY=abcd1234efgh5678":                                    "API_KEY=[masked]",
		`"password": "s3cr3t-long-value"`:                             `"password": [masked]`,
		"export AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCY": "export AWS_SECRET_ACCESS_KEY=[masked]",
		"password: 'correct horse'":                                   "password: 'correct horse'",
		"x ghp_abcdefghijklmnopqrstuvwxyz0123 y":                      "x [masked] y",
	}
	for in, want := range masks {
		if got := Mask(in); got != want {
			t.Errorf("Mask(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMaskPreviewMatchesFullMask(t *testing.T) {
	check := func(text string, limit int) {
		t.Helper()
		want := Mask(text)
		more := len(want) > limit
		if more {
			want = strings.ToValidUTF8(want[:limit], "")
		}
		if got, clipped := MaskPreview(text, limit); got != want || clipped != more {
			t.Fatalf("limit %d on %q: got (%q, %t), want (%q, %t)", limit, text, got, clipped, want, more)
		}
	}
	shape := "sk-" + strings.Repeat("a", 32)
	value := strings.Repeat("a1", 20)
	for _, text := range []string{
		"", "no newline " + shape, "a\nb\n", "🌱 café\n☕", "a\xffb\xc0\x80c\nrest",
		"token=" + value + "\nrest", "key='" + value + "'\r\nrest",
		"\"password\"\n :\t\n\"" + value + "\"\nrest", "token='unterminated\nkey=" + value,
		shape + "\nshort", shape + "\n" + shape + "\nmore lines after replacements",
	} {
		for limit := 0; limit <= len(text)+1; limit++ {
			check(text, limit)
		}
	}
	// Vary both the byte boundary and which patterns meet across it.
	rng := rand.New(rand.NewPCG(1, 2))
	parts := []string{"token", "KEY", "secret", "passwd", "=", ": ", "'", `"`, value, shape, "\r\n", "\n", "\t", " ", "\xff", "☕", "work"}
	for range 1000 {
		var text strings.Builder
		for range rng.IntN(40) {
			text.WriteString(parts[rng.IntN(len(parts))])
		}
		check(text.String(), rng.IntN(text.Len()+1))
	}
}

func TestMaskJSON(t *testing.T) {
	const shape = "sk-" + "abcdefghijklmnopqrst"
	for _, tc := range []struct{ input, want string }{
		{`{"key":"abcdefghijkl"}`, `{"key":"[masked]"}`},
		{`{"k\u0065y":"abc\u0064efghijkl","API_KEY":"short","key":"state"}`, `{"k\u0065y":"[masked]","API_KEY":"short","key":"state"}`},
		{`{"token":123456789012,"count":9007199254740993,"ratio":9.800e+900}`, `{"token":"[masked]","count":9007199254740993,"ratio":9.800e+900}`},
		{`{"secret":{"id":"abcdefghijkl"},"key":["abcdefghijkl",null,true,{"PaSsWd":"abcdefghijkl"}]}`, `{"secret":{"id":"abcdefghijkl"},"key":["abcdefghijkl",null,true,{"PaSsWd":"[masked]"}]}`},
		{`["note: password=abcdefghij12","say \"hello\"\nnext",{"monkey":"abcdefghijkl"}]`, `["note: password=[masked]","say \"hello\"\nnext",{"monkey":"abcdefghijkl"}]`},
		{`"token=\"abcdefghijkl\""`, `"token=[masked]"`},
		{`{"` + shape + `":"text: ` + shape + `"}`, `{"[masked]":"text: [masked]"}`},
		{`null`, `null`},
		{``, ``},
		{`{"key":"abcdefghijkl"`, `"[masked]"`},
	} {
		if got := string(MaskJSON([]byte(tc.input))); got != tc.want {
			t.Errorf("MaskJSON(%s) = %s, want %s", tc.input, got, tc.want)
		}
	}
}
