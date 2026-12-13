package harness

import "testing"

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
