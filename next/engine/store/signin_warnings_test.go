package store

import (
	"context"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// A refused sign-in tells the account room's root once; repeats say nothing until the account serves again.
func TestWarnSignInsTellsAccountRoomOncePerRefusal(t *testing.T) {
	ctx := context.Background()
	s := diskStore(t)
	if err := s.SetAccountRoom(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveProxyAuth(ctx, ProxyAuth{ID: "p", Provider: "claude", Record: []byte(`{}`)}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.BindAccount(ctx, "a", "p", contract.ProviderAnthropic, "pipsqueak.tasks"); err != nil {
		t.Fatal(err)
	}
	end := time.Unix(4*3600, 0)
	refused := []contract.AccountFailed{{AccountID: "a", Reason: contract.AccountSignInRejected, Name: "Claude account pipsqueak.tasks", SignInBy: &end}}
	warnings := func() (map[contract.RoomID]int, map[string]int) {
		t.Helper()
		events := make(map[contract.RoomID]int)
		for _, room := range []contract.RoomID{"r1", "r2"} {
			list, err := s.Events(ctx, room, 0, 100, []contract.EventType{"account.failed"})
			if err != nil {
				t.Fatal(err)
			}
			events[room] = len(list)
		}
		_, wakes := diskAlerts(t, s)
		return events, wakes
	}
	for i, step := range []struct {
		refused []contract.AccountFailed
		serving []contract.AccountID
		want    int
	}{
		{refused, nil, 1},
		{refused, nil, 1},                   // the next usage read
		{nil, nil, 1},                       // a state that says nothing, such as unknown after a restart
		{refused, nil, 1},                   // refused again after that restart
		{nil, []contract.AccountID{"a"}, 1}, // signed in again
		{refused, nil, 2},                   // a new refusal
		{[]contract.AccountFailed{{AccountID: "removed", Reason: contract.AccountSignInRejected}}, nil, 2},
	} {
		if err := s.WarnSignIns(ctx, step.refused, step.serving, time.Unix(int64(i)*300, 0)); err != nil {
			t.Fatal(err)
		}
		events, wakes := warnings()
		if events["r1"] != step.want || events["r2"] != 0 || wakes["root1"] != step.want || wakes["root2"] != 0 || wakes["worker"] != 0 || wakes["gone"] != 0 {
			t.Fatalf("step %d: events %v wakes %v, want %d for the account room's root only", i, events, wakes, step.want)
		}
	}
	list, err := s.Events(ctx, "r1", 0, 100, []contract.EventType{"account.failed"})
	if err != nil {
		t.Fatal(err)
	}
	failed, ok := list[0].Body.(contract.AccountFailed)
	if !ok || failed.AccountID != "a" || failed.Name != "Claude account pipsqueak.tasks" || failed.SignInBy == nil || !failed.SignInBy.Equal(end) {
		t.Fatalf("event: %#v", list[0].Body)
	}
	if err := s.RemoveAccount(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := s.Read().QueryRow("SELECT count(*) FROM signin_warnings").Scan(&left); err != nil || left != 0 {
		t.Fatalf("warnings left after removal: %d, %v", left, err)
	}
}

// Without an account room, or with one that has no open root, every root hears of a refused sign-in.
func TestWarnSignInsWithoutAccountRoomTellsEveryRoot(t *testing.T) {
	ctx := context.Background()
	s := diskStore(t)
	for _, id := range []contract.AccountID{"a", "b"} {
		if err := s.SaveProxyAuth(ctx, ProxyAuth{ID: "p" + string(id), Provider: "claude", Record: []byte(`{}`)}, true); err != nil {
			t.Fatal(err)
		}
		if err := s.BindAccount(ctx, id, "p"+string(id), contract.ProviderAnthropic, string(id)); err != nil {
			t.Fatal(err)
		}
	}
	for i, room := range []contract.RoomID{"", "deleted"} {
		if err := s.SetAccountRoom(ctx, room); err != nil {
			t.Fatal(err)
		}
		if err := s.WarnSignIns(ctx, []contract.AccountFailed{{AccountID: []contract.AccountID{"a", "b"}[i], Reason: contract.AccountSignInRejected}}, nil, time.Unix(0, 0)); err != nil {
			t.Fatal(err)
		}
		if _, wakes := diskAlerts(t, s); wakes["root1"] != i+1 || wakes["root2"] != i+1 {
			t.Fatalf("room %q: wakes %v, want %d for each root", room, wakes, i+1)
		}
	}
}
