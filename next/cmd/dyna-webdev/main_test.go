package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/store"
)

func TestHostListKeepsStoredIdentities(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(strconv.FormatBool(existing), func(t *testing.T) {
			ctx := context.Background()
			st, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if existing {
				for _, name := range []contract.HostName{"gpu-box", "omarchy"} {
					if err := st.AddHost(ctx, box.Host{Name: name, State: box.HostReady, CPUs: 7}); err != nil {
						t.Fatal(err)
					}
				}
			}
			d := devService{Service: engine.New(st, nil, profiles{}, time.Now)}
			list, problem := d.HostList(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.HostListRequest{})
			if problem != nil {
				t.Fatal(problem)
			}
			seen := map[contract.HostName]bool{}
			for _, h := range list.Hosts {
				if seen[h.Name] {
					t.Fatalf("duplicate host %q", h.Name)
				}
				seen[h.Name] = true
				if existing && (h.Name == "omarchy" || h.Name == "gpu-box") && h.CPUs != 7 {
					t.Fatalf("stored host overwritten: %+v", h)
				}
			}
			if !seen["omarchy"] || !seen["gpu-box"] {
				t.Fatal("missing fixture hosts")
			}
		})
	}
}

func TestRenameReachesListAndUsage(t *testing.T) {
	ctx := context.Background()
	d := devService{renames: &devRenames{labels: map[contract.AccountID]string{}}}
	if _, problem := d.AccountsRename(ctx, contract.Principal{}, contract.AccountsRenameRequest{AccountID: "studio", Label: " Work "}); problem != nil {
		t.Fatal(problem)
	}
	list, _ := d.AccountsList(ctx, contract.Principal{}, contract.AccountsListRequest{})
	listed := map[contract.AccountID]string{}
	for _, account := range list.Accounts {
		listed[account.ID] = account.Label
	}
	quota, _ := d.AccountsQuota(ctx, contract.Principal{}, contract.AccountsQuotaRequest{})
	for _, usage := range quota.Accounts {
		if usage.Label != listed[usage.AccountID] {
			t.Fatalf("%s: usage %q, list %q", usage.AccountID, usage.Label, listed[usage.AccountID])
		}
	}
	if listed["studio"] != "Work" {
		t.Fatalf("list: %q", listed["studio"])
	}
	if _, problem := d.AccountsRename(ctx, contract.Principal{}, contract.AccountsRenameRequest{AccountID: "studio", Label: "a@b"}); problem == nil || problem.Code != contract.ErrInvalid {
		t.Fatalf("invalid: %v", problem)
	}
	if _, problem := d.AccountsRename(ctx, contract.Principal{}, contract.AccountsRenameRequest{AccountID: "missing", Label: "Work"}); problem == nil || problem.Code != contract.ErrNotFound {
		t.Fatalf("unknown: %v", problem)
	}
}

// The scripted agents once stopped working unnoticed when models moved out of the boxes.
func TestAScriptedAgentTakesItsTurn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	data, err := os.MkdirTemp("", "webdev") // t.TempDir is too long for a socket's path.
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(data)
	st, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := &boxes{ctx: ctx, st: st, dir: filepath.Join(data, "run"), cancel: map[contract.BoxID]context.CancelFunc{}}
	svc := engine.New(st, b, profiles{}, time.Now)
	b.svc = svc
	svc.RunTurnsWithoutAccounts()
	svc.SetLayout(box.Layout{Data: data})
	b.sockets = api.NewSockets(api.New(devService{Service: svc}, nil), b.dir, uint32(os.Getuid()), nil)
	if err := b.sockets.OpenOwner(); err != nil {
		t.Fatal(err)
	}
	defer b.sockets.Close()
	ticks := time.NewTicker(50 * time.Millisecond)
	defer ticks.Stop()
	reconciled := make(chan struct{})
	go func() {
		defer close(reconciled)
		svc.Reconciler().Run(ctx, ticks.C)
	}()
	defer func() {
		cancel()
		<-reconciled
		svc.Reconciler().Wait()
	}()
	if err := st.AddHost(ctx, box.Host{Name: host, State: box.HostReady, CPUs: 8, MemBytes: 64 * box.GiB, DiskBytes: 100 * box.GiB}); err != nil {
		t.Fatal(err)
	}
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	room, problem := svc.RoomCreate(ctx, owner, contract.RoomCreateRequest{Name: "studio", RootProfile: "fake"})
	if problem != nil {
		t.Fatal(problem)
	}
	if _, problem := svc.Post(ctx, owner, contract.PostRequest{Room: room.Room, Text: "[busy] Why is the upload slow?"}); problem != nil {
		t.Fatal(problem)
	}
	await := func(what string, match func(contract.EventBody) bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			page, problem := svc.EventsList(ctx, owner, contract.EventsListRequest{Room: room.Room, Limit: 200})
			if problem != nil {
				t.Fatal(problem)
			}
			if slices.ContainsFunc(page.Events, func(e contract.Event) bool { return match(e.Body) }) {
				return
			}
		}
		t.Fatalf("never saw %s", what)
	}
	await("a completed turn", func(body contract.EventBody) bool {
		ended, ok := body.(contract.TurnEnded)
		return ok && ended.Outcome == contract.TurnCompleted
	})
	said, problem := svc.TranscriptCommentary(ctx, owner, contract.TranscriptCommentaryRequest{Room: room.Room})
	if problem != nil || len(said.Items) != 5 {
		t.Fatalf("comments %+v, %v", said.Items, problem)
	}
	// A closing box is asked to save its work first, and must answer for the close to finish.
	helper, problem := svc.SessionStart(ctx, owner, contract.SessionStartRequest{Room: room.Room, Profile: "fake", Brief: "Say hello."})
	if problem != nil {
		t.Fatal(problem)
	}
	await("the helper's turn", func(body contract.EventBody) bool {
		ended, ok := body.(contract.TurnEnded)
		return ok && ended.Session == helper.Session
	})
	if _, problem := svc.SessionClose(ctx, owner, contract.SessionCloseRequest{Session: helper.Session}); problem != nil {
		t.Fatal(problem)
	}
	await("the helper closed", func(body contract.EventBody) bool {
		closed, ok := body.(contract.SessionClosed)
		return ok && closed.Session == helper.Session
	})
}

func TestInspectStoppedBox(t *testing.T) {
	ctx := context.Background()
	b := &boxes{cancel: map[contract.BoxID]context.CancelFunc{"b": func() {}}}
	status, present, err := b.Inspect(ctx, "b")
	if err != nil || !present || !status.Running {
		t.Fatalf("running: status=%+v present=%v err=%v", status, present, err)
	}
	if err := b.Stop(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	status, present, err = b.Inspect(ctx, "b")
	if err != nil || !present || status.Running {
		t.Fatalf("stopped: status=%+v present=%v err=%v", status, present, err)
	}
	_, present, err = b.Inspect(ctx, "missing")
	if err != nil || present {
		t.Fatalf("missing: present=%v err=%v", present, err)
	}
}
