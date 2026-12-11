package registry

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestEmbeddedCodex63Astra(t *testing.T) {
	var catalogs map[string][]struct {
		ID            string   `json:"id"`
		ContextLength int      `json:"context_length"`
		Input         []string `json:"supportedInputModalities"`
		Thinking      struct {
			Levels []string `json:"levels"`
		} `json:"thinking"`
	}
	if err := json.Unmarshal(embeddedModelsJSON, &catalogs); err != nil {
		t.Fatal(err)
	}
	for tier, want := range map[string]int{"codex-team": 1, "codex-plus": 1, "codex-pro": 1, "codex-free": 0} {
		count := 0
		for _, got := range catalogs[tier] {
			if got.ID != "gpt-6.3-astra" {
				continue
			}
			count++
			if got.ContextLength != 272000 || !slices.Contains(got.Input, "audio") || !slices.Contains(got.Thinking.Levels, "max") {
				t.Errorf("%s: unexpected metadata: %+v", tier, got)
			}
		}
		if count != want {
			t.Errorf("%s: gpt-6.3-astra appears %d times, want %d", tier, count, want)
		}
	}

	var client codexClientModelsPayload
	if err := json.Unmarshal(embeddedCodexClientModelsJSON, &client); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(client.Models, func(m map[string]any) bool { return m["slug"] == "gpt-6.3-astra" }) {
		t.Error("Codex client catalog lacks gpt-6.3-astra")
	}
}
