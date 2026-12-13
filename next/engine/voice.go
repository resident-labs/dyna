package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/voice"
)

type voiceDialer func(context.Context, []string, *time.Location) (*websocket.Conn, error)

// SetVoiceDialer connects voice calls to the model proxy before the service starts.
func (s *Service) SetVoiceDialer(dial voiceDialer) { s.dialRealtime = dial }

func (s *Service) VoiceStatus(ctx context.Context, p contract.Principal, _ contract.VoiceStatusRequest) (contract.VoiceStatusResponse, *contract.Error) {
	if p.Kind != contract.PrincipalOwner {
		return contract.VoiceStatusResponse{}, forbidden()
	}
	return contract.VoiceStatusResponse{Room: contract.RoomID(s.voice.Status())}, nil
}
func (s *Service) VoiceStop(ctx context.Context, p contract.Principal, _ contract.VoiceStopRequest) (contract.VoiceStopResponse, *contract.Error) {
	if p.Kind != contract.PrincipalOwner {
		return contract.VoiceStopResponse{}, forbidden()
	}
	s.voice.Stop()
	return contract.VoiceStopResponse{}, nil
}

// Voice prepares the room before upgrading the page connection. The returned function owns its subscription.
func (s *Service) Voice(ctx context.Context, room contract.RoomID) (func(*websocket.Conn) error, *contract.Error) {
	tree, err := s.store.RoomTree(ctx, room)
	if err != nil {
		return nil, failure(err)
	}
	root := tree.Root()
	if root == "" {
		return nil, invalid("room has no root")
	}
	if s.dialRealtime == nil {
		return nil, invalid("model proxy unavailable")
	}
	ids, err := s.store.EligibleAccountProxyIDs(ctx, room)
	if err != nil {
		return nil, failure(err)
	}
	if len(ids) == 0 {
		return nil, invalid("room has no eligible model accounts")
	}
	return func(page *websocket.Conn) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		// The call counts among its accounts' running requests for as long as it lasts: a switch of one of their providers
		// waits for it, then ends it.
		if s.voiceFlight != nil {
			flight, done, err := s.voiceFlight(ctx, ids, voice.Model)
			if err != nil {
				return err
			}
			defer done()
			ctx = flight
		}
		// Subscribe before taking the cursor so commits cannot fall between replay and live notification.
		changes, unsubscribe := s.store.Subscribe()

		latest, err := s.store.EventsPage(ctx, room, 0, 1<<62, 1, nil, "")
		if err != nil {
			unsubscribe()
			return err
		}
		var after int64
		if len(latest) > 0 {
			after = latest[0].Seq
		}
		questions, err := s.store.Questions(ctx, room)
		if err != nil {
			unsubscribe()
			return err
		}
		history, err := s.store.EventsPage(ctx, room, 0, 1<<62, 256, []contract.EventType{"post.created"}, root)
		if err != nil {
			unsubscribe()
			return err
		}
		var startup strings.Builder
		for _, event := range history {
			if b, ok := event.Body.(contract.PostCreated); ok && b.Home.Kind == contract.ConversationDM && b.Home.Session == root {
				if event.From.Kind == contract.PrincipalOwner {
					startup.WriteString("user: " + b.Text + "\n")
				} else if event.From.Session == root {
					startup.WriteString("assistant: " + b.Text + "\n")
				}
			}
		}
		firstHandoff := true
		var handoffMu sync.Mutex
		var handoffInput contract.EventID
		var handoffTurn contract.TurnID
		var handoffResult chan string
		backend := make(chan string)
		go func() {
			defer cancel()
			defer func() { unsubscribe() }()
			defer close(backend)
			seen := make(map[contract.QuestionID]bool)
			for _, q := range questions {
				if q.Session != root || q.State != contract.QuestionStatePending {
					continue
				}
				seen[q.ID] = true
				select {
				case backend <- fmt.Sprintf("Question %s: %s", q.ID, q.Text):
				case <-ctx.Done():
					return
				}
			}
			for {
				events, err := s.store.Events(ctx, room, after, 256, nil)
				if err != nil {
					return
				}
				for _, event := range events {
					after = event.Seq
					text := ""
					handoffMu.Lock()
					switch b := event.Body.(type) {
					case contract.TurnStarted:
						if b.Session == root && handoffResult != nil && slices.Contains(b.Inputs, handoffInput) {
							handoffTurn = b.Turn
						}
					case contract.PostCreated:
						if event.From.Session == root && b.Home.Kind == contract.ConversationDM && b.Home.Session == root {
							text = b.Text
						}
					case contract.TurnEnded:
						// A turn can start between the idle snapshot and posting. In
						// that case the new input steers it without another turn.started.
						if b.Session == root && handoffResult != nil && handoffTurn == "" {
							took, err := s.store.TurnTookPost(ctx, root, b.Turn, handoffInput)
							if err != nil {
								handoffMu.Unlock()
								return
							}
							if took {
								handoffTurn = b.Turn
							}
						}
						if b.Session == root && handoffResult != nil && b.Turn == handoffTurn {
							final := b.Final
							for _, reply := range b.Replies {
								if reply.Posted != "" && reply.Reply.Home.Kind == contract.ConversationDM && reply.Reply.Home.Session == root {
									post, err := s.store.EventInRoom(ctx, room, reply.Posted)
									if err != nil {
										handoffMu.Unlock()
										return
									}
									if body, ok := post.Body.(contract.PostCreated); ok {
										final = body.Text
									}
									break
								}
							}
							handoffResult <- final
							handoffResult = nil
							handoffInput = ""
							handoffTurn = ""
						} else if b.Session == root {
							for _, reply := range b.Replies {
								if reply.Posted == "" && reply.Reply.Home.Kind == contract.ConversationDM && reply.Reply.Home.Session == root {
									text = b.Final
									break
								}
							}
						}
					case contract.QuestionAsked:
						if b.Session == root && !seen[b.ID] {
							seen[b.ID] = true
							text = fmt.Sprintf("Question %s: %s", b.ID, b.Text)
						}
					}
					handoffMu.Unlock()
					if text != "" {
						select {
						case backend <- text:
						case <-ctx.Done():
							return
						}
					}
				}
				if len(events) == 256 {
					continue
				}
				select {
				case <-ctx.Done():
					return
				case _, ok := <-changes:
					if !ok {
						unsubscribe()
						changes, unsubscribe = s.store.Subscribe()
						if ctx.Err() != nil {
							return
						}
					}
				}
			}
		}()
		dispatch := func(ctx context.Context, text string) (func(context.Context) (string, error), error) {
			handoffMu.Lock()
			session, err := s.store.Session(ctx, root)
			if err != nil {
				handoffMu.Unlock()
				return nil, err
			}
			busy := session.Turn != "" || handoffResult != nil
			instructions := ""
			if firstHandoff {
				instructions = voice.StartInstructions
			}
			result, problem := s.Post(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.PostRequest{Room: room, Text: text, Context: instructions, Spoken: true, Home: contract.Conversation{Kind: contract.ConversationDM, Session: root}})
			if problem != nil {
				handoffMu.Unlock()
				return nil, errors.New(problem.Message)
			}
			firstHandoff = false
			if busy {
				handoffMu.Unlock()
				return func(context.Context) (string, error) {
					return "This was sent to steer the previous background agent task.", nil
				}, nil
			}
			answer := make(chan string, 1)
			handoffInput, handoffResult = result.Event, answer
			handoffMu.Unlock()
			return func(ctx context.Context) (string, error) {
				select {
				case final := <-answer:
					return final, nil
				case <-ctx.Done():
					handoffMu.Lock()
					if handoffResult == answer {
						handoffResult = nil
						handoffInput = ""
						handoffTurn = ""
					}
					handoffMu.Unlock()
					return "", ctx.Err()
				}
			}, nil
		}
		return s.voice.Start(ctx, string(room), page, func(ctx context.Context) (*websocket.Conn, error) {
			zone := time.UTC // The owner's own zone when set; a lookup failure only costs the zone.
			if name, err := s.store.OwnerTimezone(ctx); err == nil && name != "" {
				if loc, err := time.LoadLocation(name); err == nil {
					zone = loc
				}
			}
			return s.dialRealtime(ctx, ids, zone)
		}, dispatch, backend, voice.Options{Startup: startup.String(), End: func(ctx context.Context, tail string) error {
			if tail != "" {
				instructions := voice.EndInstructions
				if firstHandoff {
					instructions = voice.StartInstructions + "\n" + instructions
				}
				_, problem := s.Post(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.PostRequest{Room: room, Text: tail, Context: instructions, Spoken: true, Home: contract.Conversation{Kind: contract.ConversationDM, Session: root}})
				if problem != nil {
					return errors.New(problem.Message)
				}
				return nil
			}
			notice, err := s.engineEvent(room, contract.SessionNotice{Session: root, Text: voice.EndInstructions})
			if err != nil {
				return err
			}
			return s.store.SendSessionNotice(ctx, notice, root)
		}})
	}, nil
}
