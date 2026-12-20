package room

import (
	"reflect"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestAddress(t *testing.T) {
	tree := NewTree([]Node{{ID: "root"}, {ID: "a", Parent: "root"}, {ID: "b", Parent: "a"}, {ID: "c", Parent: "a"}})
	names := map[string]contract.SessionID{"bob": "b"}
	for _, tt := range []struct {
		text           string
		want           []contract.SessionID
		group, invalid bool
	}{
		{"@bob", []contract.SessionID{"b"}, false, false},
		{"@other:bob", []contract.SessionID{"b"}, false, false},
		{"@parent", []contract.SessionID{"a"}, false, false},
		{"@children", nil, true, false},
		{"@everyone", []contract.SessionID{"a", "c", "root"}, true, false},
		{"@siblings", []contract.SessionID{"c"}, true, false},
		{"@root", []contract.SessionID{"root"}, false, false},
		{"@missing", nil, false, false},
		{"@", nil, false, true},
		{"@a:", nil, false, true},
		{"bob", nil, false, true},
	} {
		t.Run(tt.text, func(t *testing.T) {
			addr, err := ParseAddress(tt.text)
			if (err != nil) != tt.invalid {
				t.Fatalf("parse: %v", err)
			}
			if err != nil {
				return
			}
			got, group := tree.Resolve("b", addr, names)
			if !reflect.DeepEqual(got, tt.want) || group != tt.group {
				t.Fatalf("got %v group %v", got, group)
			}
		})
	}
}

func TestEveryoneDeliveries(t *testing.T) {
	tree := NewTree([]Node{{ID: "root"}, {ID: "a", Parent: "root"}, {ID: "b", Parent: "a"}})
	address, err := ParseAddress("@everyone")
	if err != nil || address.Kind != AddressEveryone {
		t.Fatalf("address: %+v, %v", address, err)
	}
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	feed := contract.Conversation{Kind: contract.ConversationFeed}
	for _, tc := range []struct {
		from  contract.Principal
		want  []contract.SessionID
		reply contract.ReplyChannel
	}{
		{owner, []contract.SessionID{"a", "b", "root"}, contract.ReplyChannel{Kind: contract.ReplyFinal, Target: owner, Home: feed, ReplyTo: "post"}},
		{contract.Principal{Kind: contract.PrincipalSession, Session: "root"}, []contract.SessionID{"a", "b"}, contract.ReplyChannel{Kind: contract.ReplyNone}},
	} {
		ids, group := tree.Resolve(tc.from.Session, address, nil)
		if !group || !reflect.DeepEqual(ids, tc.want) {
			t.Fatalf("from %v: got %v group %v", tc.from, ids, group)
		}
		in := DeliveryInput{Event: contract.Event{ID: "post", From: tc.from}, Surface: contract.SurfaceFeed, Home: feed, HasMentions: true}
		for _, id := range ids {
			in.Recipients = append(in.Recipients, Recipient{Session: id, Explicit: tc.from == owner})
		}
		got := tree.Deliveries(in)
		if len(got) != len(ids) {
			t.Fatalf("deliveries: %+v", got)
		}
		for i, d := range got {
			if d.To.Session != ids[i] || !d.Wake || d.Reply != tc.reply {
				t.Fatalf("delivery: %+v, want %s with %+v", d, ids[i], tc.reply)
			}
		}
	}
}
