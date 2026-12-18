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
func (s *Service) postFile(ctx context.Context, caller contract.Principal, room contract.RoomID, hash, missing string) (os.FileInfo, *contract.Error) {
	path := s.layout.File(room, hash)
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		from, found := s.layout.FindFile(hash)
		if !found {
			return nil, invalid(missing)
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
			return nil, invalid(missing)
		}
		if err != nil {
			return nil, failure(err)
		}
		info, err = os.Stat(path)
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, invalid(missing)
	}
	return info, nil
}

func (s *Service) Post(ctx context.Context, caller contract.Principal, req contract.PostRequest) (contract.PostResponse, *contract.Error) {
	var source *contract.PostSource
	var activeEndTurn contract.TurnID
	if caller.Kind == contract.PrincipalSession {
		session, err := s.store.Session(ctx, caller.Session)
		if err != nil {
			return contract.PostResponse{}, failure(err)
		}
		// A room is named by its ID or its name; the name resolves here, once, so a cross-room post to "dyna" reaches it.
		if req.Room != "" && req.Room != session.Room {
			if err := s.store.RoomExists(ctx, req.Room); errors.Is(err, store.ErrNotFound) {
				id, err := s.store.RoomByName(ctx, contract.RoomName(req.Room))
				if errors.Is(err, store.ErrNotFound) {
					return contract.PostResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "room not found: give its room ID (room_…) or its name"}
				}
				if err != nil {
					return contract.PostResponse{}, failure(err)
				}
				req.Room = id
			} else if err != nil {
				return contract.PostResponse{}, failure(err)
			}
		}
		if session.Room != req.Room {
			if req.EndTurn {
				return contract.PostResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "cross-room posts cannot end a turn"}
			}
			tree, err := s.store.RoomTree(ctx, session.Room)
			if err != nil {
				return contract.PostResponse{}, failure(err)
			}
			if tree.Root() != caller.Session {
				return contract.PostResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "only your room's root can post to another room; report it up with dyna post --mention parent"}
			}
			if len(req.Attachments) != 0 || len(req.Data) != 0 {
				return contract.PostResponse{}, &contract.Error{Code: contract.ErrCrossRoomAttachment, Message: "cross-room posts cannot carry attachments"}
			}
			if len(req.Mentions) == 0 {
				req.Mentions = []string{"root"}
			}
			if strings.TrimSpace(req.Text) == "" || len(req.Mentions) != 1 || (req.Mentions[0] != "root" && req.Mentions[0] != "@root") || req.Home.Session != "" || (req.Home.Kind != "" && req.Home.Kind != contract.ConversationFeed) || req.ReplyTo != "" || req.VisualUpdate != "" || req.VisualReply != "" || req.Forward != "" {
				return contract.PostResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "a post to another room takes text and mentions [\"root\"] only: no home, reply, visual or forward"}
			}
			source = &contract.PostSource{Room: session.Room}
		} else if req.EndTurn {
			if session.Turn == "" {
				return contract.PostResponse{}, invalid("no active turn to end")
			}
			served, err := s.store.TurnHarness(ctx, caller.Session, session.Turn)
			if err != nil {
				return contract.PostResponse{}, failure(err)
			}
			if served == "" && s.profiles != nil {
				served = s.profiles.Harness(session.Profile)
			}
			// Only PiG enforces turn termination on a CLI post result; refuse before posting on harnesses that cannot.
			if served != contract.HarnessPig {
				return contract.PostResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "post --end-turn is only supported on PiG turns; send a normal post without --end-turn"}
			}
			activeEndTurn = session.Turn
		}
	} else if e := s.roomAccess(ctx, caller, req.Room); e != nil {
		return contract.PostResponse{}, e
	} else if req.Room == "" {
		return contract.PostResponse{}, invalid("room is required")
	} else if err := s.store.RoomExists(ctx, req.Room); errors.Is(err, store.ErrNotFound) {
		return contract.PostResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "room not found"}
	} else if err != nil {
		return contract.PostResponse{}, failure(err)
	}
	if len(req.ToolCallID) > 4096 || (req.ToolCallID != "" && caller.Kind != contract.PrincipalSession) {
		return contract.PostResponse{}, invalid("invalid tool call ID")
	}
	if req.EndTurn && caller.Kind != contract.PrincipalSession {
		return contract.PostResponse{}, invalid("only a session can end a turn")
	}
	if len(req.ClientID) > 64 {
		return contract.PostResponse{}, invalid("clientId is longer than 64 characters")
	}
	// A repeat answers from the first post, before anything that can change since then (a closed session, a removed file).
	if req.ClientID != "" {
		id, seq, found, err := s.store.PostByClientID(ctx, req.Room, caller, req.ClientID)
		if err != nil {
			return contract.PostResponse{}, failure(err)
		}
		if found {
			resp := contract.PostResponse{Event: id, Seq: seq}
			if activeEndTurn != "" {
				resp.EndedTurn = activeEndTurn
			}
			return resp, nil
		}
	}
	if req.Forward != "" {
		var problem *contract.Error
		if req, problem = s.forwardQuote(ctx, caller, req); problem != nil {
			return contract.PostResponse{}, problem
		}
	}
	// A post carries text, files or both.
	if strings.TrimSpace(req.Text) == "" && len(req.Attachments) == 0 && len(req.Data) == 0 {
		return contract.PostResponse{}, invalid("post text or a file is required")
	}
	data, files, index, dataErr := s.preparePostData(ctx, req.Room, req.Data, req.Attachments)
	if dataErr != nil {
		var syntax *json.SyntaxError
		if errors.As(dataErr, &syntax) || errors.Is(dataErr, errPostDataUTF8) {
			return contract.PostResponse{}, invalid(dataErr.Error())
		}
		return contract.PostResponse{}, failure(dataErr)
	}
	req.Data, req.Attachments, req.DataAttachment = data, files, index
	if len(req.Attachments) > 16 {
		return contract.PostResponse{}, invalid("too many attachments")
	}
	visuals := 0
	for i := range req.Attachments {
		file := &req.Attachments[i]
		if v := file.Visual; v != nil {
			visuals++
			if visuals > 1 || file.Media != "text/html" || strings.TrimSpace(req.Text) == "" || v.Height < 120 || v.Height > 1200 || len(v.Title) > 255 || len(v.Shots) > 16 || len(v.Checks) > 16 {
				return contract.PostResponse{}, invalid("invalid visual")
			}
			refs := []string{v.Banner, v.Thumbnail}
			for _, shot := range v.Shots {
				if shot.Width <= 0 {
					return contract.PostResponse{}, invalid("invalid visual width")
				}
				refs = append(refs, shot.File)
			}
			for _, check := range v.Checks {
				switch check.Name {
				case contract.VisualCheckRenders, contract.VisualCheckConsole, contract.VisualCheckWidths, contract.VisualCheckContrast, contract.VisualCheckNetwork:
				default:
					return contract.PostResponse{}, invalid("invalid visual check")
				}
				switch check.Status {
				case contract.VisualCheckPass, contract.VisualCheckWarn, contract.VisualCheckFail, contract.VisualCheckSkip:
				default:
					return contract.PostResponse{}, invalid("invalid visual status")
				}
			}
			for _, ref := range refs {
				if ref == "" {
					continue
				}
				if !validHash(ref) {
					return contract.PostResponse{}, invalid("invalid visual file")
				}
				if _, problem := s.postFile(ctx, caller, req.Room, ref, "visual file not found"); problem != nil {
					return contract.PostResponse{}, problem
				}
			}
		}
		media, _, mediaErr := mime.ParseMediaType(file.Media)
		if !validHash(file.SHA256) || file.Name == "" || len(file.Name) > 255 || mediaErr != nil {
			return contract.PostResponse{}, invalid("invalid attachment")
		}
		info, problem := s.postFile(ctx, caller, req.Room, file.SHA256, "attachment not found")
		if problem != nil {
			return contract.PostResponse{}, problem
		}
		file.Bytes = info.Size()
		file.Media = media
	}
	if req.VisualReply != "" && (req.VisualUpdate != "" || caller.Kind != contract.PrincipalOwner || len(req.Mentions) != 0 || req.ReplyTo != "") {
		return contract.PostResponse{}, invalid("invalid visual reply")
	}
	if req.VisualUpdate != "" && visuals != 1 {
		return contract.PostResponse{}, invalid("visual update requires one visual")
	}
	// A session may name only its own DM. With no home, a post that names no one goes to the owner's conversation with it.
	if caller.Kind == contract.PrincipalSession && req.Home.Kind == contract.ConversationDM && req.Home.Session == "" {
		req.Home.Session = caller.Session
	}
	if caller.Kind == contract.PrincipalSession && req.Home.Kind == "" && len(req.Mentions) == 0 {
		home, err := s.store.OwnerConversation(ctx, caller.Session)
		if err != nil {
			return contract.PostResponse{}, failure(err)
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
			return contract.PostResponse{}, invalid("invalid DM")
		}
		session, err := s.store.Session(ctx, req.Home.Session)
		if err != nil {
			return contract.PostResponse{}, failure(err)
		}
		if session.Room != req.Room {
			return contract.PostResponse{}, invalid("DM session is in another room")
		}
		surface = contract.SurfaceDM
	} else if req.Home.Kind != contract.ConversationFeed || req.Home.Session != "" {
		return contract.PostResponse{}, invalid(`invalid home: omit home and use mentions to message another session; home accepts only {kind: "feed"} or your own {kind: "dm"}`)
	}
	tree, err := s.store.RoomTree(ctx, req.Room)
	if err != nil {
		return contract.PostResponse{}, failure(err)
	}
	var mentions []contract.Principal
	var recipients []room.Recipient
	seen := make(map[contract.SessionID]bool)
	for _, name := range req.Mentions {
		if !strings.HasPrefix(name, "@") {
			name = "@" + name
		}
		address, err := room.ParseAddress(name)
		if err != nil {
			return contract.PostResponse{}, invalid(err.Error())
		}
		// Another room is never in a session's chain of command. The store refuses any other session outside it.
		if caller.Kind == contract.PrincipalSession && address.Room != "" {
			err := s.store.OutsideChain(ctx, caller.Session)
			if problem := chainProblem(err); problem != nil {
				return contract.PostResponse{}, problem
			}
			return contract.PostResponse{}, failure(err)
		}
		names := make(map[string]contract.SessionID)
		if address.Kind == room.AddressName {
			targetRoom := req.Room
			if address.Room != "" {
				targetRoom, err = s.store.RoomByName(ctx, address.Room)
				if errors.Is(err, store.ErrNotFound) {
					return contract.PostResponse{}, invalid("unknown room")
				}
				if err != nil {
					return contract.PostResponse{}, failure(err)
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
			if errors.Is(err, store.ErrNotFound) {
				return contract.PostResponse{}, invalid("no open session named " + address.Name + " in this room; it may have closed, and session list shows the room's sessions")
			}
			if err != nil {
				return contract.PostResponse{}, failure(err)
			}
			names[address.Name] = session.ID
		}
		ids, group := tree.Resolve(caller.Session, address, names)
		for _, target := range ids {
			recipients = append(recipients, room.Recipient{Session: target, Explicit: !group})
			if !seen[target] {
				mentions = append(mentions, contract.Principal{Kind: contract.PrincipalSession, Session: target})
				seen[target] = true
			}
		}
	}
	if surface == contract.SurfaceDM {
		recipients = append(recipients, room.Recipient{Session: req.Home.Session, Explicit: true})
	}
	event, err := s.event(req.Room, caller, contract.PostCreated{Spoken: req.Spoken, Source: source, Text: req.Text, Data: req.Data, DataAttachment: req.DataAttachment, Mentions: mentions, Home: req.Home, ReplyTo: req.ReplyTo, Attachments: req.Attachments, ClientID: req.ClientID, ToolCallID: req.ToolCallID, Context: req.Context})
	if err != nil {
		return contract.PostResponse{}, failure(err)
	}
	deliveries := tree.Deliveries(room.DeliveryInput{Event: event, Surface: surface, Recipients: recipients, HasMentions: len(req.Mentions) > 0, Home: req.Home, ReplyTo: req.ReplyTo})
	id, seq, err := s.store.PostOnce(ctx, event, deliveries, req.VisualUpdate, req.VisualReply)
	var superseded *store.VisualSupersededError
	if errors.As(err, &superseded) {
		return contract.PostResponse{}, &contract.Error{Code: contract.ErrVisualSuperseded, Message: "visual has a newer version", Visual: &contract.VisualSuperseded{Event: superseded.Event, Version: superseded.Version, Seq: superseded.Seq}}
	}
	if problem := chainProblem(err); problem != nil {
		return contract.PostResponse{}, problem
	}
	if errors.Is(err, store.ErrVisualNoAuthor) {
		return contract.PostResponse{}, invalid("visual has no session author")
	}
	if errors.Is(err, store.ErrVisualForbidden) {
		return contract.PostResponse{}, forbidden()
	}
	if errors.Is(err, store.ErrNotFound) && (req.VisualUpdate != "" || req.VisualReply != "") {
		return contract.PostResponse{}, invalid("visual not found")
	}
	if errors.Is(err, store.ErrNotFound) && source != nil {
		return contract.PostResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "that room has no open root to receive the post"}
	}
	if err != nil {
		return contract.PostResponse{}, failure(err)
	}
	resp := contract.PostResponse{Event: id, Seq: seq}
	if activeEndTurn != "" {
		resp.EndedTurn = activeEndTurn
	}
	return resp, nil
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
