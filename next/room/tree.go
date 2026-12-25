package room

import (
	"errors"
	"slices"
	"sort"

	"github.com/resident-labs/dyna/contract"
)

// Node contains the tree facts loaded by the engine.
type Node struct {
	ID     contract.SessionID
	Parent contract.SessionID
	Host   contract.HostName
	Down   bool // a council member that can't receive now
}

// Tree represents one room's sessions: the members that run it and, under them, the crew.
type Tree struct {
	nodes   map[contract.SessionID]Node
	members []contract.SessionID // in the order in which something for any one of them picks them
}

func NewTree(nodes []Node) Tree {
	t := Tree{nodes: make(map[contract.SessionID]Node, len(nodes))}
	for _, n := range nodes {
		if n.Parent == "" {
			t.members = append(t.members, n.ID)
		}
		t.nodes[n.ID] = n
	}
	return t
}

// Root returns the member that gets what goes to root now, or an empty ID for an empty tree. A room with one member has the
// same root every time. Ask IsMember whether a session may do what root may.
func (t Tree) Root() contract.SessionID { return t.OtherMember("") }

// OtherMember is Root without one member.
func (t Tree) OtherMember(except contract.SessionID) contract.SessionID {
	for _, id := range t.members {
		if id != except {
			return id
		}
	}
	return ""
}

// Boss is who a session reports to: its parent, or for a council member another one. A lone root has none.
func (t Tree) Boss(id contract.SessionID) contract.SessionID {
	if t.IsMember(id) {
		return t.OtherMember(id)
	}
	return t.nodes[id].Parent
}

// IsMember reports whether a session runs the room, alone or with others.
func (t Tree) IsMember(id contract.SessionID) bool { return id != "" && slices.Contains(t.members, id) }

// Has reports whether a session is open in the room.
func (t Tree) Has(id contract.SessionID) bool { _, ok := t.nodes[id]; return ok }

// Council reports whether several members run the room.
func (t Tree) Council() bool { return len(t.members) > 1 }

// Manages reports whether a may steer, move or close b: a is above b, or a member and b in the crew.
func (t Tree) Manages(a, b contract.SessionID) bool {
	node, ok := t.nodes[b]
	return t.Above(a, b) || ok && node.Parent != "" && t.IsMember(a)
}

// Answers returns the member that answers for a session's job, at the top of its chain, or another one while that member
// can't receive. It is empty when no member of a council can.
func (t Tree) Answers(id contract.SessionID) contract.SessionID {
	for t.nodes[id].Parent != "" {
		id = t.nodes[id].Parent
	}
	if t.nodes[id].Down {
		id = t.Root()
	}
	if t.nodes[id].Down {
		return ""
	}
	return id
}

// Parent names a session's parent, or nothing for a member.
func (t Tree) Parent(id contract.SessionID) contract.SessionID { return t.nodes[id].Parent }

// Depth returns the depth of a session, with root at 1.
func (t Tree) Depth(id contract.SessionID) int {
	depth := 0
	for n, ok := t.nodes[id]; ok; n, ok = t.nodes[n.Parent] {
		depth++
	}
	return depth
}

// ParentFor picks the parent for a session start. A session caller gets itself
// by default, or a requested parent that is itself or below it; any other is
// refused. An owner gets the requested parent, defaulting to root.
func (t Tree) ParentFor(caller contract.Principal, requested contract.SessionID) (contract.SessionID, error) {
	if len(t.members) == 0 {
		return "", errors.New("room has no root")
	}
	if caller.Kind == contract.PrincipalSession {
		switch {
		case requested == "":
			return caller.Session, nil
		case requested == caller.Session || t.Manages(caller.Session, requested):
			return requested, nil
		}
		return "", errors.New("parent must be you or a session under you")
	}
	if requested == "" {
		requested = t.Root()
	}
	if _, ok := t.nodes[requested]; !ok {
		return "", errors.New("parent is not in the room tree")
	}
	return requested, nil
}

// Above reports strict ancestry; a session is not above itself.
func (t Tree) Above(a, b contract.SessionID) bool {
	for n, ok := t.nodes[b]; ok && n.Parent != ""; n, ok = t.nodes[n.Parent] {
		if n.Parent == a {
			return true
		}
	}
	return false
}

func (t Tree) CanManage(caller contract.Principal, target contract.SessionID) bool {
	_, exists := t.nodes[target]
	return exists && (caller.Kind == contract.PrincipalOwner || caller.Kind == contract.PrincipalSession && t.Manages(caller.Session, target))
}

func (t Tree) HoldsGoals(s contract.SessionID) bool {
	n, exists := t.nodes[s]
	return exists && n.Parent != ""
}

// CanTend reports whether caller may work on a goal held by holder: the owner, the holder, anyone above it, and a member for a goal with no holder.
func (t Tree) CanTend(caller contract.Principal, holder contract.SessionID) bool {
	switch {
	case caller.Kind == contract.PrincipalOwner:
		return true
	case caller.Kind != contract.PrincipalSession:
		return false
	case holder == "":
		return t.IsMember(caller.Session)
	}
	return caller.Session == holder || t.Manages(caller.Session, holder)
}

// CloseOrder returns a subtree deepest first, with a stable order at each depth.
func (t Tree) CloseOrder(s contract.SessionID) ([]contract.SessionID, error) {
	if _, ok := t.nodes[s]; !ok {
		return nil, errors.New("session is not in the room tree")
	}
	if t.IsMember(s) {
		return nil, errors.New("root cannot close")
	}
	type member struct {
		id    contract.SessionID
		depth int
	}
	var members []member
	for id := range t.nodes {
		depth := 0
		for n := t.nodes[id]; n.ID != s && n.Parent != ""; n = t.nodes[n.Parent] {
			depth++
		}
		if id == s || t.Above(s, id) {
			members = append(members, member{id, depth})
		}
	}
	sort.Slice(members, func(i, j int) bool {
		if members[i].depth != members[j].depth {
			return members[i].depth > members[j].depth
		}
		return members[i].id < members[j].id
	})
	out := make([]contract.SessionID, 0, len(members))
	for _, m := range members {
		out = append(out, m.id)
	}
	return out, nil
}

// CheckMove rejects moving root, cycles and another room.
func (t Tree) CheckMove(s, parent contract.SessionID) error {
	_, ok := t.nodes[s]
	if !ok || t.IsMember(s) {
		return errors.New("root or unknown session cannot move")
	}
	_, ok = t.nodes[parent]
	if !ok {
		return errors.New("parent is not in the room tree")
	}
	if parent == s || t.Above(s, parent) {
		return errors.New("move would make a cycle")
	}
	return nil
}
