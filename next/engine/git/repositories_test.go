package git

import (
	"context"
	"reflect"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

type fakeHosts struct{ cache *fakeCache }

func (h fakeHosts) CacheHost(context.Context, contract.HostName) (CacheHost, error) {
	return h.cache, nil
}

func TestRepositoriesPrepareOnlySessionCache(t *testing.T) {
	cache := &fakeCache{}
	access := fakeAccess{allowed: true, name: "exec-only-usage", claimed: &claim{}}
	repos := &Repositories{Rooms: access, Hosts: fakeHosts{cache}, Mirror: &Mirror{Layout: box.Layout{Data: t.TempDir(), HostData: "/host"}, Token: "secret", Runner: &fakeRunner{branches: "refs/heads/main\nrefs/heads/exec-only-usage\n"}}}
	boxRepos, err := repos.Get(context.Background(), "ses_1", "host", true)
	if err != nil || !cache.called || len(boxRepos) != 1 || boxRepos[0].Name != "owner/repo" || boxRepos[0].Branch != "exec-only-usage" || boxRepos[0].Base != "main" {
		t.Fatalf("repos %+v, cache %+v, error %v", boxRepos, cache, err)
	}
	// The session name is what it asks for. What it may not have is the mirror's branches and the protected names.
	want := map[string]bool{"main": true, "master": true, "HEAD": true, "exec-only-usage": true}
	if access.claimed.wanted != "exec-only-usage" || !reflect.DeepEqual(access.claimed.unavailable, want) {
		t.Fatalf("claim %+v", access.claimed)
	}
}

func TestASessionNameGitRefusesIsMadeValid(t *testing.T) {
	for name, want := range map[string]string{"a..b": "a-b", "a...b": "a-b", "fix.": "fix.-", "x.lock": "x-lock", "ok.name_1-2": "ok.name_1-2", "a.lock.": "a.lock.-"} {
		access := fakeAccess{allowed: true, name: name, claimed: &claim{}}
		repos := &Repositories{Rooms: access, Hosts: fakeHosts{&fakeCache{}}, Mirror: &Mirror{Layout: box.Layout{Data: t.TempDir(), HostData: "/host"}, Token: "secret", Runner: &fakeRunner{}}}
		if _, err := repos.Get(context.Background(), "ses_1", "host", true); err != nil || access.claimed.wanted != want {
			t.Errorf("%q: asked for %q, want %q: %v", name, access.claimed.wanted, want, err)
		}
	}
}

func TestACloneThatHasABranchRecordedIsNotClaimedAgain(t *testing.T) {
	access := routeAccess()
	access.claimed = &claim{}
	repos := &Repositories{Rooms: access, Hosts: fakeHosts{&fakeCache{}}, Mirror: &Mirror{Layout: box.Layout{Data: t.TempDir(), HostData: "/host"}, Token: "secret", Runner: &fakeRunner{}}}
	boxRepos, err := repos.Get(context.Background(), "ses_1", "host", true)
	if err != nil || boxRepos[0].Branch != "work" || access.claimed.wanted != "" {
		t.Fatalf("%+v, claim %+v, %v", boxRepos, access.claimed, err)
	}
}

func TestUnavailableIsTheProtectedNamesTheDefaultAndTheMirrorsBranches(t *testing.T) {
	access := fakeAccess{allowed: true, name: "main", claimed: &claim{}}
	runner := &fakeRunner{head: "develop", branches: "refs/heads/release\n"}
	repos := &Repositories{Rooms: access, Hosts: fakeHosts{&fakeCache{}}, Mirror: &Mirror{Layout: box.Layout{Data: t.TempDir(), HostData: "/host"}, Token: "secret", Runner: runner}}
	got, err := repos.Unavailable(context.Background(), "owner/repo")
	want := map[string]bool{"main": true, "master": true, "HEAD": true, "develop": true, "release": true}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%v, %v", got, err)
	}
	// A session named main is asked for as main and told no by the same set, with no remote main to do it.
	if _, err := repos.Get(context.Background(), "ses_1", "host", true); err != nil {
		t.Fatal(err)
	}
	if access.claimed.wanted != "main" || !reflect.DeepEqual(access.claimed.unavailable, want) {
		t.Fatalf("claim %+v", access.claimed)
	}
}

func TestReplacementRefreshesRecordedBranchEvenOnWarmMirror(t *testing.T) {
	r := &fakeRunner{}
	mirror := &Mirror{Layout: box.Layout{Data: t.TempDir(), HostData: "/host"}, Token: "fixture", Runner: r}
	repos := &Repositories{Rooms: routeAccess(), Hosts: fakeHosts{&fakeCache{}}, Mirror: mirror}
	ctx := context.Background()
	if _, err := mirror.Prepare(ctx, &fakeCache{}, "owner/repo", true); err != nil {
		t.Fatal(err)
	}
	r.calls = nil
	got, err := repos.Get(ctx, "ses_1", "new", true)
	if err != nil || len(got) != 1 || got[0].Branch != "work" || len(r.calls) == 0 || r.calls[0][2] != "fetch" {
		t.Fatalf("checkout %+v calls %+v: %v", got, r.calls, err)
	}
}
