package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/engine/store"
)

type stageLog struct {
	log    bytes.Buffer
	change func(string)
}

func (l *stageLog) Write(b []byte) (int, error) {
	l.change(string(b))
	return l.log.Write(b)
}

func TestStageStopsOnSameRouteReuse(t *testing.T) {
	// Change the registration at the logged boundary, not on a timer. Let
	// the real 30-second retry delay elapse on synctest's virtual clock.
	for _, at := range []string{"ready-host snapshot", "retrying"} {
		t.Run(at, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			attempts := filepath.Join(dir, "attempts")
			t.Setenv("ATTEMPTS", attempts)
			if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nif [ \"$1\" = -M ]; then echo master >>\"$ATTEMPTS\"; fi\nexit 1\n"), 0700); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				s, err := store.Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				h := box.Host{Name: "stage", SSH: "u@stage", State: box.HostReady}
				if err := s.AddHost(t.Context(), h); err != nil {
					t.Fatal(err)
				}
				cmd := stageBinaryCommand()
				cmd.SetArgs([]string{"--data", dir, "--host-data", dir, "--runtime", dir, "--report-dir", dir})
				log := &stageLog{change: func(line string) {
					if strings.Contains(line, at) {
						if err := s.RemoveHost(t.Context(), h.Name); err != nil {
							t.Error(err)
						}
						if err := s.AddHost(t.Context(), h); err != nil {
							t.Error(err)
						}
					}
				}}
				cmd.SetOut(log)
				cmd.SetErr(log)
				ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
				defer cancel()
				if err := cmd.ExecuteContext(ctx); err != nil || !strings.Contains(log.log.String(), "skipped:") {
					t.Fatalf("%s: %v", log.log.String(), err)
				}
				want := ""
				if at == "retrying" {
					want = "master\n"
				}
				if got, err := os.ReadFile(attempts); err != nil && !os.IsNotExist(err) || string(got) != want {
					t.Fatalf("masters %q, want %q: %v", got, want, err)
				}
			})
		})
	}
}
