package provider

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestVibeReleasePinsBundledLibraries(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(dir+"/_internal", 0700); err != nil {
		t.Fatal(err)
	}
	library := dir + "/_internal/lib"
	launcher := dir + "/vibe-acp"
	for path, body := range map[string]string{launcher: "app", library: "lib"} {
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	want := fmt.Sprintf("%x", sha256.Sum256([]byte("_internal/\x00_internal/lib\x003\x00libvibe-acp\x003\x00app")))
	if got, err := vibeTree(dir); err != nil || got != want {
		t.Fatalf("digest %s, %v", got, err)
	}
	if err := os.WriteFile(library, []byte("LIB"), 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := vibeTree(dir); err != nil || got == want {
		t.Fatal("library substitution ignored")
	}
	if err := os.Chmod(launcher, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := vibeTree(dir); err == nil {
		t.Fatal("non-executable launcher accepted")
	}
	if err := os.Chmod(launcher, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(library, dir+"/link"); err != nil {
		t.Fatal(err)
	}
	if _, err := vibeTree(dir); err == nil {
		t.Fatal("indirect path accepted")
	}
}

func TestVibeSignInRequiresPrivateRegularFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	env, auth := filepath.Join(dir, filepath.Base(VibeEnv)), filepath.Join(dir, filepath.Base(VibeAuth))
	for _, path := range []string{env, auth} {
		if err := CheckVibeSignIn(dir); err != errVibeSignIn {
			t.Fatal("incomplete sign-in accepted")
		}
		if err := os.WriteFile(path, []byte("synthetic only"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := CheckVibeSignIn(dir); err != nil {
		t.Fatal(err)
	}
	if err := checkVibe(t.TempDir(), dir); err == nil {
		t.Fatal("unrecognized release accepted")
	}
	for _, path := range []string{dir, env, auth} {
		if err := os.Chmod(path, 0755); err != nil {
			t.Fatal(err)
		}
		if err := CheckVibeSignIn(dir); err != errVibeSignIn {
			t.Fatal("public sign-in accepted")
		}
		mode := os.FileMode(0600)
		if path == dir {
			mode = 0700
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(auth, dir+"/copy"); err != nil {
		t.Fatal(err)
	}
	if err := CheckVibeSignIn(dir); err != errVibeSignIn {
		t.Fatal("shared file accepted")
	}
}
