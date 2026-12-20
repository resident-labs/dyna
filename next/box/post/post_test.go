package post

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
)

func TestHTMLUploadsEmbedLocalImages(t *testing.T) {
	dir := t.TempDir()
	icon := []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)
	if err := os.WriteFile(filepath.Join(dir, "x y.svg"), icon, 0600); err != nil {
		t.Fatal(err)
	}
	const untouched = `<script>let x='<img src="skip.png">'</script><img src='https://example.org/x'><img src=//x.com/y><img src='data:image/gif;base64,AA=='><img src='/outside.png'>`
	const doc = untouched + `<IMG alt='ok' SRC="./x%20y.svg?v=1">`
	want := untouched + `<img alt="ok" src="data:image/svg+xml;base64,` + base64.StdEncoding.EncodeToString(icon) + `">`
	paths := []string{filepath.Join(dir, "a.HTML"), filepath.Join(dir, "b.htm"), filepath.Join(dir, "c")}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
	}
	req, err := Prepare(t.Context(), tools.PostInput{Paths: paths[:2], HTML: paths[2]}, func(_ context.Context, path string) (contract.Attachment, error) {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("upload = %q, err = %v", data, err)
		}
		return contract.Attachment{Name: filepath.Base(path)}, nil
	})
	if err != nil || len(req.Attachments) != 3 {
		t.Fatalf("req=%+v, err=%v", req, err)
	}
	for i, want := range []string{"a.HTML", "b.htm", "c.html"} {
		if req.Attachments[i].Name != want {
			t.Errorf("attachment %d = %s", i, req.Attachments[i].Name)
		}
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != doc {
			t.Fatalf("source changed: %s", path)
		}
	}
}

func TestHTMLImageLimits(t *testing.T) {
	dir := t.TempDir()
	doc := filepath.Join(dir, "a.html")
	image := filepath.Join(dir, "a.png")
	if err := os.WriteFile(image, []byte("\x89PNG\r\n\x1a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		size  int64
		count int
		want  string
	}{
		{10<<20 + 1, 1, "10 MiB"},
		{10 << 20, 2, "25 MiB"},
	} {
		if err := os.Truncate(image, tc.size); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(doc, []byte(strings.Repeat(`<img src=a.png>`, tc.count)), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Prepare(t.Context(), tools.PostInput{HTML: doc}, func(context.Context, string) (contract.Attachment, error) {
			t.Fatal("unexpected upload")
			return contract.Attachment{}, nil
		})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("want %s error, got %v", tc.want, err)
		}
	}
}
