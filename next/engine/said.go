package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/room"
)

// said is a message an agent finished, or an input it read, as its transcript records them. Every harness writes a message
// there only once it is complete.
type said struct {
	start   int64
	id      string
	text    string
	working bool // the message calls a tool, so the turn goes on after it
	input   bool
}

// parseSaid reads one transcript record. A message that failed, was stopped or was cut off is not one the agent finished.
func parseSaid(line []byte) (said, bool) {
	var entry struct {
		Type, ID string
		Message  struct {
			Role, StopReason string
			Content          json.RawMessage
		}
	}
	if json.Unmarshal(line, &entry) != nil || entry.Type != "message" {
		return said{}, false
	}
	m := said{id: entry.ID, input: entry.Message.Role == "user"}
	if m.input {
		return m, true
	}
	var blocks []struct{ Type, Text string }
	if entry.Message.Role != "assistant" || slices.Contains([]string{"error", "aborted", "length"}, entry.Message.StopReason) || json.Unmarshal(entry.Message.Content, &blocks) != nil {
		return said{}, false
	}
	for _, block := range blocks {
		if block.Type == "text" {
			m.text = acp.JoinReply(m.text, block.Text)
		}
		m.working = m.working || block.Type == "toolCall"
	}
	return m, m.text != "" || m.working
}

// unsent is a message that may be its turn's last, which goes out with the turn's end.
type unsent struct {
	path string
	turn contract.TurnID
	said said
}

// next sends what m shows to be a message in the middle of a turn: m itself when it calls a tool, and the one held before
// it, since the turn went on. Any other m is held.
func (u *unsent) next(turn contract.TurnID, m said, send func(said)) {
	if u.turn == turn && u.said.text != "" {
		send(u.said)
	}
	*u = unsent{turn: turn}
	switch {
	case m.input:
	case m.working:
		send(m)
	default:
		u.said = m
	}
}

// deliverSaid sends the messages a transcript append completed to the agents they name. Only the open turn's count, so a
// transcript sent again wakes nobody. What fails here is sent when the turn ends. The caller holds transcriptMu.
func (s *Service) deliverSaid(ctx context.Context, session store.Session, path string, messages []said) error {
	if len(messages) == 0 {
		return nil
	}
	turn, err := s.store.OpenTurn(ctx, session.ID)
	if err != nil || turn == "" {
		return err
	}
	ranges, err := s.store.TranscriptTurnRanges(ctx, session.ID, turn)
	if err != nil {
		return err
	}
	if s.unsent == nil {
		s.unsent = map[contract.SessionID]*unsent{}
	}
	held := s.unsent[session.ID]
	if held == nil {
		held = &unsent{}
		s.unsent[session.ID] = held
	}
	for _, m := range messages {
		if slices.ContainsFunc(ranges, func(r store.TranscriptTurnRange) bool {
			return r.Path == path && r.Start <= m.start && (r.End == nil || m.start < *r.End)
		}) {
			held.next(turn, m, func(m said) { s.say(ctx, session, turn, m) })
			held.path = path
		}
	}
	return nil
}

// finishSaid sends what the ending turn said and deliverSaid could not, such as over an engine restart, and returns the
// turn's last message. Each message is posted once, whoever sends it.
func (s *Service) finishSaid(ctx context.Context, session store.Session, turn contract.TurnID) (string, error) {
	if open, err := s.store.OpenTurn(ctx, session.ID); err != nil || open != turn {
		return "", err
	}
	ranges, err := s.store.TranscriptTurnRanges(ctx, session.ID, turn)
	if err != nil {
		return "", err
	}
	var held unsent
	for _, r := range ranges {
		if strings.HasPrefix(r.Path, agentsFolder) {
			continue
		}
		end, err := s.store.TranscriptOffset(ctx, session.ID, r.Path)
		if err != nil {
			return "", err
		}
		if r.End != nil {
			end = *r.End
		}
		file, err := os.Open(filepath.Join(s.layout.Transcripts(session.Room, session.ID), r.Path))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		reader := bufio.NewReader(io.NewSectionReader(file, r.Start, end-r.Start))
		for err == nil {
			var line []byte
			line, err = reader.ReadBytes('\n')
			if err != nil {
				break
			}
			if !bytes.Contains(line, []byte(`"assistant"`)) && !bytes.Contains(line, []byte(`"user"`)) {
				continue
			}
			if m, ok := parseSaid(line); ok {
				held.next(turn, m, func(m said) { s.say(ctx, session, turn, m) })
			}
		}
		file.Close()
		if err != io.EOF {
			return "", err
		}
	}
	return held.said.text, nil
}

// say posts a message to the agents it names, as dyna post would. Its place in the transcript is the post's client ID.
func (s *Service) say(ctx context.Context, session store.Session, turn contract.TurnID, m said) {
	if m.text == "" {
		return
	}
	shown, err := s.store.MessageShown(ctx, session.ID, turn, m.id)
	if err != nil {
		log.Printf("check message %s of %s: %v", m.id, session.ID, err)
		return
	}
	if shown {
		return
	}
	mentions, user, err := s.reached(ctx, session, turn, m.text)
	if err != nil {
		log.Printf("message %s of %s: %v", m.id, session.ID, err)
		return
	}
	if len(mentions) == 0 && !user {
		// Only completed intermediate messages get here. The ordinary feed
		// already has addressed posts and the turn's final reply.
		if err := s.store.RecordCommentary(ctx, session, turn, m.id, m.text, s.now()); err != nil {
			log.Printf("commentary %s of %s: %v", m.id, session.ID, err)
		}
		return
	}
	var names []string
	for _, to := range mentions {
		names = append(names, to.name)
	}
	if user {
		names = append(names, "user")
	}
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: session.ID}
	if _, problem := s.Post(ctx, caller, contract.PostRequest{Room: session.Room, Text: m.text, Mentions: names, ClientID: store.SaidPrefix + string(turn) + ":" + m.id, Said: true}); problem != nil {
		log.Printf("message %s of %s: %s", m.id, session.ID, problem.Message)
	}
}

// mention is a name in a text and the other sessions it stands for, or the other room whose council gets the text.
type mention struct {
	name     string
	sessions []contract.SessionID
	room     contract.RoomID
	own      bool // the name is one session's own, not a group's
}

// named finds whom text names, and whether it names the user. A name nobody has is plain text.
func (s *Service) named(ctx context.Context, session store.Session, text string) (mentions []mention, user bool, err error) {
	written := room.MentionNames(text)
	if len(written) == 0 {
		return nil, false, nil
	}
	tree, err := s.store.RoomTree(ctx, session.Room)
	if err != nil {
		return nil, false, err
	}
	for _, name := range written {
		// A final dot can belong to the name itself.
		for _, name := range slices.Compact([]string{name, strings.TrimRight(name, ".,;:!?")}) {
			if name == "user" {
				user = true
				break
			}
			address, err := room.ParseAddress("@" + name)
			if err != nil {
				continue
			}
			ids := map[string]contract.SessionID{}
			var other contract.RoomID
			if address.Room != "" {
				if other, err = s.otherRoom(ctx, session.Room, address); err != nil {
					return nil, false, err
				}
			} else if address.Kind == room.AddressName {
				found, err := s.store.SessionByName(ctx, session.Room, name)
				if errors.Is(err, store.ErrNotFound) {
					found, err = s.store.Session(ctx, contract.SessionID(name))
				}
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return nil, false, err
				}
				if tree.Has(found.ID) {
					ids[name] = found.ID
				} else if other, err = s.otherRoom(ctx, session.Room, address); err != nil {
					return nil, false, err
				}
			}
			sessions, group := tree.Resolve(session.ID, address, ids)
			sessions = slices.DeleteFunc(sessions, func(id contract.SessionID) bool { return id == session.ID })
			if len(sessions) == 0 && other == "" {
				continue
			}
			if !slices.ContainsFunc(mentions, func(m mention) bool { return m.name == name || other != "" && m.room == other }) {
				mentions = append(mentions, mention{name, sessions, other, !group})
			}
			break
		}
	}
	return mentions, user, nil
}

// otherRoom is the other open room that address means, or nothing. ROOM:root is how rooms were listed before, and any other
// name after a colon can be a time, a port or a path. For a name alone the caller has found no open session here. One that
// closed within a day still keeps it, so that a message meant for it never leaves the room.
func (s *Service) otherRoom(ctx context.Context, own contract.RoomID, address room.Address) (contract.RoomID, error) {
	name := address.Room
	if name == "" {
		if had, err := s.store.HadName(ctx, own, address.Name, s.now().Add(-24*time.Hour)); err != nil || had {
			return "", err
		}
		name = contract.RoomName(address.Name)
	} else if address.Name != "root" {
		return "", nil
	}
	id, err := s.store.RoomByName(ctx, name)
	if errors.Is(err, store.ErrNotFound) || id == own {
		return "", nil
	}
	return id, err
}

// roomNamed is the other room that a whole mention names, or nothing.
func (s *Service) roomNamed(ctx context.Context, own contract.RoomID, mention string) (contract.RoomID, error) {
	address, err := room.ParseAddress("@" + strings.TrimPrefix(mention, "@"))
	if err != nil || address.Kind != room.AddressName {
		return "", nil
	}
	if address.Room != "" {
		return s.otherRoom(ctx, own, address)
	}
	if _, err := s.store.SessionByName(ctx, own, address.Name); !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if _, err := s.store.Session(ctx, contract.SessionID(address.Name)); !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	return s.otherRoom(ctx, own, address)
}

// reached is whom a message of a turn goes to. A turn that reads Discord names nobody: its text answers people outside, whose
// words it may repeat. A name outside the agent's chain of command gets a notice, one in a turn, which starts no turn.
func (s *Service) reached(ctx context.Context, session store.Session, turn contract.TurnID, text string) ([]mention, bool, error) {
	mentions, user, err := s.named(ctx, session, text)
	if err != nil || len(mentions) == 0 && !user {
		return nil, false, err
	}
	if discord, err := s.store.DiscordTurnInputs(ctx, session.ID); err != nil || len(discord) > 0 {
		return nil, false, err
	}
	var reached []mention
	var refused []string
	for _, to := range mentions {
		// Only a member writes to another room.
		ok := to.room == "" || session.Root
		for _, id := range to.sessions {
			reach, err := s.store.Reaches(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: session.ID}, id)
			if err != nil {
				return nil, false, err
			}
			ok = ok && reach
		}
		if ok {
			reached = append(reached, to)
		} else {
			refused = append(refused, "@"+to.name)
		}
	}
	if len(refused) == 0 {
		return reached, user, nil
	}
	notice := "Your message didn't go to " + strings.Join(refused, " and ") + ": " + s.store.OutsideChain(ctx, session.ID).Error()
	event, err := s.engineEvent(session.Room, contract.SessionNotice{Session: session.ID, Text: notice, ClientID: "unreached:" + string(turn)})
	if err != nil {
		return nil, false, err
	}
	return reached, user, s.store.SendSessionNotice(ctx, event, session.ID)
}

// namedReplies are the replies that take a turn's last message also to whom it names.
func (s *Service) namedReplies(ctx context.Context, session store.Session, turn contract.TurnID, last string) ([]contract.FinalReply, error) {
	mentions, user, err := s.reached(ctx, session, turn, last)
	if err != nil {
		return nil, err
	}
	var replies []contract.FinalReply
	var rooms []string
	for _, to := range mentions {
		if to.room != "" {
			rooms = append(rooms, to.name)
		}
		for _, id := range to.sessions {
			replies = append(replies, contract.FinalReply{Reply: contract.ReplyChannel{Kind: contract.ReplyFinal, Target: contract.Principal{Kind: contract.PrincipalSession, Session: id}, Home: contract.Conversation{Kind: contract.ConversationFeed}}, Asks: to.own})
		}
	}
	if len(rooms) > 0 {
		caller := contract.Principal{Kind: contract.PrincipalSession, Session: session.ID}
		if _, problem := s.Post(ctx, caller, contract.PostRequest{Room: session.Room, Text: last, Mentions: rooms, ClientID: store.SaidPrefix + string(turn) + ":last", Said: true}); problem != nil {
			log.Printf("last message of %s to %v: %s", session.ID, rooms, problem.Message)
		}
	}
	if user {
		home, err := s.store.OwnerConversation(ctx, session.ID)
		if err != nil {
			return nil, err
		}
		replies = append(replies, contract.FinalReply{Reply: contract.ReplyChannel{Kind: contract.ReplyFinal, Target: contract.Principal{Kind: contract.PrincipalOwner}, Home: home}})
	}
	return replies, nil
}
