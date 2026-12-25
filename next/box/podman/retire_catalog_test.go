package podman

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRetireCatalog(t *testing.T) {
	for _, state := range []string{"in use", "unknown", "active", "inactive"} {
		t.Run(state, func(t *testing.T) {
			dir := t.TempDir()
			tree := filepath.Join(dir, "mcp/sockets/box/tree")
			if err := os.MkdirAll(tree, 0700); err != nil {
				t.Fatal(err)
			}
			for name, script := range map[string]string{
				"podman": `[ "$*" = "ps -q --filter volume=/run/dyna/mcpfs" ] || exit 1
case "$STATE" in 'in use') echo box;; unknown) exit 1;; esac`,
				"systemctl":   `case "$*" in *show*) echo "$STATE";; *stop*) echo stop >>actions;; esac`,
				"fusermount3": `echo unmount >>actions`,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "-c", retireCatalogScript, "test", dir)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "STATE=" + state}
			if out, err := cmd.CombinedOutput(); (err != nil) != (state == "unknown") {
				t.Fatalf("%v: %s", err, out)
			}
			actions, _ := os.ReadFile(filepath.Join(dir, "actions"))
			_, err := os.Stat(tree)
			if state == "in use" || state == "unknown" {
				if len(actions) > 0 || err != nil {
					t.Fatalf("touched live mount: %s %v", actions, err)
				}
			} else if !os.IsNotExist(err) || !strings.Contains(string(actions), "unmount") || strings.Contains(string(actions), "stop") != (state == "active") {
				t.Fatalf("cleanup: %s %v", actions, err)
			}
		})
	}
}
