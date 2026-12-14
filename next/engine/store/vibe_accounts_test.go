package store

import (
	"errors"
	"regexp"
	"testing"
	"time"
)

func TestVibeAccountsAddListRenameRemove(t *testing.T) {
	ctx := t.Context()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first, err := NewVibeAccountID()
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewVibeAccountID()
	if err != nil || !regexp.MustCompile(`^vibe_[0-9a-f]{24}$`).MatchString(string(second)) {
		t.Fatalf("new id %q: %v", second, err)
	}
	if first == second {
		t.Fatal("ids repeat")
	}
	now := time.UnixMilli(5000)
	if err := s.AddVibeAccount(ctx, second, "later", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.AddVibeAccount(ctx, first, "first", now); err != nil {
		t.Fatal(err)
	}
	if err := s.AddVibeAccount(ctx, first, "dup", now); err == nil {
		t.Fatal("a repeated id was added")
	}
	list, err := s.VibeAccounts(ctx)
	if err != nil || len(list) != 2 || list[0].ID != first || list[1].ID != second || !list[0].Created.Equal(now) {
		t.Fatalf("list %+v %v", list, err)
	}
	if ok, err := s.VibeAccountExists(ctx, first); err != nil || !ok {
		t.Fatalf("exists %v %v", ok, err)
	}
	if err := s.RenameVibeAccount(ctx, first, "renamed"); err != nil {
		t.Fatal(err)
	}
	if list, err := s.VibeAccounts(ctx); err != nil || len(list) != 2 || list[0].Label != "renamed" {
		t.Fatalf("rename: %+v %v", list, err)
	}
	if err := s.RenameVibeAccount(ctx, "nope", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rename missing: %v", err)
	}
	if err := s.RemoveVibeAccount(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveVibeAccount(ctx, first); !errors.Is(err, ErrNotFound) {
		t.Fatalf("remove twice: %v", err)
	}
	if list, _ := s.VibeAccounts(ctx); len(list) != 1 || list[0].ID != second {
		t.Fatalf("after remove %+v", list)
	}
}
