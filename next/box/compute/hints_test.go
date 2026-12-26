package compute

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
)

const source = `package pool

func open(name string) error {
	if name == "" {
		return errEmpty
	}
	return nil
}

func close(name string) error {
	if name == "" {
		return errEmpty
	}
	return release(name, 3)
}
`

type edits []map[string]string

func hintBox(t *testing.T, files map[string]string) (Dispatcher, string) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return newExecutor(t, shell.Config{}).Bind(contract.ToolScope{Dir: dir}), dir
}

func TestAFailedEditShowsTheTextThatIsThere(t *testing.T) {
	d, dir := hintBox(t, map[string]string{"pool.go": source, "win.txt": "one\r\ntwo\r\nthree\r\n"})
	for name, c := range map[string]struct {
		path  string
		edits edits
		want  []string
		not   string
	}{
		"one line is wrong": {"pool.go", edits{{"oldText": "func close(name string) error {\n\tif name == \"\" {\n\t\treturn nil\n\t}\n\treturn release(name, 3)\n}", "newText": "x"}},
			[]string{"The closest place is line 10. Line 12 is the first that differs. oldText has:\n\t\treturn nil\n", "\t\treturn errEmpty\n\t}\n\treturn release(name, 3)\n}"}, "None of"},
		"a line was left out": {"pool.go", edits{{"oldText": "func open(name string) error {\n\treturn nil\n}", "newText": "x"}},
			[]string{"The closest place is line 3. Line 4 is the first that differs", "\tif name == \"\" {"}, ""},
		"only spaces differ": {"pool.go", edits{{"oldText": "    return release(name, 3)", "newText": "x"}},
			[]string{`Line 14 differs only in its spaces: the file has "\treturn release(name, 3)", oldText has "    return release(name, 3)"`}, ""},
		"one word of one line is wrong": {"pool.go", edits{{"oldText": "return release(name, 4)", "newText": "x"}},
			[]string{"The closest place is line 14.", "\treturn release(name, 3)"}, ""},
		"nothing like it": {"pool.go", edits{{"oldText": "SELECT everything FROM somewhere", "newText": "x"}},
			[]string{"Nothing in the file is like it. The file has 16 lines."}, "closest place"},
		"the second of two": {"pool.go", edits{{"oldText": "package pool", "newText": "package pond"}, {"oldText": "func shut(name string) error {", "newText": "x"}},
			[]string{"Could not find edits[1] in", "None of the 2 edits were applied."}, ""},
		"windows line ends": {"win.txt", edits{{"oldText": "one\r\ntwoo\r\nthree", "newText": "x"}},
			[]string{"The closest place is line 1. Line 2 is the first that differs. oldText has:\ntwoo\n"}, "\r"},
		"found twice": {"pool.go", edits{{"oldText": "\t\treturn errEmpty", "newText": "x"}},
			[]string{"Found 2 occurrences", "It starts at:\nline 5, after: \tif name == \"\" {\nline 12, after: \tif name == \"\" {"}, "None of"},
	} {
		t.Run(name, func(t *testing.T) {
			before, _ := os.ReadFile(filepath.Join(dir, c.path))
			r := call(t, d, "turn_a", "edit", map[string]any{"path": c.path, "edits": c.edits})
			got := text(r)
			if !r.IsError || !strings.HasPrefix(got, "Could not find") && !strings.HasPrefix(got, "Found") {
				t.Fatalf("result %+v", r)
			}
			for _, want := range c.want {
				if !strings.Contains(got, want) {
					t.Errorf("no %q in:\n%s", want, got)
				}
			}
			if c.not != "" && strings.Contains(got, c.not) {
				t.Errorf("%q in:\n%s", c.not, got)
			}
			if after, _ := os.ReadFile(filepath.Join(dir, c.path)); string(after) != string(before) {
				t.Error("the file changed")
			}
		})
	}
}

func TestAFailedEditOfALongFileStaysShort(t *testing.T) {
	line := strings.Repeat("word ", 400)
	d, _ := hintBox(t, map[string]string{"long.txt": strings.Repeat(line+"\n", 300) + "the end\n"})
	r := call(t, d, "turn_a", "edit", map[string]any{"path": "long.txt", "edits": edits{{"oldText": strings.Repeat(line+"\n", 100) + "no end", "newText": "x"}}})
	if got := text(r); !r.IsError || len(got) > hintLines*(hintLineChars+20)+1000 {
		t.Fatalf("%d characters: %.300s", len(got), got)
	}
}

func TestAMissingFileSaysWhatExists(t *testing.T) {
	d, dir := hintBox(t, map[string]string{
		"repo/src/scene/mod.rs": "", "repo/src/lamps.rs": "", "repo/src/draw/colour.rs": "", "repo/README.md": "", "notes/a.txt": "",
	})
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"repo/src/scene.rs":             "The folder has: draw/, lamps.rs, scene/.",
		"src/draw/colour.rs":            "The same name exists at: " + dir + "/repo/src/draw/colour.rs.",
		"repo/src/lights/colour.rs":     "The nearest folder that exists is " + dir + "/repo/src. The folder has: draw/, lamps.rs, scene/. The same name exists at: " + dir + "/repo/src/draw/colour.rs.",
		"empty/x.png":                   "The folder is empty.",
		"repo/README.md/chapter/one.md": dir + "/repo/README.md is a file, not a folder.",
	} {
		for _, tool := range []string{"read", "edit"} {
			r := call(t, d, "turn_a", tool, map[string]any{"path": path, "edits": edits{{"oldText": "a", "newText": "b"}}})
			first, more, _ := strings.Cut(text(r), "\n")
			if !r.IsError || !strings.Contains(first, filepath.Base(path)) || !strings.Contains(more, want) {
				t.Errorf("%s of %s: %q lacks %q", tool, path, text(r), want)
			}
		}
	}
	agent := newExecutor(t, shell.Config{}).Bind(contract.ToolScope{Dir: dir, Tools: []string{"ls"}})
	if r := call(t, agent, "turn_a", "ls", map[string]any{"path": "repo/source"}); !r.IsError || text(r) != "Path not found: "+dir+"/repo/source\nThe folder has: README.md, src/." {
		t.Errorf("ls: %+v", r)
	}
}
