package git

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/compose"
	"github.com/resident-labs/dyna/engine/images"
)

// Runner executes git without putting credentials in command arguments.
type Runner interface {
	Run(context.Context, []string, ...string) ([]byte, error)
}

type MissingTokenError struct{}

func (MissingTokenError) Error() string { return "GH_TOKEN is not set" }

type GitRunner struct{}

func (GitRunner) Run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), env...)
	// git-remote-https can outlive git and keep its output pipes open.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	return cmd.Output()
}

type CacheHost interface {
	PushCache(context.Context, string, string, []string) error
}

// Mirror keeps no lock around reads. A clone appears whole, git updates refs atomically, and objects arrive before the
// refs that name them, so a read during a fetch sees the old state or the new one.
type Mirror struct {
	Layout       box.Layout
	Token        string
	ResolveToken func(context.Context, contract.RepoName) (string, string, error)
	ErrorContext func(context.Context, contract.RepoName, error) error
	// VerifyAccount checks repository access before serving cached account data.
	VerifyAccount func(context.Context, contract.RepoName, string, string) error
	Runner        Runner
	// SeedTimeout bounds the fetch of Seed; zero means 10 seconds. Now is the clock for reusing a fetch; nil means time.Now.
	SeedTimeout time.Duration
	Now         func() time.Time
	fetched     sync.Map // RepoName to the time its last fetch from GitHub ended
	fetches     shared   // by repository
	pushes      shared   // by repository and host
}

type cachePush struct {
	repo contract.RepoName
	host CacheHost
}

// fetchReuse is how long a fetch from GitHub stands for a box start that asks right after it.
const fetchReuse = 3 * time.Second

// Seed prepares a repository for a session's first box setup, and takes the default branch from GitHub as it is now:
// the box clones after the image is ready, minutes after the creation step's fetch. The fetch is bounded by
// SeedTimeout. When GitHub does not answer in time or fails and a mirror exists, the start goes on with the mirror as it
// stands and the notice says so; otherwise the error is Prepare's.
func (m *Mirror) Seed(ctx context.Context, host CacheHost, repo contract.RepoName) (contract.BoxRepo, string, error) {
	timeout := m.SeedTimeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	bound, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	item, err := m.Prepare(bound, host, repo, true)
	var missing MissingTokenError
	account := false
	if err != nil && m.ResolveToken != nil {
		_, login, resolveErr := m.ResolveToken(ctx, repo)
		account = login != "" || resolveErr != nil
	}
	if err == nil || account || ctx.Err() != nil || errors.As(err, &missing) || !m.Cloned(repo) {
		return item, "", err
	}
	reason := "the fetch failed"
	if errors.Is(err, context.DeadlineExceeded) {
		reason = "the refresh did not finish in " + timeout.String()
	}
	item, err = m.Prepare(ctx, host, repo, false)
	return item, "Its repository's " + item.Base + " was not refreshed from GitHub at start (" + reason + "); `git fetch origin " + item.Base + "` brings it current.", err
}

// Prepare optionally fetches and pushes branches before returning the box setup. Callers share fetches and pushes, but
// each result began after its caller asked and each push began after that caller's fetch ended, so no box starts on
// older refs than it would alone. The token is the engine's own, so sharing grants a caller nothing new.
func (m *Mirror) Prepare(ctx context.Context, host CacheHost, repo contract.RepoName, fetch bool) (contract.BoxRepo, error) {
	return m.prepare(ctx, host, repo, fetch, fetchReuse)
}

func (m *Mirror) prepare(ctx context.Context, host CacheHost, repo contract.RepoName, fetch bool, reuse time.Duration) (contract.BoxRepo, error) {
	if err := m.checkAccess(ctx, repo); err != nil {
		return contract.BoxRepo{}, err
	}
	if fetch && m.Token == "" && m.ResolveToken == nil {
		return contract.BoxRepo{}, MissingTokenError{}
	}
	path, err := m.Layout.Git(repo)
	if err != nil {
		return contract.BoxRepo{}, err
	}
	cache, err := m.Layout.HostGit(repo)
	if err != nil {
		return contract.BoxRepo{}, err
	}
	if fetch {
		now := time.Now
		if m.Now != nil {
			now = m.Now
		}
		var err error
		if at, ok := m.fetched.Load(repo); !ok || reuse == 0 || now().Sub(at.(time.Time)) >= reuse {
			err = m.fetches.do(ctx, repo, func(ctx context.Context) error {
				steps := box.NewStepLog("repo " + string(repo))
				defer steps.Done("fetch")
				if err := m.fetch(ctx, repo, path); err != nil {
					return err
				}
				m.fetched.Store(repo, now())
				return nil
			})
		}
		if err != nil {
			return contract.BoxRepo{}, err
		}
	}
	// Even an offline setup must synchronize provenance with the capacity host.
	if _, err := os.Stat(filepath.Join(path, box.GitIdentityMarker)); fetch || err == nil {
		err = m.pushes.do(ctx, cachePush{repo, host}, func(ctx context.Context) error {
			steps := box.NewStepLog("repo " + string(repo))
			defer steps.Done("cache push")
			return host.PushCache(ctx, path, cache, []string{"+refs/heads/*:refs/heads/*"})
		})
		if err != nil {
			return contract.BoxRepo{}, err
		}
	}
	base, err := m.Default(ctx, repo)
	if err != nil {
		return contract.BoxRepo{}, err
	}
	return contract.BoxRepo{Name: repo, Cache: cache, Base: base}, nil
}

// Default names the branch the mirror's HEAD is on, which is the repository's default branch.
func (m *Mirror) Default(ctx context.Context, repo contract.RepoName) (string, error) {
	if err := m.checkAccess(ctx, repo); err != nil {
		return "", err
	}
	return m.mirrorDefault(ctx, repo)
}

func (m *Mirror) mirrorDefault(ctx context.Context, repo contract.RepoName) (string, error) {
	path, err := m.Layout.Git(repo)
	if err != nil {
		return "", err
	}
	out, err := m.Runner.Run(ctx, nil, "--git-dir", path, "symbolic-ref", "--short", "HEAD")
	return strings.TrimSpace(string(out)), err
}

// Branches lists the branches the mirror holds, which is what GitHub had at the last fetch.
func (m *Mirror) Branches(ctx context.Context, repo contract.RepoName) ([]string, error) {
	if err := m.checkAccess(ctx, repo); err != nil {
		return nil, err
	}
	path, err := m.Layout.Git(repo)
	if err != nil {
		return nil, err
	}
	out, err := m.Runner.Run(ctx, nil, "--git-dir", path, "for-each-ref", "--format=%(refname)", "refs/heads")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, ref := range strings.Fields(string(out)) {
		names = append(names, strings.TrimPrefix(ref, "refs/heads/"))
	}
	return names, nil
}

// fetch brings the mirror up to date with GitHub. A first clone goes to one side, so no reader finds a partial mirror
// and a failed clone leaves nothing behind.
func (m *Mirror) fetch(ctx context.Context, repo contract.RepoName, path string) (problem error) {
	defer func() {
		if problem != nil && m.ErrorContext != nil {
			problem = m.ErrorContext(ctx, repo, problem)
		}
	}()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	env, login, err := m.authEnvIdentity(ctx, repo)
	if err != nil {
		return err
	}
	remote := "https://github.com/" + string(repo) + ".git"
	_, err = os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		clone := path + ".clone"
		if err := os.RemoveAll(clone); err != nil {
			return err
		}
		if _, err := m.Runner.Run(ctx, env, "clone", "--bare", "--no-tags", remote, clone); err != nil {
			return err
		}
		if err := os.Rename(clone, path); err != nil {
			return err
		}
		return m.recordIdentity(login, path)
	}
	if err != nil {
		return err
	}
	if _, err := m.Runner.Run(ctx, env, "--git-dir", path, "fetch", "--prune", "--no-tags", "origin", "+refs/heads/*:refs/heads/*"); err != nil {
		return err
	}
	out, err := m.Runner.Run(ctx, env, "--git-dir", path, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return err
	}
	fields := strings.Fields(string(out))
	if len(fields) < 3 || fields[0] != "ref:" || !strings.HasPrefix(fields[1], "refs/heads/") || fields[2] != "HEAD" {
		return errors.New("remote default branch not found")
	}
	_, err = m.Runner.Run(ctx, nil, "--git-dir", path, "symbolic-ref", "HEAD", fields[1])
	if err != nil {
		return err
	}
	return m.recordIdentity(login, path)
}

func (m *Mirror) authEnv(ctx context.Context, repo contract.RepoName) ([]string, error) {
	env, _, err := m.authEnvIdentity(ctx, repo)
	return env, err
}

func (m *Mirror) authEnvIdentity(ctx context.Context, repo contract.RepoName) ([]string, string, error) {
	token := m.Token
	login := ""
	if m.ResolveToken != nil {
		var err error
		token, login, err = m.ResolveToken(ctx, repo)
		if err != nil {
			return nil, "", err
		}
	}
	if token == "" {
		return nil, "", MissingTokenError{}
	}
	return gitHubAuthEnv(token), login, nil
}

func gitHubAuthEnv(token string) []string {
	credential := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return []string{
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.https://github.com/.extraheader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + credential, "GIT_TERMINAL_PROMPT=0",
		// Bound stalls, not the duration of a large clone.
		"GIT_HTTP_LOW_SPEED_LIMIT=1", "GIT_HTTP_LOW_SPEED_TIME=30",
	}
}

func (m *Mirror) checkAccess(ctx context.Context, repo contract.RepoName) error {
	if m.ResolveToken == nil {
		return m.ensureIdentity(ctx, repo, "")
	}
	token, login, err := m.ResolveToken(ctx, repo)
	if err != nil {
		return err
	}
	if login != "" && m.VerifyAccount != nil {
		if err := m.VerifyAccount(ctx, repo, token, login); err != nil {
			return err
		}
	}
	return m.ensureIdentity(ctx, repo, login)
}

// Cloned reports whether the repository has a mirror yet.
func (m *Mirror) Cloned(repo contract.RepoName) bool {
	path, err := m.Layout.Git(repo)
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

// Refresh brings the mirror up to date, sharing a fetch with any box start of this repository.
func (m *Mirror) Refresh(ctx context.Context, repo contract.RepoName) error {
	if err := m.checkAccess(ctx, repo); err != nil {
		return err
	}
	if m.Token == "" && m.ResolveToken == nil {
		return MissingTokenError{}
	}
	path, err := m.Layout.Git(repo)
	if err != nil {
		return err
	}
	return m.fetches.do(ctx, repo, func(ctx context.Context) error { return m.fetch(ctx, repo, path) })
}

// ComposeNames lists the repository's compose files.
func (m *Mirror) ComposeNames(ctx context.Context, repo contract.RepoName) ([]string, error) {
	if err := m.checkAccess(ctx, repo); err != nil {
		return nil, err
	}
	path, err := m.Layout.Git(repo)
	if err != nil {
		return nil, err
	}
	blobs, err := images.ComposeBlobs(ctx, m.Runner, path)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(blobs))
	for _, blob := range blobs {
		if compose.ValidName(blob.Name) {
			names = append(names, blob.Name)
		}
	}
	return names, nil
}

// ComposeFile reads one compose file, or nil when the repository has no such name. It reads a file over the limit only
// as far as the limit, since a repository chooses its files' sizes and the engine holds them in memory.
func (m *Mirror) ComposeFile(ctx context.Context, repo contract.RepoName, name string) ([]byte, error) {
	if err := m.checkAccess(ctx, repo); err != nil {
		return nil, err
	}
	path, err := m.Layout.Git(repo)
	if err != nil || !m.Cloned(repo) {
		return nil, err
	}
	blobs, err := images.ComposeBlobs(ctx, m.Runner, path)
	if err != nil {
		return nil, err
	}
	for _, blob := range blobs {
		if blob.Name != name {
			continue
		}
		if blob.Bytes > compose.MaxFileBytes {
			return make([]byte, compose.MaxFileBytes+1), nil // Parse refuses this by its length
		}
		data, err := images.ReadBlob(ctx, m.Runner, path, blob.Object)
		if data == nil {
			data = []byte{}
		}
		return data, err
	}
	return nil, nil
}

// DefaultBranch reads only local metadata when the mirror knows the default. For a secondary repository,
// remote permits a fallback to GitHub, since no box setup need have fetched its mirror. When remote is false,
// an unknown default is returned as an empty name; the primary repository has already had branch allocation.
func (m *Mirror) DefaultBranch(ctx context.Context, repo contract.RepoName, remote bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if m.Cloned(repo) {
		if base, err := m.mirrorDefault(ctx, repo); err == nil && base != "" {
			return base, nil
		}
	}
	if !remote {
		return "", nil
	}
	_, base, err := m.remoteBranch(ctx, repo, "")
	return base, err
}

// remoteBranch reads GitHub's current default and, if requested, checks an exact branch in the same advertisement.
func (m *Mirror) remoteBranch(ctx context.Context, repo contract.RepoName, branch string) (exists bool, base string, err error) {
	env, err := m.authEnv(ctx, repo)
	if err != nil {
		return false, "", err
	}
	args := []string{"ls-remote", "--symref", "https://github.com/" + string(repo) + ".git", "HEAD"}
	ref := "refs/heads/" + branch
	if branch != "" {
		args = append(args, ref)
	}
	out, err := m.Runner.Run(ctx, env, args...)
	if err != nil {
		return false, "", err
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		value, name, _ := strings.Cut(line, "\t")
		switch name {
		case "HEAD":
			if target, ok := strings.CutPrefix(value, "ref: refs/heads/"); ok {
				base = target
			}
		case ref: // ls-remote patterns also match suffixes.
			exists = true
		}
	}
	if base == "" {
		return false, "", errors.New("remote default branch not found")
	}
	return exists, base, nil
}
