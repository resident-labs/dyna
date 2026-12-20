package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

const skillFile = "---\nname: pdf-tools\ndescription: Read PDFs\n---\n\nBody.\n"

func TestParseRefusesWhatPiWouldNotLoad(t *testing.T) {
	meta, err := Parse([]byte("\xef\xbb\xbf---\r\nname: pdf-tools\r\ndescription: >\r\n  Read PDFs\r\n---\r\nBody\r\n"))
	if err != nil || meta.Name != "pdf-tools" || meta.Description != "Read PDFs" {
		t.Fatalf("%+v %v", meta, err)
	}
	for text, want := range map[string]string{
		"no frontmatter":                             "frontmatter",
		"---\nname: a\ndescription: b\n":             "frontmatter",
		"---\nname: a\n---\n":                        "description",
		"---\ndescription: b\n---\n":                 "skill name",
		"---\nname: Bad_Name\ndescription: b\n---\n": "skill name",
		"---\nname: a--b\ndescription: b\n---\n":     "skill name",
		"---\nname: [\n---\n":                        "frontmatter",
	} {
		if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", text, err)
		}
	}
}

func TestBuiltInSkillsStructureAndContracts(t *testing.T) {
	items := BuiltIn()
	if len(items) != 12 {
		t.Fatalf("expected 12 built-in skills, got %d", len(items))
	}
	if !IsBuiltIn("dyna-extend") || IsBuiltIn("other") {
		t.Fatal("IsBuiltIn")
	}

	rootOnly := map[string]bool{
		"dyna-admin":       true,
		"dyna-diagnose":    true,
		"dyna-local-proxy": true,
		"dyna-nodes":       true,
		"dyna-rules":       true,
		"dyna-services":    true,
	}
	deadFossils := []string{
		"op decide",
		"hostexec request_grant",
		"session set_size",
		"session compose_list",
		`action: "steer"`,
		`action: 'steer'`,
		"on: [service.failed]",
		"service send ({",
		"subscription add (",
		"discord export {",
		"workflow2",
		"events.md",
		"subscription fire",
		"subscription state",
	}
	contracts := map[string][]string{
		"dyna-admin": {
			"dyna room set", "--github-writes", "dyna room repo", "dyna room repo ci",
			"dyna room hosts", "dyna room limit", "dyna session set-account",
			"dyna account limit", "dyna account refresh", "dyna account activate",
			"dyna addon set", "dyna host set", "dyna profile set",
			"dyna op approve", "dyna op deny", "dyna op list", "dyna hostexec grant",
		},
		"dyna-ci": {
			"dyna-medium", "CARGO_INCREMENTAL=0", "RUSTC_WRAPPER", "DYNA_CI_POOL_UNTIL",
			"DYNA_CI_BASE", "Swatinem/rust-cache", "[profile.ci]",
			"gh run view --job JOB -R owner/repo --log", "pool-watch.py",
		},
		"dyna-diagnose": {
			"dyna session list --json", "dyna transcript SESSION", "dyna session set-profile",
			"dyna session replace-box", "--before-seq", "no_hello", "room-limit",
			"model_failed", "journalctl --user", "transcripts/<session>", "oldText", "isError",
		},
		"dyna-discord": {
			"dyna discord send", "--reply-to", "dyna discord policy", "dyna discord check",
			"dyna subscription add", "folder.md",
		},
		"dyna-extend": {
			"dyna skill save", "dyna skill set", "dyna package list", "dyna addon set package",
			"dyna mcp add", "--root-only", ".pi/skills", "pi_packages",
		},
		"dyna-images": {
			"DYNA_BASE", "dyna image save", "dyna session set-size", "dyna session compose-list",
			".dyna/compose/NAME.yaml", "service-only",
		},
		"dyna-local-proxy": {
			"dyna proxy env", "dyna proxy serve", "dyna proxy reset", "dyna proxy usage",
		},
		"dyna-nodes": {
			"create NAME SIZE", "destroy NAME", "dyna pool add", "--per-session", "--max",
			"--idle", "dyna host add", "--owner-only-admin", "--discard-boxes",
			"Podman 5", "user_allow_other", "--host-data", "#!/usr/bin/env bash",
		},
		"dyna-rules": {
			"AGENTS.md",
		},
		"dyna-services": {
			"dyna service set", "dyna service secret set", "dyna service update",
			"dyna service rollback", "dyna service logs", "dyna service send",
			"dyna subscription add", "service.failed", "DYNA_FEED_SOCKET",
		},
		"dyna-sessions": {
			"dyna pr open --head BRANCH --title", "CARGO_INCREMENTAL=0",
		},
		"dyna-workflows": {
			"dyna workflow run", "--continue RUN", "dyna workflow node RUN KEY",
			"dyna workflow send", "dyna workflow steer", "dyna workflow stop",
			"worktree: true", "inbox: true", "pipeline(inbox()", "--include-own", "`exec()`",
		},
	}

	dir := t.TempDir()
	if err := Install(dir, true); err != nil {
		t.Fatal(err)
	}

	totalDesc := 0
	for _, item := range items {
		if !item.BuiltIn {
			t.Errorf("%s: BuiltIn=false", item.Name)
		}
		data, err := os.ReadFile(filepath.Join(dir, item.Name, File))
		if err != nil {
			t.Fatalf("%s: %v", item.Name, err)
		}
		meta, err := Parse(data)
		if err != nil {
			t.Fatalf("%s: %v", item.Name, err)
		}
		if meta.Name != item.Name {
			t.Errorf("%s: frontmatter name %q does not match folder", item.Name, meta.Name)
		}
		wantRoot := rootOnly[item.Name]
		if item.RootOnly != wantRoot || (meta.Audience == "root") != wantRoot {
			t.Errorf("%s: rootOnly=%v audience=%q want=%v", item.Name, item.RootOnly, meta.Audience, wantRoot)
		}
		wantPrefix := "Use when "
		if wantRoot {
			wantPrefix = "Root only. Use when "
		}
		if !strings.HasPrefix(meta.Description, wantPrefix) {
			t.Errorf("%s: description %q must start with %q", item.Name, meta.Description, wantPrefix)
		}
		if len(meta.Description) >= 200 {
			t.Errorf("%s: description is %d chars (limit <200)", item.Name, len(meta.Description))
		}
		totalDesc += len(meta.Description)

		text := string(data)
		if lines := strings.Count(text, "\n"); lines > 95 {
			t.Errorf("%s: %d lines exceeds tight 95-line budget", item.Name, lines)
		}
		for _, dead := range deadFossils {
			if strings.Contains(text, dead) {
				t.Errorf("%s: contains dead v1 fossil %q", item.Name, dead)
			}
		}
		for _, want := range contracts[item.Name] {
			if !strings.Contains(text, want) {
				t.Errorf("%s: missing expected CLI/contract token %q", item.Name, want)
			}
		}
	}
	if totalDesc > 1800 {
		t.Errorf("combined descriptions take %d chars (limit 1800)", totalDesc)
	}

	folderDoc, err := builtIn.ReadFile("dyna-discord/folder.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, dead := range deadFossils {
		if strings.Contains(string(folderDoc), dead) {
			t.Errorf("dyna-discord/folder.md: contains dead v1 fossil %q", dead)
		}
	}
	if _, err := builtIn.ReadFile("dyna-workflows/events.md"); err == nil {
		t.Error("events.md is still built in")
	}
}

func TestAnArchiveCarriesAFolderAndStaysTheSame(t *testing.T) {
	dir := t.TempDir()
	for path, mode := range map[string]os.FileMode{File: 0o644, "scripts/run.sh": 0o755, ".git/config": 0o644} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path), []byte(skillFile), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	req, err := Request(dir, "", "room", false)
	if err != nil || req.Room != "room" {
		t.Fatalf("%+v %v", req.Room, err)
	}
	again, err := Request(dir, "", "room", false)
	if err != nil || string(again.Archive) != string(req.Archive) {
		t.Fatal("the same folder packed differently")
	}
	meta, err := Inspect(req.Archive)
	if err != nil || meta.Name != "pdf-tools" {
		t.Fatalf("%+v %v", meta, err)
	}
	out := t.TempDir()
	if err := Extract(req.Archive, out); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(out, "scripts", "run.sh"))
	if err != nil || info.Mode()&0o100 == 0 {
		t.Fatalf("%v %v", info, err)
	}
	for _, gone := range []string{".git", "link"} {
		if _, err := os.Lstat(filepath.Join(out, gone)); err == nil {
			t.Errorf("%s came along", gone)
		}
	}
}

func TestExtractStaysInItsFolder(t *testing.T) {
	archive := NewArchive()
	if err := archive.Add("../outside", 0o600, []byte("x")); err != nil {
		t.Fatal(err)
	}
	data, err := archive.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if err := Extract(data, t.TempDir()); err == nil {
		t.Fatal("a name left the folder")
	}
}

func TestRequestFromALinkOrAFile(t *testing.T) {
	req, err := Request("https://example.test/SKILL.md", "", "", true)
	if err != nil || req.URL == "" || req.Archive != nil || !req.Global {
		t.Fatalf("%+v %v", req, err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mine.md"), []byte(skillFile), 0o600); err != nil {
		t.Fatal(err)
	}
	req, err = Request("mine.md", dir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if meta, err := Inspect(req.Archive); err != nil || meta.Name != "pdf-tools" {
		t.Fatalf("%+v %v", meta, err)
	}
	if _, err := Request(t.TempDir(), "", "", false); err == nil || !strings.Contains(err.Error(), "has no SKILL.md") {
		t.Fatal(err)
	}
}

func TestRequestTakesHostAndPath(t *testing.T) {
	for in, want := range map[string][2]string{"omarchy:~/.claude/skills/hypruse": {"omarchy", "~/.claude/skills/hypruse"}, "ari-pc:/srv/s": {"ari-pc", "/srv/s"}} {
		req, err := Request(in, "", "", true)
		if err != nil || string(req.Host) != want[0] || req.Path != want[1] || len(req.Archive) != 0 {
			t.Fatalf("%s: %+v %v", in, req, err)
		}
	}
	if req, err := Request("https://x.test/a:b", "", "", true); err != nil || req.URL == "" || req.Host != "" {
		t.Fatalf("%+v %v", req, err)
	}
}

func TestAFolderNamedLikeHostAndPathNeedsDotSlash(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "my:skill"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "my:skill", File), []byte("---\nname: my-skill\ndescription: x\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Request("my:skill", dir, "", true); err == nil || !strings.Contains(err.Error(), "./my:skill") {
		t.Fatalf("%v", err)
	}
	if req, err := Request("./my:skill", dir, "", true); err != nil || len(req.Archive) == 0 || req.Host != "" {
		t.Fatalf("%+v %v", req, err)
	}
}

func TestAnnotateNamesEveryRunOnHost(t *testing.T) {
	for hosts, want := range map[string]string{"omarchy": "omarchy", "omarchy desktop": "omarchy or desktop", "omarchy desktop arch": "omarchy, desktop or arch"} {
		var names []contract.HostName
		for _, h := range strings.Fields(hosts) {
			names = append(names, contract.HostName(h))
		}
		out, err := Annotate([]byte("---\nname: x\ndescription: Does x\n---\nBody\n"), names)
		if err != nil || !strings.Contains(string(out), "Does x · runs on "+want+"\"") || !strings.Contains(string(out), "run on a host: "+want+", through bash with host.") || !strings.HasSuffix(string(out), "this box.\nBody\n") {
			t.Fatalf("%q %v", out, err)
		}
	}
}

// The watcher the dyna-ci skill hands out is the repository's own, so a fix to one reaches the other.
func TestPoolWatchCopyMatchesTheScript(t *testing.T) {
	skill, err := os.ReadFile("dyna-ci/pool-watch.py")
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../../scripts/ci-pool-watch.py")
	if err != nil {
		t.Fatal(err)
	}
	if string(skill) != string(script) {
		t.Fatal("box/skills/dyna-ci/pool-watch.py differs from scripts/ci-pool-watch.py")
	}
}
