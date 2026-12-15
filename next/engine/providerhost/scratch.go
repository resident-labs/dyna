package providerhost

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract/private"
)

// CheckScratch validates the target of the next launch without creating a
// directory or changing an existing activation. Never gate cleanup on space.
func (s *Supervisor) CheckScratch() error {
	dir, err := s.scratchRoot(false)
	if err != nil {
		return err
	}
	if dir == "" {
		dir = filepath.Clean(s.Layout.HostData)
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil || resolved != dir {
			return errors.New("provider scratch requires a canonical host data directory")
		}
	}
	return provider.CheckScratchDisk(dir)
}

func (s *Supervisor) scratchRoot(create bool) (string, error) {
	root := s.Layout.ProviderScratch()
	if !filepath.IsAbs(root) || strings.ContainsAny(root, ":\x00\r\n") {
		return "", errors.New("invalid provider scratch path")
	}
	if create {
		if err := os.MkdirAll(root, 0700); err != nil {
			return "", errors.New("could not prepare provider scratch")
		}
	}
	info, err := os.Lstat(root)
	if !create && errors.Is(err, os.ErrNotExist) {
		return "", nil // previous release or already cleaned up
	}
	resolved, resolveErr := filepath.EvalSymlinks(root)
	if err != nil || resolveErr != nil || resolved != root || info.Mode() != os.ModeDir|0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return "", errors.New("unsafe provider scratch directory")
	}
	return root, nil
}

// A generation's leaf is created exactly once, not adopted on retry. Only
// the leaf is visible in the container. Never follow a replaced parent on stop.
func (s *Supervisor) scratch(a private.Activation, create bool) (string, error) {
	root, err := s.scratchRoot(create)
	if err != nil || root == "" {
		return "", err
	}
	dir := filepath.Join(root, identity(a))
	if create && os.Mkdir(dir, 0700) != nil {
		return "", errors.New("could not create fresh provider scratch")
	}
	return dir, nil
}
