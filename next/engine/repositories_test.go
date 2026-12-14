package engine

import (
	"cmp"
	"context"

	"github.com/resident-labs/dyna/contract"
)

type fakeRepos struct {
	prepared bool
	err      error
	missing  bool
	base     string
	size     contract.BoxSizeName
	deleted  string
	stale    string // the notice Seed returns
	taken    map[string]bool
}

func (r *fakeRepos) Unavailable(context.Context, contract.RepoName) (map[string]bool, error) {
	return r.taken, r.err
}

func (r *fakeRepos) DeleteArchiveRef(_ context.Context, _ contract.RepoName, ref, _ string) error {
	r.deleted = ref
	return r.err
}

func defaultMain(context.Context, contract.RepoName, bool) (string, error) {
	return "main", nil
}

func (r *fakeRepos) RemoteBranch(context.Context, contract.RepoName, string) (bool, string, error) {
	return !r.missing, cmp.Or(r.base, "main"), r.err
}

func (r *fakeRepos) Get(_ context.Context, _ contract.SessionID, _ contract.HostName, fetch bool) ([]contract.BoxRepo, error) {
	if fetch {
		r.prepared = true
	}
	return []contract.BoxRepo{{Name: "owner/repo", Cache: "/host/git/owner/repo.git", Branch: "named-branch"}}, nil
}

func (r *fakeRepos) Seed(ctx context.Context, session contract.SessionID, host contract.HostName) ([]contract.BoxRepo, string, error) {
	repos, err := r.Get(ctx, session, host, true)
	return repos, r.stale, err
}

func (r *fakeRepos) Size(context.Context, contract.RepoName) (contract.BoxSizeName, error) {
	return r.size, nil
}
