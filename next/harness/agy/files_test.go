package agy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestPromptFilesBelongToTheComputeTurn(t *testing.T) {
	dir := t.TempDir()
	project, image, missing := filepath.Join(dir, "AGENTS.md"), filepath.Join(dir, "a.png"), filepath.Join(dir, "missing.txt")
	for _, path := range []string{project, image, missing} {
		if err := os.WriteFile(path, []byte("wrong-machine"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	h, r, _ := open(t, nil, func(c *Config) {
		c.ProjectFiles = []string{project}
		c.ReadFiles = func(_ context.Context, turn contract.TurnID, paths []string) (map[string][]byte, error) {
			if turn != "t" || !slices.Equal(paths, []string{project, image, missing}) {
				t.Fatalf("read %q %v", turn, paths)
			}
			return map[string][]byte{project: []byte("compute rules"), image: []byte("png")}, nil
		}
	})
	in := input(1, "say yes")
	in.Files = []contract.TurnFile{{Path: image}, {Path: missing}}
	start(t, h, "t", in)
	raw := string(r.calls(t, "session/prompt")[0].Params)
	if !strings.Contains(raw, "compute rules") || !strings.Contains(raw, `"data":"cG5n"`) || strings.Contains(raw, "wrong-machine") || strings.Contains(raw, "missing.txt") {
		t.Fatalf("prompt = %s", raw)
	}
}

func TestNoPromptWhenComputeReadFails(t *testing.T) {
	for _, reason := range []string{"disconnected", "missing reader", "abort"} {
		t.Run(reason, func(t *testing.T) {
			reading := make(chan struct{})
			h, r, _ := open(t, nil, func(c *Config) {
				c.ProjectFiles = []string{"/box/work/AGENTS.md"}
				if reason != "missing reader" {
					c.ReadFiles = func(ctx context.Context, _ contract.TurnID, _ []string) (map[string][]byte, error) {
						close(reading)
						if reason == "abort" {
							<-ctx.Done()
							return map[string][]byte{"/box/work/AGENTS.md": []byte("stale")}, nil
						}
						return nil, errors.New("disconnected")
					}
				}
			})
			aborted := make(chan error, 1)
			if reason == "abort" {
				go func() { <-reading; aborted <- h.Abort(t.Context()) }()
			}
			res, err := h.Start(t.Context(), "t", []contract.TurnInput{input(1, "say yes")}, func() { t.Error("prompt started") })
			if reason == "abort" {
				if err := <-aborted; err != nil {
					t.Fatal(err)
				}
				if err != nil || res.Outcome != contract.TurnStopped {
					t.Fatal(res, err)
				}
			} else if err == nil {
				t.Fatal("missing compute ignored")
			}
			if len(r.calls(t, "session/prompt")) != 0 {
				t.Fatal("prompt sent")
			}
		})
	}
}

func TestNativeBudgetAppliesAcrossInputsBeforeComputeRead(t *testing.T) {
	first := input(1, "say one")
	first.Files = []contract.TurnFile{{Path: "a.pdf", Bytes: 20 << 20}, {Path: "b.pdf", Bytes: 20 << 20}}
	second := input(2, "say two")
	second.Files = []contract.TurnFile{{Path: "c.pdf", Bytes: 20 << 20}, {Path: "d.png", Bytes: 10 << 20}}
	reads := 0
	h, r, _ := open(t, nil, func(c *Config) {
		c.ReadFiles = func(_ context.Context, _ contract.TurnID, paths []string) (map[string][]byte, error) {
			reads++
			if !slices.Equal(paths, []string{"a.pdf", "b.pdf", "d.png"}) {
				t.Fatalf("fetched %v", paths)
			}
			return map[string][]byte{"a.pdf": []byte("a"), "b.pdf": []byte("b"), "d.png": []byte("d")}, nil
		}
	})
	start(t, h, "t", first, second)
	// The two PDFs and the first image fill the budget exactly. Another
	// image, unlike another PDF, must fail the prompt before any read.
	second.Files = append(second.Files, contract.TurnFile{Path: "e.png", Bytes: 1})
	_, err := h.Start(t.Context(), "t2", []contract.TurnInput{first, second}, func() {})
	if err == nil || !strings.Contains(err.Error(), "e.png") || reads != 1 || len(r.prompts(t)) != 1 {
		t.Fatalf("err=%v reads=%d prompts=%d", err, reads, len(r.prompts(t)))
	}
}
