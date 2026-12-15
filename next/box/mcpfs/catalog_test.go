package mcpfs

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func servers() []Server {
	return []Server{
		{Name: "docs", Tools: []Tool{{Name: "search", Description: "Find reference material"}, {Name: "only"}}, Resources: []Resource{
			{URI: "foo://a/b/c", Name: "chapter", Description: "Reference guide"},
			{URI: "foo://a/b/one"}, {URI: "skill://demo/SKILL.md", SkillName: "Training", SkillDescription: "Read the reference"}, {URI: "skill://demo/references/guide.txt"},
		}},
		{Name: "local", Tools: []Tool{{Name: "search"}}, Resources: []Resource{
			{URI: "foo://a/b/c"}, {URI: "foo://a/b/two"}, {URI: "skill://demo/SKILL.md"}, {URI: "skill://demo/local.txt"},
		}},
	}
}

func at(t *testing.T, root *entry, p string) *entry {
	t.Helper()
	for part := range strings.SplitSeq(p, "/") {
		if root.children[part] == nil {
			t.Fatalf("missing %q in %q, entries: %v", part, p, slices.Sorted(maps.Keys(root.children)))
		}
		root = root.children[part]
	}
	return root
}

func TestMergedCatalog(t *testing.T) {
	list := append(servers(), Server{Name: "tools"}, Server{Name: "skills"}, Server{Name: "resources"}, Server{Name: "search"}, Server{Name: "~server-search"})
	snapshot, err := catalog("driver", list, nil)
	tree := snapshot.root
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"":                     "%7Eserver-search docs local resources search skills tools ~server-resources ~server-search ~server-skills ~server-tools",
		"tools":                "docs:search local:search only",
		"docs/tools":           "only search",
		"resources/foo/a/b":    "docs:c local:c one two",
		"resources/skill/demo": "docs:SKILL.md local.txt local:SKILL.md references",
		"skills":               "docs:demo local:demo",
		"skills/docs:demo":     "SKILL.md references",
		"skills/local:demo":    "SKILL.md local.txt",
		"~server-search":       "",
	} {
		e := tree
		if p != "" {
			e = at(t, tree, p)
		}
		if got := strings.Join(slices.Sorted(maps.Keys(e.children)), " "); got != want {
			t.Errorf("%s: got %q, want %q", p, got, want)
		}
	}
	for p, alias := range map[string]string{
		"tools/docs:search":           "docs/tools/search",
		"resources/foo/a/b/docs:c":    "docs/resources/foo/a/b/c",
		"skills/docs:demo/SKILL.md":   "docs/resources/skill/demo/SKILL.md",
		"skills/local:demo/local.txt": "local/skills/demo/local.txt",
	} {
		if at(t, tree, p) != at(t, tree, alias) {
			t.Errorf("%s and %s are not aliases", p, alias)
		}
	}
}

func TestResourceNames(t *testing.T) {
	resources := []Resource{
		{URI: "x://a"}, {URI: "x://a/b"}, {URI: "x://a/../b"}, {URI: "x://a/%2E%2E/b"},
		{URI: "x://a//b?c/d#z"}, {URI: "x:opaque"}, {URI: "x://a/~value"}, {URI: "raw"},
		{URI: "x://a/native/SKILL.md", Skill: true}, {URI: "x://a/\x00\n"},
	}
	for range 2 {
		snapshot, err := catalog("driver", []Server{{Name: "..", Resources: resources, Tools: []Tool{{Name: "../escape"}, {Name: ".."}, {Name: "evil:name"}}}}, nil)
		tree := snapshot.root
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{"%2E%2E/tools/..%2Fescape", "tools/%2E%2E", "tools/evil%3Aname", "resources/x/a/~value", "resources/x/a/b", "resources/x/a/%2E%2E/b", "resources/x/a/%252E%252E/b", "resources/x/a/~empty/b~suffix%3Fc%2Fd%23z", "resources/x/~opaque/opaque", "resources/x/a/%7Evalue", "resources/~raw/raw", "resources/x/a/%00%0A", "skills/~scheme/x/a/native/SKILL.md"} {
			at(t, tree, p)
		}
		slices.Reverse(resources)
	}
	if c := component(strings.Repeat("a", 256)); !strings.HasPrefix(c, "~sha256-") || len(c) > 255 {
		t.Error(c)
	}
	if p := uriPath("x://" + strings.Repeat("a/", 2000)); len(p) != 2 || !strings.HasPrefix(p[1], "~uri-") {
		t.Error("unbounded URI path")
	}
}

func TestSearchScript(t *testing.T) {
	snapshot, err := catalog(command(driver(t)), servers(), nil)
	tree := snapshot.root
	if err != nil {
		t.Fatal(err)
	}
	path := scriptFile(t, tree.children["search"].script)
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"ReFeRenCe"}, "tools/docs:search\nresources/foo/a/b/docs:c\nresources/skill/demo/references/guide.txt\nskills/docs:demo/SKILL.md\n"},
		{[]string{"--tools", "--skills", "reference"}, "tools/docs:search\nskills/docs:demo/SKILL.md\n"},
		{[]string{"--resources", "chapter"}, "resources/foo/a/b/docs:c\n"},
		{[]string{"--skills", "training"}, "skills/docs:demo/SKILL.md\n"},
		{[]string{"search", "--tools"}, "tools/docs:search\ntools/local:search\n"},
		{[]string{"--", "--tools"}, ""}, {[]string{".*"}, ""},
		{[]string{"--help"}, searchUsage + "\n"},
	} {
		if got := run(t, path, 0, "", tt.args...); got != tt.want {
			t.Errorf("%q: got %q, want %q", tt.args, got, tt.want)
		}
	}
	for _, args := range [][]string{nil, {""}, {"--tools"}, {"--unknown"}, {"two", "words"}} {
		run(t, path, 2, "", args...)
	}
}
