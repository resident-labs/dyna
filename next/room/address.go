package room

import (
	"errors"
	"sort"
	"strings"

	"github.com/resident-labs/dyna/contract"
)

type AddressKind string

const (
	AddressName     AddressKind = "name"
	AddressParent   AddressKind = "parent"
	AddressChildren AddressKind = "children"
	AddressSiblings AddressKind = "siblings"
	AddressEveryone AddressKind = "everyone"
	AddressRoot     AddressKind = "root"
	AddressCouncil  AddressKind = "council-all"
)

type Address struct {
	Kind AddressKind
	Room contract.RoomName
	Name string
}

func ParseAddress(s string) (Address, error) {
	if !strings.HasPrefix(s, "@") || len(s) < 2 {
		return Address{}, errors.New("invalid address")
	}
	s = s[1:]
	if strings.ContainsAny(s, " \t\n@") {
		return Address{}, errors.New("invalid address")
	}
	if room, name, ok := strings.Cut(s, ":"); ok {
		if room == "" || name == "" || strings.Contains(name, ":") {
			return Address{}, errors.New("invalid address")
		}
		return Address{Kind: AddressName, Room: contract.RoomName(room), Name: name}, nil
	}
	switch s {
	case "parent":
		return Address{Kind: AddressParent}, nil
	case "children":
		return Address{Kind: AddressChildren}, nil
	case "siblings":
		return Address{Kind: AddressSiblings}, nil
	case "everyone":
		return Address{Kind: AddressEveryone}, nil
	case "root", "council":
		return Address{Kind: AddressRoot}, nil
	case "council-all":
		return Address{Kind: AddressCouncil}, nil
	default:
		return Address{Kind: AddressName, Name: s}, nil
	}
}

// Resolve uses names loaded by the engine for the address's room.
func (t Tree) Resolve(from contract.SessionID, address Address, names map[string]contract.SessionID) ([]contract.SessionID, bool) {
	group := address.Kind == AddressEveryone || address.Kind == AddressCouncil || address.Kind == AddressChildren || address.Kind == AddressSiblings
	var result []contract.SessionID
	switch address.Kind {
	case AddressName:
		if id := names[address.Name]; id != "" {
			result = append(result, id)
		}
	case AddressRoot:
		// A member that asks for the council means one of the others.
		if id := t.OtherMember(from); id != "" {
			result = append(result, id)
		} else if t.IsMember(from) {
			result = append(result, from)
		}
	case AddressParent:
		if n, ok := t.nodes[from]; ok && n.Parent != "" {
			result = append(result, n.Parent)
		}
	case AddressEveryone, AddressCouncil:
		for id := range t.nodes {
			if id != from && (address.Kind == AddressEveryone || t.IsMember(id)) {
				result = append(result, id)
			}
		}
	case AddressChildren, AddressSiblings:
		n, ok := t.nodes[from]
		if !ok {
			break
		}
		for id, node := range t.nodes {
			if id != from && ((address.Kind == AddressChildren && node.Parent == from) || (address.Kind == AddressSiblings && node.Parent == n.Parent)) {
				result = append(result, id)
			}
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result, group
}
