package main

import (
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPostHTMLWithoutTextOrChromium(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	doc := filepath.Join(dir, "test.HTM")
	if err := os.WriteFile(doc, []byte(`<p>hello</p>`), 0600); err != nil {
		t.Fatal(err)
	}
	f := &fakeClient{}
	out, err := execCLI(f, "post", "--file", doc, "--attach", "one.png", "--html", doc, "--json")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.post.Attachments) != 3 || f.post.Text != "" || strings.Contains(out, "checks") {
		t.Fatalf("post=%+v out=%s", f.post, out)
	}
	for i, want := range []string{"test.HTM", "one.png", "test.HTM"} {
		if got := filepath.Base(f.uploads[i]); got != want {
			t.Errorf("upload %d = %s, want %s", i, got, want)
		}
	}
	if _, err := execCLI(f, "visual", "preview", doc); err == nil || !strings.Contains(err.Error(), "Chromium") {
		t.Fatalf("preview error = %v", err)
	}
}

func TestVisualPreview(t *testing.T) {
	binary, err := exec.LookPath("chromium")
	if err != nil {
		t.Skip("Chromium unavailable")
	}
	dir := t.TempDir()
	// The CI container cannot create Chromium's nested sandbox. Use the
	// cookie tests' launch flags for this fixed local fixture only.
	t.Setenv("TEST_CHROMIUM", binary)
	wrapper := `#!/bin/sh
exec "$TEST_CHROMIUM" --no-sandbox --disable-dev-shm-usage --disable-gpu "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "chromium"), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DYNA_SCRATCH", dir)
	doc := filepath.Join(dir, "test.html")
	if err := os.WriteFile(doc, []byte(`<p>Hello!</p><script>console.log(location.hash, innerWidth);console.warn('warning');console.error('error')</script>`), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := execCLI(&fakeClient{}, "visual", "preview", doc, "--width", "477", "--theme", "light")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"contentHeight: ", "log: #light 477", "warning: warning", "error: error"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	path, _, _ := strings.Cut(out, "\n")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	config, err := png.DecodeConfig(f)
	if err != nil || config.Width != 477 || config.Height <= 1 {
		t.Fatalf("config = %+v, err = %v", config, err)
	}
}
