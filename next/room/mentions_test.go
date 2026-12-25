package room

import (
	"slices"
	"testing"
)

func TestMentionNames(t *testing.T) {
	for text, want := range map[string][]string{
		"Hey @reviewer! Please review.":       {"reviewer"},
		"line one\n@review-lead done":         {"review-lead"},
		"cc (@parent), then @root: and @root": {"parent", "root:", "root"},
		"ping @ses_01M9":                      {"ses_01M9"},
		"@v1.2. shipped":                      {"v1.2."},
		"plain text":                          nil,
		"user@example.com":                    nil,
		"https://user@example.com/repo":       nil,
		`escaped \@reviewer`:                  nil,
		"inline `@reviewer` code, @lead":      {"lead"},
		"``a ` @reviewer`` @lead":             {"lead"},
		"```\n@reviewer\n```\n@lead":          {"lead"},
		"> @reviewer said so\n@lead":          {"lead"},
		"a\n  > @reviewer":                    nil,
		"2 > 1, @lead":                        {"lead"},
		"install @types/node":                 nil,
		"just @ alone, double @@reviewer":     nil,
		"punctuation @. and @-":               nil,
		"weird @foo@bar":                      nil,
	} {
		if got := MentionNames(text); !slices.Equal(got, want) {
			t.Errorf("MentionNames(%q) = %q, want %q", text, got, want)
		}
	}
}
