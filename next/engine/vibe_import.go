package engine

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
	"golang.org/x/sys/unix"
)

// Vibe writes a single-quoted value with python-dotenv. Also accept plain or
// double-quoted tokens, never expansion, extra assignments or multiline input.
const vibeToken = `[A-Za-z0-9._+/=-]+`

var vibeEnv = regexp.MustCompile(`\AMISTRAL_API_KEY=(?:` + vibeToken + `|'` + vibeToken + `'|"` + vibeToken + `")(?:\r?\n)?\z`)

// VibeImport stores a copy of the two sign-in files. Both directories are
// pinned for the operation; no component of either path may be a symlink.
func (s *AccountActions) VibeImport(ctx context.Context, caller contract.Principal, req contract.VibeImportRequest) (contract.VibeImportResponse, *contract.Error) {
	var out contract.VibeImportResponse
	if caller.Kind != contract.PrincipalOwner {
		return out, forbidden()
	}
	label, ok := model.CleanAccountLabel(req.Label)
	if !ok {
		return out, invalid("invalid account label")
	}
	if req.File == "" || req.File == "." || req.File == ".." || strings.ContainsAny(req.File, "/\\\x00") {
		return out, invalid("use --file with a plain directory name in vibe/imports, not a path")
	}
	layout := s.service.layout
	imports := layout.HostVibeImports()
	base, err := unix.Openat2(unix.AT_FDCWD, filepath.Dir(imports), &unix.OpenHow{Flags: unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return out, invalid("cannot open the engine host's vibe directory without following links")
	}
	defer unix.Close(base)
	source, err := openVibePrivateDir(base, filepath.Join(filepath.Base(imports), req.File))
	if err != nil {
		return out, invalid("use a private (0700) sign-in directory in vibe/imports, owned by the engine user and not a link")
	}
	defer unix.Close(source)
	env, ok := readVibeFile(source, ".env")
	defer clear(env)
	if !ok || !vibeEnv.Match(env) {
		return out, invalid("the sign-in needs a private .env (0600) containing only one MISTRAL_API_KEY assignment")
	}
	auth, ok := readVibeFile(source, "auth_mechanism.json")
	defer clear(auth)
	// Match the CLI's case-sensitive keys, not Go's folded struct fields.
	var metadata map[string]json.RawMessage
	var mechanism string
	if !ok || json.Unmarshal(auth, &metadata) != nil || string(metadata["version"]) != "1" ||
		json.Unmarshal(metadata["mechanism"], &mechanism) != nil || mechanism != "api_key" {
		return out, invalid("the sign-in needs a version 1 api_key auth_mechanism.json file")
	}
	id, err := store.NewVibeAccountID()
	if err != nil {
		return out, failure(err)
	}
	accountsName := filepath.Base(layout.HostVibeAccounts())
	if err := unix.Mkdirat(base, accountsName, 0o700); err != nil && err != unix.EEXIST {
		return out, failure(err)
	}
	accounts, err := openVibePrivateDir(base, accountsName)
	if err != nil {
		return out, invalid("vibe/accounts must be private (0700), owned by the engine user and not a link")
	}
	defer unix.Close(accounts)
	// An account becomes visible to activation and removal only after both files
	// are in place. A failed write or insert removes only our own new directory.
	name := string(id)
	if err := unix.Mkdirat(accounts, name, 0o700); err != nil {
		return out, failure(err)
	}
	dest, err := openVibePrivateDir(accounts, name)
	if err != nil {
		unix.Unlinkat(accounts, name, unix.AT_REMOVEDIR)
		return out, failure(err)
	}
	defer unix.Close(dest)
	if err = writeVibeFile(dest, ".env", env); err == nil {
		err = writeVibeFile(dest, "auth_mechanism.json", auth)
	}
	if err == nil {
		err = s.service.store.AddVibeAccount(ctx, id, label, s.service.now())
	}
	if err != nil {
		unix.Unlinkat(dest, ".env", 0)
		unix.Unlinkat(dest, "auth_mechanism.json", 0)
		unix.Unlinkat(accounts, name, unix.AT_REMOVEDIR)
		return out, failure(err)
	}
	return contract.VibeImportResponse{Account: id}, nil
}

func openVibePrivateDir(parent int, name string) (int, error) {
	fd, err := unix.Openat2(parent, name, &unix.OpenHow{
		Flags:   unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_BENEATH,
	})
	if err != nil {
		return -1, err
	}
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || stat.Mode&0o777 != 0o700 || stat.Uid != uint32(os.Geteuid()) {
		unix.Close(fd)
		return -1, unix.EACCES
	}
	return fd, nil
}

// Validate and copy the same bounded byte slice. Do not reopen the file after
// checking it, extract the key or pass any content to an error or a log.
func readVibeFile(dir int, name string) ([]byte, bool) {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 || stat.Uid != uint32(os.Geteuid()) {
		return nil, false
	}
	if stat.Mode&0o022 != 0 || (name == ".env" && stat.Mode&0o7777 != 0o600) {
		return nil, false
	}
	const maxFile = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	return data, err == nil && len(data) > 0 && len(data) <= maxFile
}

func writeVibeFile(dir int, name string, data []byte) error {
	fd, err := unix.Openat(dir, name, unix.O_WRONLY|unix.O_CLOEXEC|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), name)
	if err = f.Chmod(0o600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
