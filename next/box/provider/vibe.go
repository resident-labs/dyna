package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/resident-labs/dyna/box"
)

const (
	VibeEnv  = "/run/dyna/account/.env"
	VibeAuth = "/run/dyna/account/auth_mechanism.json"
)

var errVibeSignIn = errors.New("missing or invalid Vibe sign-in")

// CheckVibeSignIn checks the opaque source files before Podman can follow
// a symlink. Only the individual files, never the directory, are mounted.
func CheckVibeSignIn(dir string) error {
	if resolved, err := filepath.EvalSymlinks(dir); err != nil || resolved != dir {
		return errVibeSignIn
	}
	info, err := os.Lstat(dir)
	if err != nil || info.Mode() != os.ModeDir|0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errVibeSignIn
	}
	return checkVibeFiles(dir)
}

func checkVibeFiles(dir string) error {
	for _, name := range []string{VibeEnv, VibeAuth} {
		info, err := os.Lstat(filepath.Join(dir, filepath.Base(name)))
		if err != nil || info.Mode() != 0600 || info.Size() == 0 || info.Size() > 1<<20 {
			return errVibeSignIn
		}
		stat := info.Sys().(*syscall.Stat_t)
		if stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
			return errVibeSignIn
		}
	}
	return nil
}

// The 3.2.0 standalone distribution includes a bundled Python runtime. Pin
// every path and byte, not just the launcher. Neither probe runs the CLI.
func checkVibe(release, signIn string) error {
	if err := checkVibeFiles(signIn); err != nil {
		return err
	}
	pinned := map[string]string{
		"amd64": "be9fa97de8648520b3b0d75cc104944475b8bdf61448621768b2cd2eb2b3721b",
		"arm64": "0923a42eefbd9671a06cdd844e4f529b778ad5bf99e0304208e7dffccf2ef36e",
	}
	digest, err := vibeTree(release)
	if err != nil || digest != pinned[runtime.GOARCH] {
		return errors.New("missing or unsupported Vibe release")
	}
	return nil
}

// WalkDir uses lexical, depth-first order. Hash relative directory names
// with a trailing slash, and file names followed by decimal size and bytes.
func vibeTree(root string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root && entry.IsDir() {
			return nil
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			fmt.Fprintf(h, "%s/\x00", name)
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || name == filepath.Base(box.VibeBinary) && info.Mode()&0100 == 0 {
			return errors.New("invalid release entry")
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		fmt.Fprintf(h, "%s\x00%d\x00", name, info.Size())
		_, err = io.CopyN(h, file, info.Size())
		return err
	})
	return hex.EncodeToString(h.Sum(nil)), err
}
