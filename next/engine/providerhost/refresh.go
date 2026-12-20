package providerhost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/harness/agy"
	"golang.org/x/sys/unix"
)

var ErrRefreshUnsafe = errors.New("could not verify the exact native conversations for refresh")

// Read only bounded ownership records. Even during preview a worker can
// replace a directory, so resolve the entire path under the original mount
// without any links. A nil check only checks existence and type (e.g. jsonl).
func nativeFile(root *os.File, path string, check func(*os.File) bool) os.FileInfo {
	flags := unix.O_PATH
	if check != nil {
		flags = unix.O_RDONLY | unix.O_NONBLOCK
	}
	fd, err := unix.Openat2(int(root.Fd()), path, &unix.OpenHow{
		Flags: uint64(flags | unix.O_CLOEXEC), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return nil
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil
	}
	if info.IsDir() && check == nil {
		return info
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil
	}
	if check != nil && !check(file) {
		return nil
	}
	return info
}

func nativeRecord(root *os.File, path string, dst any) bool {
	return nativeFile(root, path, func(file *os.File) bool {
		data, err := io.ReadAll(io.LimitReader(file, 1<<20+1))
		return err == nil && len(data) <= 1<<20 && json.Unmarshal(data, dst) == nil
	}) != nil
}

func openScratch(dir string) (*os.File, error) {
	root, err := os.OpenFile(dir, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat()
	if err != nil || info.Mode() != os.ModeDir|0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		root.Close()
		return nil, ErrRefreshUnsafe
	}
	return root, nil
}

type refreshHome struct {
	name   string
	native contract.TranscriptFile
}

// Before the first upgrade only the old manager knows which random HOME
// belongs to a key. Match its persisted binding, including named workers
// (same session, independent generation). Never choose between duplicates.
func refreshHomes(root *os.File, workers []private.RefreshWorker) (map[string]refreshHome, error) {
	wanted := make(map[string]private.RefreshWorker, len(workers))
	for _, w := range workers {
		key := provider.WorkerKey(w.Session, w.Generation)
		if _, exists := wanted[key]; exists {
			return nil, ErrRefreshUnsafe
		}
		wanted[key] = w
	}
	entries, err := root.ReadDir(-1)
	if err != nil {
		return nil, ErrRefreshUnsafe
	}
	homes := make(map[string]refreshHome)
	for _, entry := range entries {
		home := entry.Name()
		if home == provider.Restored && entry.Type().IsRegular() {
			continue
		}
		var state provider.ConversationState
		if !entry.IsDir() || !strings.HasPrefix(home, "conversation-") || !nativeRecord(root, home+"/sessions/conversation.json", &state) {
			return nil, ErrRefreshUnsafe
		}
		o := state.Owner
		if o.Session == "" || o.Generation == "" || o.Model == "" || o.Provider == "" || o.Harness == "" {
			return nil, ErrRefreshUnsafe
		}
		key := provider.WorkerKey(o.Session, o.Generation)
		w, ok := wanted[key]
		if !ok {
			continue
		}
		if homes[key].name != "" || o.Harness != w.Harness || o.Provider != w.Provider || o.Model != w.Model ||
			filepath.Base(state.File) != state.File || filepath.Ext(state.File) != ".jsonl" {
			return nil, ErrRefreshUnsafe
		}
		var checkMirror func(*os.File) bool
		switch w.Harness {
		case contract.HarnessAgy:
			var meta agy.SessionMeta
			data := nativeFile(root, home+"/agy", nil)
			if data == nil || !data.IsDir() || !nativeRecord(root, home+"/sessions/agy-session.json", &meta) {
				return nil, ErrRefreshUnsafe
			}
			checkMirror = func(file *os.File) bool { return meta.CanResume(w.Generation, state.File, file) }
		case contract.HarnessVibe:
			var meta struct{ ID, Generation string }
			if state.File != "vibe.jsonl" || !nativeRecord(root, home+"/sessions/vibe-session.json", &meta) || meta.Generation != w.Generation || meta.ID == "" {
				return nil, ErrRefreshUnsafe
			}
		case contract.HarnessPig:
			var marker struct {
				Gen, Status string
				Bound       bool
			}
			if w.Agent == "" && (!nativeRecord(root, home+"/handoff-gen", &marker) || !marker.Bound || marker.Gen != w.Generation ||
				!slices.Contains([]string{"pending", "sending", "accepted", "cleared"}, marker.Status)) {
				return nil, ErrRefreshUnsafe
			}
		default:
			return nil, ErrRefreshUnsafe
		}
		file := nativeFile(root, home+"/sessions/"+state.File, checkMirror)
		cwd := nativeFile(root, home+"/cwd", nil)
		if file == nil || file.IsDir() || cwd == nil || !cwd.IsDir() ||
			w.Native.Path != "" && (state.File != w.Native.Path || file.Size() < w.Native.Bytes) {
			return nil, ErrRefreshUnsafe
		}
		homes[key] = refreshHome{home, contract.TranscriptFile{Path: state.File, Bytes: file.Size()}}
	}
	return homes, nil
}

// CheckRefresh reports only the claims still present. Expired parks can
// outlive their HOMEs in the store. An unreadable or replaced tree is not
// evidence of expiration: compare the live bind, not just its host pathname.
func (s *Supervisor) CheckRefresh(ctx context.Context, source private.Activation, workers []private.RefreshWorker) (present []private.RefreshWorker, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := s.ProbePublished(ctx, source); err != nil {
		return nil, err
	}
	id, _, err := s.receipt(source)
	if err != nil || id == "" {
		return nil, ErrRuntimeLost
	}
	dir, err := s.scratch(source, false)
	if err != nil {
		return nil, err
	}
	root, err := openScratch(dir)
	if err != nil {
		return nil, ErrRefreshUnsafe
	}
	defer root.Close()
	mounted, err := exec.CommandContext(ctx, "podman", "exec", id, "stat", "-c", "%d:%i", provider.ScratchDir).Output()
	var stat unix.Stat_t
	if err != nil {
		return nil, ErrDisconnected
	}
	if unix.Fstat(int(root.Fd()), &stat) != nil || string(mounted) != fmt.Sprintf("%d:%d\n", stat.Dev, stat.Ino) {
		return nil, ErrRefreshUnsafe
	}
	homes, err := refreshHomes(root, workers)
	if err != nil {
		return nil, err
	}
	for _, w := range workers {
		if home, ok := homes[provider.WorkerKey(w.Session, w.Generation)]; ok {
			w.Native = home.native
			present = append(present, w)
		}
	}
	return present, nil
}

// StopForRefresh is called only after the store has closed the idle route
// and recorded the verified set. SIGTERM would let the old manager destroy
// cleanly exited workers. Confirm the exact boot again before killing PID 1.
func (s *Supervisor) StopForRefresh(ctx context.Context, source private.Activation, workers []private.RefreshWorker) error {
	return s.stop(ctx, source, stopOptions{published: true, preserve: true, workers: workers})
}

type refresh struct {
	source  private.Activation
	workers []private.RefreshWorker
}

func (s *Supervisor) StartRefresh(ctx context.Context, source, attempt private.Activation, workers []private.RefreshWorker) error {
	return s.startRefresh(ctx, source, attempt, workers, noSmoke)
}

func (s *Supervisor) startRefresh(ctx context.Context, source, attempt private.Activation, workers []private.RefreshWorker, mode smokeMode) error {
	if err := s.start(ctx, attempt, mode, &refresh{source, workers}); err != nil {
		return err
	}
	present, err := s.CheckRefresh(ctx, attempt, workers)
	if err != nil {
		return err
	}
	if len(present) != len(workers) {
		return ErrRefreshUnsafe
	}
	return nil
}

func sameAccount(source, attempt private.Activation) bool {
	return source.Provider == attempt.Provider && source.Account == attempt.Account && source.Generation > 0 && source.Generation < attempt.Generation &&
		source.Provider != contract.ProviderAntigravity
}

const outgoing = ".outgoing"

// The two scratch leaves are on the same filesystem. Link the receipt before
// moving anything, so either side of each atomic rename is recoverable. Only
// this small key map has two names, never the HOMEs or their private files.
func (s *Supervisor) transfer(r *refresh, target string) (string, error) {
	dir, err := s.scratch(r.source, false)
	if err != nil {
		return "", err
	}
	from, err := openScratch(dir)
	if err != nil {
		return "", ErrRefreshUnsafe
	}
	defer from.Close()
	to, err := openScratch(target)
	if err != nil {
		return "", err
	}
	defer to.Close()
	verified, err := refreshHomes(from, r.workers)
	if err != nil || len(verified) != len(r.workers) {
		return "", ErrRefreshUnsafe
	}
	homes := make(map[string]string, len(verified))
	for key, home := range verified {
		homes[key] = home.name
	}
	data, err := json.Marshal(homes)
	if err != nil {
		return "", err
	}
	grant := filepath.Join(dir, outgoing)
	file, err := os.OpenFile(grant, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		return "", err
	}
	if err := file.Sync(); err != nil {
		return "", err
	}
	if err := os.Link(grant, filepath.Join(target, provider.Incoming)); err != nil {
		return "", err
	}
	if err := errors.Join(from.Sync(), to.Sync()); err != nil {
		return "", err
	}
	for _, name := range homes {
		if err := unix.Renameat2(int(from.Fd()), name, int(to.Fd()), name, unix.RENAME_NOREPLACE); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), errors.Join(from.Sync(), to.Sync())
}

// AbortRefresh stops a never-published launch, then rolls back even a partial
// transfer. Do not delete anything if the link to its exact source is missing.
func (s *Supervisor) AbortRefresh(ctx context.Context, source, attempt private.Activation) error {
	if !sameAccount(source, attempt) {
		return ErrRefreshUnsafe
	}
	if err := s.stop(ctx, attempt, stopOptions{preserve: true}); err != nil {
		return err
	}
	dir, err := s.scratch(attempt, false)
	if err != nil {
		return err
	}
	from, err := openScratch(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer from.Close()
	old, err := s.scratch(source, false)
	if err != nil {
		return err
	}
	to, err := openScratch(old)
	if err != nil {
		return err
	}
	defer to.Close()
	entries, err := from.ReadDir(-1)
	if err != nil {
		return err
	}
	marker := filepath.Join(old, outgoing)
	if len(entries) > 0 {
		grant, err := os.Lstat(marker)
		if err != nil || !grant.Mode().IsRegular() {
			return ErrRefreshUnsafe
		}
		incoming := filepath.Join(dir, provider.Incoming)
		link, err := os.Lstat(incoming)
		if errors.Is(err, os.ErrNotExist) {
			incoming = filepath.Join(dir, provider.Restored)
			link, err = os.Lstat(incoming)
		}
		if err != nil || !os.SameFile(grant, link) {
			return ErrRefreshUnsafe
		}
		for _, entry := range entries {
			name := entry.Name()
			if name == filepath.Base(incoming) {
				continue
			}
			if !entry.IsDir() || !strings.HasPrefix(name, "conversation-") {
				return ErrRefreshUnsafe
			}
			if err := unix.Renameat2(int(from.Fd()), name, int(to.Fd()), name, unix.RENAME_NOREPLACE); err != nil {
				return err
			}
		}
		if err := errors.Join(from.Sync(), to.Sync()); err != nil {
			return err
		}
		if err := os.Remove(incoming); err != nil {
			return err
		}
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Remove(dir)
}

// FinishRefresh releases the source only after committed publication or an
// explicit abandonment. A successor may already be using the fixed name.
func (s *Supervisor) FinishRefresh(ctx context.Context, source private.Activation) error {
	id, _, err := s.receipt(source)
	if err != nil || id == "" {
		return ErrRuntimeLost
	}
	if present, err := exists(ctx, id); err != nil || present {
		return ErrRuntimeLost
	}
	dir, err := s.scratch(source, false)
	if err != nil || dir == "" {
		return err
	}
	return provider.RemoveScratch(dir)
}
