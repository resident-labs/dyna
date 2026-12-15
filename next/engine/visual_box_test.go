//go:build linux

package engine

import (
	"encoding/json"
	"strings"
	"testing"
)

// The CLI resolves both absolute and checkout-relative paths from Bash.
func TestVisualCheckInARealBox(t *testing.T) {
	c := newRealCrew(t, map[string]string{"README.md": "repository\n"})
	c.git(c.cache, "fetch", c.origin, "+refs/heads/*:refs/heads/*")
	world := newAddonWorld(c)
	write := func(path string) crewTool {
		input, _ := json.Marshal(map[string]string{"path": path, "content": `<!doctype html><html lang="en"><title>Plan</title><body><h1>Plan</h1></body></html>`})
		return crewTool{"write", string(input)}
	}
	check := func(file string) crewTool {
		return crewTool{"bash", toolInput("command", "dyna visual check "+file)}
	}
	c.upstream.mu.Lock()
	c.upstream.tools["task-visual"] = []crewTool{
		write("/box/work/same-message/plan.html"), check("/box/work/same-message/plan.html"),
		write("relative/plan.html"), check("relative/plan.html"),
	}
	c.upstream.mu.Unlock()
	world.boxOf(c.root)
	world.ask(c.root, "task-visual")
	_, messages := c.upstream.lastBody("task-visual")
	if strings.Contains(messages, "no such file") || strings.Contains(messages, "Validation failed") || strings.Count(messages, "renders") != 2 {
		t.Fatalf("the checks did not read their files:\n%s", messages)
	}
}
