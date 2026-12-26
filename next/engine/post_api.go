package engine

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/room"
)

// postFile finds a blob for a post in a room. A session uses only what its room holds. The owner can forward a blob from
// another room, which hard-links it here: a blob never changes, so each room keeps its own link and neither depends on the other.
func (s *Service) postFile(ctx context.Context, caller contract.Principal, room contract.RoomID, hash string) (os.FileInfo, *contract.Error) {
	path := s.layout.File(room, hash)
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		from, found := s.layout.FindFile(hash)
		if !found {
			return nil, invalid("attachment not found")
		}
		if caller.Kind != contract.PrincipalOwner {
			return nil, forbidden()
		}
		err = s.roomWrite(ctx, room, func() error {
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
			if err := os.Link(from, path); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			return nil
		})
		if errors.Is(err, os.ErrNotExist) {
			return nil, invalid("attachment not found")
		}
		if err != nil {
			return nil, failure(err)
		}
		info, err = os.Stat(path)
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, invalid("attachment not found")
	}
	return info, nil
}

func (s *Service) Post(ctx context.Context, caller contract.Principal, req contract.PostRequest) (contract.PostResponse, *contract.Error) {
	posts, sent, problem := s.preparePost(ctx, caller, req)
	if problem != nil || sent.Event != "" {
		return sent, problem
	}
	id, seq, err := s.store.PostAll(ctx, posts)
	if problem := chainProblem(err); problem != nil {
		return sent, problem
	}
	if errors.Is(err, store.ErrNotFound) && slices.ContainsFunc(posts, func(p store.NewPost) bool { return p.Event.Body.(contract.PostCreated).Source != nil }) {
		return sent, &contract.Error{Code: contract.ErrNotFound, Message: "that room has no open root to receive the post"}
	}
	if err != nil {
		return sent, failure(err)
	}
	return contract.PostResponse{Event: id, Seq: seq}, nil
}

// preparePost checks a post and says whom it goes to. A session's post that names other rooms is one post for each of them,
// with the one in its own room last, and nothing is stored before all of them are checked. sent is the first post when this
// is a repeat of it.
func (s *Service) preparePost(ctx context.Context, caller contract.Principal, req contract.PostRequest) (posts []store.NewPost, sent contract.PostResponse, _ *contract.Error) {
	// A list shows a name with its spaces, and an agent may copy it from there.
	req.Mentions = slices.Clone(req.Mentions)
	for i, name := range req.Mentions {
		req.Mentions[i] = contract.MentionName(name)
	}
	var source *contract.PostSource
	if caller.Kind == contract.PrincipalSession {
		session, err := s.store.Session(ctx, caller.Session)
		if err != nil {
			return nil, sent, failure(err)
		}
		// A repeat answers from the first post, whichever room it went to, before its names are read again.
		if req.ClientID != "" {
			id, seq, found, err := s.store.PostBySession(ctx, caller.Session, req.ClientID)
			if err != nil {
				return nil, sent, failure(err)
			}
			if found {
				return nil, contract.PostResponse{Event: id, Seq: seq}, nil
			}
		}
		// A room is named by its ID or its name; the name resolves here, once, so a cross-room post to "dyna" reaches it.
		if req.Room != "" && req.Room != session.Room {
			if err := s.store.RoomExists(ctx, req.Room); errors.Is(err, store.ErrNotFound) {
				id, err := s.store.RoomByName(ctx, contract.RoomName(req.Room))
				if errors.Is(err, store.ErrNotFound) {
					return nil, sent, &contract.Error{Code: contract.ErrNotFound, Message: "room not found: give its room ID (room_…) or its name"}
				}
				if err != nil {
					return nil, sent, failure(err)
				}
				req.Room = id
			} else if err != nil {
				return nil, sent, failure(err)
			}
		}
		if session.Room != req.Room {
			tree, err := s.store.RoomTree(ctx, session.Room)
			if err != nil {
				return nil, sent, failure(err)
			}
			if !tree.IsMember(caller.Session) {
				return nil, sent, &contract.Error{Code: contract.ErrForbidden, Message: "only a member of your room's council can post to another room; report it up with dyna post --mention parent"}
			}
			if len(req.Attachments) != 0 || len(req.Data) != 0 {
				return nil, sent, &contract.Error{Code: contract.ErrCrossRoomAttachment, Message: "cross-room posts cannot carry attachments"}
			}
			if len(req.Mentions) == 0 {
				req.Mentions = []string{"root"}
			}
			if strings.TrimSpace(req.Text) == "" || len(req.Mentions) != 1 || (req.Mentions[0] != "root" && req.Mentions[0] != "@root") || req.Home.Session != "" || (req.Home.Kind != "" && req.Home.Kind != contract.ConversationFeed) || req.ReplyTo != "" || req.Forward != "" {
				return nil, sent, &contract.Error{Code: contract.ErrForbidden, Message: "a post to another room takes only text, and one free member there gets it: no other mention, home, reply or forward"}
			}
			source = &contract.PostSource{Room: session.Room}
		}
	} else if e := s.roomAccess(ctx, caller, req.Room); e != nil {
		return nil, sent, e
	} else if req.Room == "" {
		return nil, sent, invalid("room is required")
	} else if err := s.store.RoomExists(ctx, req.Room); errors.Is(err, store.ErrNotFound) {
		return nil, sent, &contract.Error{Code: contract.ErrNotFound, Message: "room not found"}
	} else if err != nil {
		return nil, sent, failure(err)
	}
	if caller.Kind == contract.PrincipalSession && source == nil {
		// An @name in the text works like a mention, but a DM names no one.
		if !req.Said && req.Home.Kind != contract.ConversationDM {
			session, err := s.store.Session(ctx, caller.Session)
			if err != nil {
				return nil, sent, failure(err)
			}
			mentions, user, err := s.named(ctx, session, req.Text)
			if err != nil {
				return nil, sent, failure(err)
			}
			for _, to := range mentions {
				req.Mentions = append(req.Mentions, to.name)
			}
			if user {
				req.Mentions = append(req.Mentions, "user")
			}
		}
		// The name of another room sends the whole post to its council.
		var here []string
		for _, name := range req.Mentions {
			to, err := s.roomNamed(ctx, req.Room, name)
			if err != nil {
				return nil, sent, failure(err)
			}
			if to == "" {
				here = append(here, name)
			} else if !slices.ContainsFunc(posts, func(p store.NewPost) bool { return p.Event.Room == to }) {
				there := req
				there.Room, there.Mentions = to, nil
				post, _, problem := s.preparePost(ctx, caller, there)
				if problem != nil {
					return nil, sent, problem
				}
				posts = append(posts, post...)
			}
		}
		if req.Mentions = here; len(posts) > 0 && len(here) == 0 {
			return posts, sent, nil
		}
		// A post that names no session goes to the user.
		req.Mentions = slices.DeleteFunc(req.Mentions, func(name string) bool { return strings.TrimPrefix(name, "@") == "user" })
	}
	if len(req.ToolCallID) > 4096 || (req.ToolCallID != "" && caller.Kind != contract.PrincipalSession) {
		return nil, sent, invalid("invalid tool call ID")
	}
	if len(req.ClientID) > 64 {
		return nil, sent, invalid("clientId is longer than 64 characters")
	}
	// A repeat answers from the first post, before anything that can change since then (a closed session, a removed file).
	if req.ClientID != "" {
		id, seq, found, err := s.store.PostByClientID(ctx, req.Room, caller, req.ClientID)
		if err != nil {
			return nil, sent, failure(err)
		}
		if found {
			return nil, contract.PostResponse{Event: id, Seq: seq}, nil
		}
	}
	if req.Forward != "" {
		var problem *contract.Error
		if req, problem = s.forwardQuote(ctx, caller, req); problem != nil {
			return nil, sent, problem
		}
	}
	// A post carries text, files or both.
	if strings.TrimSpace(req.Text) == "" && len(req.Attachments) == 0 && len(req.Data) == 0 {
		return nil, sent, invalid("post text or a file is required")
	}
	data, files, index, dataErr := s.preparePostData(ctx, req.Room, req.Data, req.Attachments)
	if dataErr != nil {
		var syntax *json.SyntaxError
		if errors.As(dataErr, &syntax) || errors.Is(dataErr, errPostDataUTF8) {
			return nil, sent, invalid(dataErr.Error())
		}
		return nil, sent, failure(dataErr)
	}
	req.Data, req.Attachments, req.DataAttachment = data, files, index
	if len(req.Attachments) > 16 {
		return nil, sent, invalid("too many attachments")
	}
	for i := range req.Attachments {
		file := &req.Attachments[i]
		media, _, mediaErr := mime.ParseMediaType(file.Media)
		if !validHash(file.SHA256) || file.Name == "" || len(file.Name) > 255 || mediaErr != nil {
			return nil, sent, invalid("invalid attachment")
		}
		info, problem := s.postFile(ctx, caller, req.Room, file.SHA256)
		if problem != nil {
			return nil, sent, problem
		}
		file.Bytes = info.Size()
		file.Media = media
	}
	// A session may name only its own DM. With no home, a post that names no one goes to the owner's conversation with it.
	if caller.Kind == contract.PrincipalSession && req.Home.Kind == contract.ConversationDM && req.Home.Session == "" {
		req.Home.Session = caller.Session
	}
	if caller.Kind == contract.PrincipalSession && req.Home.Kind == "" && len(req.Mentions) == 0 {
		home, err := s.store.OwnerConversation(ctx, caller.Session)
		if err != nil {
			return nil, sent, failure(err)
		}
		req.Home = home
	}
	if req.Home.Kind == "" {
		req.Home.Kind = contract.ConversationFeed
	}
	surface := contract.SurfaceFeed
	if req.Home.Kind == contract.ConversationDM {
		own := caller.Kind == contract.PrincipalOwner || (caller.Kind == contract.PrincipalSession && req.Home.Session == caller.Session)
		if !own || req.Home.Session == "" || len(req.Mentions) != 0 {
			return nil, sent, invalid("invalid DM")
		}
		session, err := s.store.Session(ctx, req.Home.Session)
		if err != nil {
			return nil, sent, failure(err)
		}
		if session.Room != req.Room {
			return nil, sent, invalid("DM session is in another room")
		}
		surface = contract.SurfaceDM
	} else if req.Home.Kind != contract.ConversationFeed || req.Home.Session != "" {
		return nil, sent, invalid(`invalid home: omit home and use mentions to message another session; home accepts only {kind: "feed"} or your own {kind: "dm"}`)
	}
	tree, err := s.store.RoomTree(ctx, req.Room)
	if err != nil {
		return nil, sent, failure(err)
	}
	var mentions []contract.Principal
	var rooms []contract.RoomID
	var recipients []room.Recipient
	groupOnly := make(map[contract.SessionID]bool)
	for _, name := range req.Mentions {
		if !strings.HasPrefix(name, "@") {
			name = "@" + name
		}
		address, err := room.ParseAddress(name)
		if err != nil {
			return nil, sent, invalid(err.Error())
		}
		// Another room is never in a session's chain of command. The store refuses any other session outside it.
		if caller.Kind == contract.PrincipalSession && address.Room != "" {
			err := s.store.OutsideChain(ctx, caller.Session)
			if problem := chainProblem(err); problem != nil {
				return nil, sent, problem
			}
			return nil, sent, failure(err)
		}
		names := make(map[string]contract.SessionID)
		if address.Kind == room.AddressName {
			targetRoom := req.Room
			if address.Room != "" {
				targetRoom, err = s.store.RoomByName(ctx, address.Room)
				if errors.Is(err, store.ErrNotFound) {
					return nil, sent, invalid("unknown room")
				}
				if err != nil {
					return nil, sent, failure(err)
				}
			}
			session, err := s.store.SessionByName(ctx, targetRoom, address.Name)
			if errors.Is(err, store.ErrNotFound) {
				// A session's ID names it too.
				session, err = s.store.Session(ctx, contract.SessionID(address.Name))
				if err == nil && session.Room != targetRoom {
					err = store.ErrNotFound
				}
			}
			if errors.Is(err, store.ErrNotFound) && address.Room == "" && caller.Kind == contract.PrincipalOwner {
				other, problem := s.otherRoom(ctx, req.Room, address.Name)
				if problem != nil {
					return nil, sent, failure(problem)
				}
				if other != "" {
					rooms = append(rooms, other)
					session, err = s.store.SessionByName(ctx, other, "council")
				}
			}
			if errors.Is(err, store.ErrNotFound) {
				return nil, sent, invalid("no open session named " + address.Name + " in this room; it may have closed, and session list shows the room's sessions")
			}
			if err != nil {
				return nil, sent, failure(err)
			}
			names[address.Name] = session.ID
		}
		ids, group := tree.Resolve(caller.Session, address, names)
		explicit := !group || (caller.Kind == contract.PrincipalOwner && (address.Kind == room.AddressEveryone || address.Kind == room.AddressCouncil))
		for _, target := range ids {
			recipients = append(recipients, room.Recipient{Session: target, Explicit: explicit})
			if _, seen := groupOnly[target]; !seen {
				mentions = append(mentions, contract.Principal{Kind: contract.PrincipalSession, Session: target})
				groupOnly[target] = group
			} else if !group {
				groupOnly[target] = false
			}
		}
	}
	if caller.Kind == contract.PrincipalOwner && surface == contract.SurfaceFeed && len(req.Mentions) == 0 && tree.Council() {
		to, err := s.councilReader(ctx, tree, req)
		if err != nil {
			return nil, sent, failure(err)
		}
		recipients = append(recipients, room.Recipient{Session: to, Explicit: true})
	}
	council := ""
	if caller.Kind == contract.PrincipalOwner && len(recipients) == 1 && tree.Council() && tree.IsMember(recipients[0].Session) {
		if council, err = s.store.CouncilHistory(ctx, req.Room, recipients[0].Session); err != nil {
			return nil, sent, failure(err)
		}
	}
	if surface == contract.SurfaceDM {
		recipients = append(recipients, room.Recipient{Session: req.Home.Session, Explicit: true})
	}
	event, err := s.event(req.Room, caller, contract.PostCreated{Spoken: req.Spoken, Source: source, Text: req.Text, Data: req.Data, DataAttachment: req.DataAttachment, Mentions: mentions, Rooms: rooms, Home: req.Home, ReplyTo: req.ReplyTo, Attachments: req.Attachments, ClientID: req.ClientID, ToolCallID: req.ToolCallID, Context: req.Context, Council: council})
	if err != nil {
		return nil, sent, failure(err)
	}
	deliveries := tree.Deliveries(room.DeliveryInput{Event: event, Surface: surface, Recipients: recipients, HasMentions: len(req.Mentions) > 0, Home: req.Home, ReplyTo: req.ReplyTo})
	return append(posts, store.NewPost{Event: event, Deliveries: deliveries, GroupOnly: groupOnly}), sent, nil
}

// councilReader is who gets the owner's feed post that names nobody, in a room with several members: the author of the post
// it replies to, else the member that got the owner's last request, else the one the picker gives.
func (s *Service) councilReader(ctx context.Context, tree room.Tree, req contract.PostRequest) (contract.SessionID, error) {
	if req.ReplyTo != "" {
		author, err := s.store.EventAuthor(ctx, req.Room, req.ReplyTo)
		if err != nil {
			return "", err
		}
		if tree.Has(author) {
			return author, nil
		}
	}
	last, err := s.store.FollowUp(ctx, req.Room)
	if last == "" {
		last = tree.Root()
	}
	return last, err
}

// chainProblem answers a refusal from the store's chain of command, and is nil for any other error.
func chainProblem(err error) *contract.Error {
	var chain *store.ChainError
	if errors.As(err, &chain) {
		return &contract.Error{Code: contract.ErrForbidden, Message: chain.Message}
	}
	return nil
}

func (s *Service) EventsList(ctx context.Context, caller contract.Principal, req contract.EventsListRequest) (contract.EventsListResponse, *contract.Error) {
	if e := s.roomAccess(ctx, caller, req.Room); e != nil {
		return contract.EventsListResponse{}, e
	}
	if len(req.ReceiptSeqs) > 0 {
		if len(req.ReceiptSeqs) > 100 || req.Event != "" || req.Home != nil || req.AfterSeq != 0 || req.BeforeSeq != 0 || len(req.Types) > 0 {
			return contract.EventsListResponse{}, invalid("invalid receipt lookup")
		}
		// roomAccess above established this room for a session caller. Authorize
		// historical recipients by their durable room, never the live Session API.
		var recipientRoom contract.RoomID
		if caller.Kind != contract.PrincipalOwner {
			recipientRoom = req.Room
		}
		receipts := map[int64][]contract.PostReceipt{}
		for _, seq := range req.ReceiptSeqs {
			event, err := s.store.Event(ctx, seq)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return contract.EventsListResponse{}, failure(err)
			}
			body, ok := event.Body.(contract.PostCreated)
			if !ok || event.Room != req.Room || body.Home.Kind != contract.ConversationFeed {
				continue
			}
			entries, err := s.store.PostReceipts(ctx, seq, recipientRoom, s.now())
			if err != nil {
				return contract.EventsListResponse{}, failure(err)
			}
			if len(entries) > 0 {
				receipts[seq] = append(receipts[seq], entries...)
			}
		}
		return contract.EventsListResponse{Receipts: receipts}, nil
	}
	if req.Limit == 0 {
		req.Limit = 100
	}
	if req.Limit < 0 || req.AfterSeq < 0 || req.BeforeSeq < 0 || (req.BeforeSeq > 0 && req.AfterSeq > 0) {
		return contract.EventsListResponse{}, invalid("invalid event range")
	}
	var dm contract.SessionID
	if req.Home != nil {
		if req.Home.Kind != contract.ConversationDM || req.Home.Session == "" {
			return contract.EventsListResponse{}, invalid("home must be a DM")
		}
		dm = req.Home.Session
	}
	var events []contract.Event
	var err error
	hideRootOnly := false
	if caller.Kind == contract.PrincipalSession {
		session, err := s.store.Session(ctx, caller.Session)
		if err != nil {
			return contract.EventsListResponse{}, failure(err)
		}
		hideRootOnly = !session.Root
	}
	if req.Event != "" {
		if req.AfterSeq != 0 || req.BeforeSeq != 0 || req.Home != nil || len(req.Types) != 0 {
			return contract.EventsListResponse{}, invalid("event lookup cannot have filters")
		}
		var event contract.Event
		event, err = s.store.EventInRoom(ctx, req.Room, req.Event)
		if err == nil {
			events = append(events, event)
		} else if errors.Is(err, store.ErrNotFound) {
			err = nil
		}
	} else {
		events, err = s.store.EventsPage(ctx, req.Room, req.AfterSeq, req.BeforeSeq, req.Limit, req.Types, dm)
	}
	if err != nil {
		return contract.EventsListResponse{}, failure(err)
	}
	next := req.AfterSeq
	if len(events) > 0 {
		next = events[len(events)-1].Seq
	}
	// A request for a root-only add-on names its source, URL or command. The cursor above still passes it.
	if hideRootOnly {
		events = slices.DeleteFunc(events, func(event contract.Event) bool {
			requested, ok := event.Body.(contract.OpRequested)
			return ok && requested.Card.RootOnly
		})
	}
	// Names of the sessions this page names, so that posts and events of closed sessions keep their authors.
	named := map[contract.SessionID]bool{}
	for _, event := range events {
		named[event.From.Session] = true
		switch body := event.Body.(type) {
		case contract.SessionStarted:
			named[body.Session] = true
		case contract.SessionClosed:
			named[body.Session] = true
		case contract.TurnStarted:
			named[body.Session] = true
		case contract.TurnEnded:
			named[body.Session] = true
		case contract.ShellJobEnded:
			named[body.Session] = true
		case contract.BoxChanged:
			named[body.Session] = true
		case contract.PrOpened:
			named[body.Session] = true
		case contract.PrChanged:
			named[body.Session] = true
		case contract.IssueChanged:
			named[body.Session] = true
		case contract.OpRequested:
			named[body.By.Session] = true
			if body.Decider != "" {
				named[body.Decider] = true
			}
		case contract.QuestionAnswered:
			named[body.Session] = true
		case contract.QuestionWithdrawn:
			named[body.Session] = true
		}
	}
	delete(named, "")
	names, err := s.store.SessionNames(ctx, slices.Collect(maps.Keys(named)))
	if err != nil {
		return contract.EventsListResponse{}, failure(err)
	}
	return contract.EventsListResponse{Events: events, Next: next, Names: names}, nil
}
