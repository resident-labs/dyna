package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// prEvent records a github.pr.changed event of the given PRs, as a poll does, and runs one subscription pass.
func (r *wf2Rig) prEvent(numbers ...int) {
	r.t.Helper()
	var changes []contract.PrChange
	for _, n := range numbers {
		changes = append(changes, contract.PrChange{PR: contract.PrSummary{Repo: "owner/repo", Number: n}, Kinds: []contract.PrChangeKind{contract.PrChangePushed}})
	}
	event, err := r.s.event(r.room, engineSender, contract.PrChanged{Changes: changes})
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.st.RecordEvent(r.ctx, event); err != nil {
		r.t.Fatal(err)
	}
	if err := r.s.subscriptionPass(r.ctx, false); err != nil {
		r.t.Fatal(err)
	}
}

func (r *wf2Rig) inboxItems(name string) []contract.Workflow2Item {
	r.t.Helper()
	rows, err := r.st.Read().QueryContext(r.ctx, "SELECT id FROM wf_inbox WHERE room=? AND name=? ORDER BY rowid", r.room, name)
	if err != nil {
		r.t.Fatal(err)
	}
	var ids []contract.WorkflowItemID
	for rows.Next() {
		var id contract.WorkflowItemID
		if err := rows.Scan(&id); err != nil {
			r.t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	items := make([]contract.Workflow2Item, 0, len(ids))
	for _, id := range ids {
		item, err := r.st.Workflow2Item(r.ctx, id)
		if err != nil {
			r.t.Fatal(err)
		}
		items = append(items, item)
	}
	return items
}

func TestASubscriptionFeedsAnInboxWithKeysAndLatest(t *testing.T) {
	r := newWF2Rig(t)
	sub, problem := r.s.SubscriptionAdd(r.ctx, asSession(r.root), contract.SubscriptionAddRequest{Scope: contract.ScopeRoom, Room: r.room, On: []contract.EventType{"github.pr.changed"}, Inbox: "reviews", Key: "{repo}#{number}", Latest: true})
	if problem != nil {
		t.Fatal(problem)
	}
	listed, problem := r.s.SubscriptionList(r.ctx, ownerCaller, contract.SubscriptionListRequest{Room: r.room})
	if problem != nil {
		t.Fatal(problem)
	}
	for _, info := range listed.Subscriptions {
		if info.Subscription.ID == sub.ID && (info.Subscription.Inbox != "reviews" || info.Subscription.Key != "{repo}#{number}" || !info.Subscription.Latest || info.Subscription.Run != nil) {
			t.Fatalf("the listed subscription: %+v", info.Subscription)
		}
	}
	// Items wait while no run holds the name; a batched poll splits per PR.
	r.prEvent(7, 8)
	items := r.inboxItems("reviews")
	if len(items) != 2 || items[0].Key != "owner/repo#7" || items[1].Key != "owner/repo#8" || items[0].Subscription != sub.ID || items[0].From.Kind != contract.PrincipalEngine || items[0].Event == nil {
		t.Fatalf("items: %+v", items)
	}
	changed, ok := items[0].Event.Body.(contract.PrChanged)
	if !ok || len(changed.Changes) != 1 || changed.Changes[0].PR.Number != 7 {
		t.Fatalf("an item's event is its own PR's part: %+v", items[0].Event.Body)
	}
	started := r.run(wf2Inbox)
	r.drain()
	if _, problem := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: started.Run, Max: 1}); problem != nil {
		t.Fatal(problem)
	}
	// A new push of PR 7, which the run took, adds an item; PR 8's waiting item is replaced.
	r.prEvent(7, 8)
	items = r.inboxItems("reviews")
	if len(items) != 3 || items[0].State != contract.Workflow2ItemTaken || items[1].Key != "owner/repo#8" || items[2].Key != "owner/repo#7" || items[2].State != contract.Workflow2ItemWaiting {
		t.Fatalf("items after latest: %+v", items)
	}
	if got := r.boxGets().(contract.Workflow2Items); got.Run != started.Run {
		t.Fatalf("the run's box was nudged with %+v", got)
	}
}

func TestEveryAloneGivesAnInboxScheduledItems(t *testing.T) {
	r := newWF2Rig(t)
	sub, problem := r.s.SubscriptionAdd(r.ctx, ownerCaller, contract.SubscriptionAddRequest{Scope: contract.ScopeRoom, Room: r.room, Every: "1h", Inbox: "nightly"})
	if problem != nil {
		t.Fatal(problem)
	}
	if err := r.s.subscriptionPass(r.ctx, false); err != nil {
		t.Fatal(err)
	}
	if items := r.inboxItems("nightly"); len(items) != 0 {
		t.Fatalf("an item before the first tick: %+v", items)
	}
	r.advance(time.Hour)
	for range 2 {
		if err := r.s.subscriptionPass(r.ctx, false); err != nil {
			t.Fatal(err)
		}
	}
	if items := r.inboxItems("nightly"); len(items) != 1 {
		t.Fatalf("one tick gave %d items", len(items))
	}
	r.advance(time.Hour)
	if err := r.s.subscriptionPass(r.ctx, false); err != nil {
		t.Fatal(err)
	}
	// Nobody takes them, so the second tick replaces the first.
	items := r.inboxItems("nightly")
	if len(items) != 1 || items[0].Event == nil || items[0].Key != string(sub.ID) {
		t.Fatalf("two untaken ticks: %+v", items)
	}
	if due, ok := items[0].Event.Body.(contract.HookDue); !ok || due.Subscription == "" {
		t.Fatalf("a scheduled item carries its tick: %+v", items[0].Event.Body)
	}
	// Once a run takes the tick, the next one waits beside it.
	started := r.run(strings.Replace(wf2Inbox, "'reviews'", "'nightly'", 1))
	r.drain()
	if _, problem := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: started.Run, Max: 1}); problem != nil {
		t.Fatal(problem)
	}
	r.advance(time.Hour)
	if err := r.s.subscriptionPass(r.ctx, false); err != nil {
		t.Fatal(err)
	}
	items = r.inboxItems("nightly")
	if len(items) != 2 || items[0].State != contract.Workflow2ItemTaken || items[1].State != contract.Workflow2ItemWaiting {
		t.Fatalf("a tick after a taken one: %+v", items)
	}
}

func TestInboxSubscriptionsAreRootsOrTheOwnersAndRoomScoped(t *testing.T) {
	r := newWF2Rig(t)
	inbox := contract.SubscriptionAddRequest{Scope: contract.ScopeRoom, Room: r.room, On: []contract.EventType{"github.pr.changed"}, Inbox: "reviews"}
	if _, problem := r.s.SubscriptionAdd(r.ctx, asSession(r.lead), inbox); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("a lead added an inbox subscription: %v", problem)
	}
	session := inbox
	session.Scope, session.Session = contract.ScopeSession, string(r.child)
	if _, problem := r.s.SubscriptionAdd(r.ctx, ownerCaller, session); problem == nil || !strings.Contains(problem.Message, "belong to a room") {
		t.Fatalf("a session-scoped inbox subscription: %v", problem)
	}
	for _, c := range []struct {
		change func(*contract.SubscriptionAddRequest)
		want   string
	}{
		{func(q *contract.SubscriptionAddRequest) { q.Wake = "root" }, "exactly one"},
		{func(q *contract.SubscriptionAddRequest) { q.Every = "1h" }, "digest"},
		{func(q *contract.SubscriptionAddRequest) { q.Inbox = "bad name" }, "meta.name"},
		{func(q *contract.SubscriptionAddRequest) { q.Parent = "root" }, "parent went with workflows v1"},
		{func(q *contract.SubscriptionAddRequest) { q.Key = "{title}" }, "key uses only"},
	} {
		req := inbox
		c.change(&req)
		if _, problem := r.s.SubscriptionAdd(r.ctx, ownerCaller, req); problem == nil || !strings.Contains(problem.Message, c.want) {
			t.Errorf("%+v: %v, want %q", req, problem, c.want)
		}
	}
	if _, problem := r.s.SubscriptionAdd(r.ctx, asSession(r.root), inbox); problem != nil {
		t.Fatalf("root's inbox subscription: %v", problem)
	}
}
