package agent

import (
	"context"
	"os"
	"strings"
)

// The worktrees a box gives agents that must not write in its main tree. Git keeps every tree of a repository in one place,
// so a caller that may change trees at once from several goroutines holds one lock around these.

// addWorktree adds a tree of the repository at repo in dir: on branch, made or reset at base, or detached at base when branch
// is empty. What an earlier attempt left in dir goes first.
func addWorktree(ctx context.Context, repo, dir, branch, base string) error {
	dropWorktree(ctx, repo, dir)
	args := []string{"worktree", "add", "--detach", dir, base}
	if branch != "" {
		args = []string{"worktree", "add", "-B", branch, dir, base}
	}
	_, err := runGit(ctx, repo, "", args...)
	return err
}

// dropWorktree removes the tree in dir, whatever state it is in. Its branch stays.
func dropWorktree(ctx context.Context, repo, dir string) {
	_, _ = runGit(ctx, repo, "", "worktree", "remove", "--force", dir)
	_ = os.RemoveAll(dir)
	_, _ = runGit(ctx, repo, "", "worktree", "prune")
}

// commitLeftovers commits whatever the tree in dir has that is not committed, so nothing is lost when the tree goes, and returns
// the tree's HEAD and the files it changed since base: an empty list, not nil, when it changed none.
func commitLeftovers(ctx context.Context, dir, base, message string) (string, []string, error) {
	git := func(args ...string) (string, error) { return runGit(ctx, dir, "", args...) }
	if _, err := git("add", "-A"); err != nil {
		return "", nil, err
	}
	status, err := git("status", "--porcelain")
	if err != nil {
		return "", nil, err
	}
	if status != "" {
		if _, err := git("commit", "--no-verify", "-m", message); err != nil {
			return "", nil, err
		}
	}
	commit, err := git("rev-parse", "HEAD")
	if err != nil {
		return "", nil, err
	}
	files := []string{}
	if commit == base {
		return commit, files, nil
	}
	changed, err := git("diff", "--name-only", "--no-renames", "-z", base, commit)
	if err != nil {
		return "", nil, err
	}
	if listed := strings.FieldsFunc(changed, func(r rune) bool { return r == 0 }); listed != nil {
		files = listed
	}
	return commit, files, nil
}
