package engine

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/resident-labs/dyna/engine/prompt"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/live"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/room"
)

func (s *Service) Events(ctx context.Context, caller contract.Principal, room contract.RoomID, after int64) (<-chan contract.Event, *contract.Error) {
	return s.events(ctx, caller, room, after, nil)
}

// CombinedEvents carries owner attention and the selected room on one ordered stream.
func (s *Service) CombinedEvents(ctx context.Context, caller contract.Principal, room contract.RoomID, after, roomAfter int64) (<-chan contract.Event, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return nil, forbidden()
	}
	if room == "" || after < 0 || roomAfter < 0 {
		return nil, invalid("invalid combined stream")
	}
	return s.events(ctx, caller, room, after, &roomAfter)
}

func (s *Service) events(ctx context.Context, caller contract.Principal, room contract.RoomID, after int64, roomAfter *int64) (<-chan contract.Event, *contract.Error) {
	if room == "" && caller.Kind != contract.PrincipalOwner {
		return nil, forbidden()
	}
	if room != "" {
		if e := s.roomAccess(ctx, caller, room); e != nil {
			return nil, e
		}
	}
	sub, cancel := s.store.Subscribe()
	liveRoom := room
	attentionAfter := after
	if roomAfter != nil {
		liveRoom = ""
		after = min(after, *roomAfter)
	}
	subscription, liveEvents := s.live.Subscribe(liveRoom, 16)
	out := make(chan contract.Event)
	go func() {
		defer close(out)
		defer s.live.Unsubscribe(subscription)
		defer func() { cancel() }()
		replay := true
		for {
			if replay {
				var events []contract.Event
				var err error
				if roomAfter != nil {
					events, err = s.store.CombinedEvents(ctx, room, max(after, attentionAfter), max(after, *roomAfter), 256)
				} else if room == "" {
					events, err = s.store.OwnerEvents(ctx, after, 256)
				} else {
					events, err = s.store.Events(ctx, room, after, 256, nil)
				}
				if err != nil {
					return
				}
				for _, event := range events {
					select {
					case out <- event:
						after = event.Seq
					case <-ctx.Done():
						return
					}
				}
				if len(events) == 256 {
					continue
				}
				replay = false
			}
			select {
			case event, ok := <-liveEvents:
				if !ok {
					return
				}
				select {
				case out <- event:
				case <-ctx.Done():
					return
				}
			case event, ok := <-sub:
				if !ok {
					if ctx.Err() != nil {
						return
					}
					cancel()
					sub, cancel = s.store.Subscribe()
					replay = true
					continue
				}
				matches := store.StreamMatches(event, room)
				if roomAfter != nil {
					matches = event.Seq > attentionAfter && store.StreamMatches(event, "") || event.Seq > *roomAfter && event.Room == room
				}
				if event.Seq <= after || !matches {
					continue
				}
				select {
				case out <- event:
					after = event.Seq
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// streamStopReason describes why one box dispatch loop ended.
type streamStopReason string

const (
	streamCanceled             streamStopReason = "canceled"
	streamWatchStopped         streamStopReason = "watch_stopped"
	streamBoxReadFailed        streamStopReason = "box_read_failed"
	streamBoxDeleted           streamStopReason = "box_deleted"
	streamAdmissionFailed      streamStopReason = "admission_failed"
	streamIDFailed             streamStopReason = "id_failed"
	streamEventFailed          streamStopReason = "event_failed"
	streamDispatchFailed       streamStopReason = "dispatch_failed"
	streamDeliveryReadFailed   streamStopReason = "delivery_read_failed"
	streamDeliveryRenderFailed streamStopReason = "delivery_render_failed"
	streamFrameFailed          streamStopReason = "frame_failed"
	streamSectionsReadFailed   streamStopReason = "sections_read_failed"
	streamSnapshotFailed       streamStopReason = "snapshot_failed"
	streamSectionsSaveFailed   streamStopReason = "sections_save_failed"
	streamStopReadFailed       streamStopReason = "stop_read_failed"
)

var quotedDynaMarker = regexp.MustCompile(`(?im)^([ \t]*)\[[ \t]*dyna[ \t]*\]`)

// applyUpdate runs for a stale box each time its box loop wakes. Between turns it stops the box, and when something on the list
// holds the box up past its turn it says what, once per box per update: the binary it waits for, or the mark that asked for it.
func (s *Service) applyUpdate(ctx context.Context, session store.Session, update string) error {
	stopping, err := s.store.StopStale(ctx, []contract.SessionID{session.ID})
	if err != nil {
		return err
	}
	if len(stopping) > 0 {
		s.reconciler.Kick()
		return nil
	}
	held, err := s.store.Responsibilities(ctx, session.ID)
	if err != nil {
		return err
	}
	text := room.BoxUpdateNotice(held)
	if text == "" {
		return nil
	}
	notice, err := s.engineEvent(session.Room, contract.SessionNotice{Session: session.ID, Text: text, ClientID: store.BoxUpdateNoticeID(session.Box, update)})
	if err != nil {
		return err
	}
	return s.store.SendSessionNotice(ctx, notice, session.ID)
}

// BoxChannel connects a box. binary is the checksum of the running box agent, empty from one too old to report it.
func (s *Service) BoxChannel(ctx context.Context, caller contract.Principal, binary string) (<-chan contract.BoxMessage, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return nil, forbidden()
	}
	session, open, err := s.store.OpenSession(ctx, caller.Session)
	if err != nil {
		return nil, failure(err)
	}
	if !open {
		return nil, &contract.Error{Code: contract.ErrNotFound, Message: "session is closed"}
	}
	current, err := s.store.Box(ctx, session.Box)
	if err != nil {
		return nil, failure(err)
	}
	if retired, _, err := s.store.LegacyAgyLaunch(ctx, session.Box); err != nil {
		return nil, failure(err)
	} else if retired {
		return nil, &contract.Error{Code: contract.ErrConflict, Message: contract.AgyLegacyRetired}
	}
	workspace, probeError, recovered := contract.ComputeFailureOf(ctx)
	// An older agent probes the retired catalog mount on each reconnect. If
	// its daemon died, end that agent instead of waiting for it to recover.
	// The lifecycle recreates the stale container on its existing volume.
	if workspace != "" && binary != "" && s.binary != "" && binary != s.binary && strings.Contains(probeError, "/mcp") {
		return nil, &contract.Error{Code: contract.ErrConflict, Message: "restart the outdated workspace without its retired MCP mount"}
	}
	if current.State == contract.BoxReady && workspace != "" {
		if _, ok, err := s.store.CheckSessionWorkspace(ctx, session.ID, workspace); err != nil {
			return nil, failure(err)
		} else if !ok {
			return nil, &contract.Error{Code: contract.ErrStale, Message: "workspace no longer current"}
		}
		notice, err := s.engineEvent(session.Room, contract.SessionNotice{Session: session.ID, Text: "Workspace unavailable on reconnect. New work waits for recovery: " + probeError, ClientID: "workspace-probe:" + workspace})
		if err != nil {
			return nil, failure(err)
		}
		if err := s.store.SendSessionNotice(ctx, notice, session.ID); err != nil {
			return nil, failure(err)
		}
	}
	// The channel opens only after Pi finishes loading the saved conversation.
	if current.State == contract.BoxStarting {
		if !contract.ComputeCoreReady(ctx) {
			// Only a failed probe from this startup may fail the allocation.
			// Older links may lack the header entirely. They cannot mark it ready.
			reason := probeError
			if workspace == "" {
				return nil, &contract.Error{Code: contract.ErrUnavailable, Message: "waiting for a workspace with dyna and gh"}
			}
			event, err := s.engineEvent(session.Room, contract.BoxChanged{Box: current.ID, Session: session.ID, Host: current.Host, From: contract.BoxStarting, To: contract.BoxFailed, Cause: contract.CauseStartFailed, Reason: reason})
			if err != nil {
				return nil, failure(err)
			}
			if err := s.store.FailWorkspaceStartup(ctx, current.ID, workspace, event); err != nil {
				return nil, failure(err)
			}
			return nil, &contract.Error{Code: contract.ErrUnavailable, Message: reason}
		}
		if _, err := s.transition(ctx, session.Room, current, contract.BoxReady, "", ""); err != nil {
			return nil, failure(err)
		}
	}
	if err := s.store.WakeLostInventory(ctx, session.Box); err != nil {
		return nil, failure(err)
	}
	ctx, stop := context.WithCancel(ctx)
	handle, problem := s.lockSession(ctx, session.ID)
	if problem != nil {
		stop()
		return nil, problem
	}
	previous := handle.Channel()
	var roomID contract.RoomID
	var stopped bool
	if previous != nil {
		roomID, stopped = handle.ClearComputer()
		handle.ClearShell()
	}
	channel := live.NewChannel(stop)
	channel.SetComputeCoreReady(contract.ComputeCoreReady(ctx))
	channel.SetCodemode(contract.Codemode(ctx))
	handle.SetChannel(channel)
	channel.WakeCompute()
	stale := binary != "" && s.binary != "" && binary != s.binary
	handle.SetStale(stale)
	previous.Close()
	if stopped {
		_ = s.computerEvent(context.Background(), session.ID, roomID, contract.ComputerStopped)
	}
	handle.Unlock()
	slog.Info("box channel connected", "session", session.ID, "box", session.Box, "stale", stale)
	s.reconciler.Connected(session.Box)
	s.stopOrphanedAgents(ctx, session.ID)
	out := make(chan contract.BoxMessage)
	go func() {
		defer func() {
			if !handle.Lock() {
				stop()
				return
			}
			var roomID contract.RoomID
			var stopped bool
			if handle.Channel() == channel {
				handle.SetChannel(nil)
				roomID, stopped = handle.ClearComputer()
				handle.ClearShell()
			}
			channel.Close()
			if stopped {
				_ = s.computerEvent(context.Background(), session.ID, roomID, contract.ComputerStopped)
			}
			handle.Unlock()
		}()
		pumpDone := make(chan struct{})
		go func() {
			defer close(pumpDone)
			// Snapshot both on reconnect and after a burst. Readiness is state,
			// not a message that can be dropped when the agent queue fills.
			var notified map[contract.AgentID]bool
			channel.WakeAgentReady()
			for {
				select {
				case <-recovered:
					recovered = nil
					if !handle.Lock() {
						return
					}
					handle.RecoverWorkspace(channel)
					handle.Unlock()
				case <-channel.AgentReadyWake():
					ready := s.relays.ready(session.ID)
					for id := range ready {
						if notified[id] {
							continue
						}
						select {
						case out <- contract.BoxMessage{Body: contract.AgentReady{ID: id}}:
						case <-ctx.Done():
							return
						}
					}
					notified = ready
				case ask := <-channel.Asks():
					select {
					case out <- contract.BoxMessage{Body: contract.BoxStatsAsk{Ask: ask}}:
					case <-ctx.Done():
						return
					}
				case version := <-channel.MCPRefresh():
					select {
					case out <- contract.BoxMessage{Body: contract.MCPRefresh{Version: version}}:
					case <-ctx.Done():
						return
					}
				case message := <-channel.Agents():
					select {
					case out <- message:
					case <-ctx.Done():
						return
					}
				case <-channel.ComputeWake():
					for _, p := range s.queuedCompute(session.ID, channel) {
						if !s.takeCompute(ctx, session.ID, channel, p) {
							continue
						}
						select {
						case out <- contract.BoxMessage{Body: p.call}:
						case <-ctx.Done():
							return
						}
					}
				case <-ctx.Done():
					return
				}
			}
		}()
		defer func() {
			stop()
			<-pumpDone
			close(out)
		}()
		var batch <-chan time.Time
		var batchAt time.Time
		var stopBatch func()
		defer func() {
			if stopBatch != nil {
				stopBatch()
			}
		}()
		var reason streamStopReason
		var cause error
		defer func() { slog.Info("box dispatch stopped", "session", session.ID, "reason", reason, "err", cause) }()
		turns := turnStream{handle: handle, channel: channel, compute: out}
		ready := contract.ComputeCoreReady(ctx)
		replay := true
		diffAsked := false
		var stopSent contract.TurnID
		var retry runtimeLinkRetry
	dispatchLoop:
		for ctx.Err() == nil {
			if !handle.Lock() {
				return
			}
			if handle.Channel() != channel {
				handle.Unlock()
				return
			}
			turns.link = handle.Runtime()
			select {
			case <-turns.done():
				handle.DetachRuntime()
				handle.Unlock()
				// The engine can stop its provider links before HTTP cancels the
				// compute streams. Leave the committed turn for the new engine.
				if ctx.Err() != nil || s.runtime.ctx.Err() != nil {
					return
				}
				if err := s.recoverLink(ctx, session, turns.link, &retry); err != nil {
					reason, cause = streamDispatchFailed, err
					return
				}
				replay, stopSent = true, ""
				continue
			default:
			}
			compactTurn, compact := channel.TakeCompact()
			stopIdle := channel.TakeStop()
			shellDesired := handle.ShellWatchGeneration()
			shellChanged := channel.ShellWatchChanged(shellDesired)
			handle.Unlock()
			if !sendWatch(ctx, out, shellChanged, shellDesired, contract.ShellWatchStart{Generation: shellDesired}, contract.ShellWatchStop{}) {
				reason, cause = streamWatchStopped, ctx.Err()
				return
			}
			if stopIdle && turns.link == nil {
				harness, err := s.store.BoxHarness(ctx, session.Box)
				if err != nil {
					reason, cause = streamBoxReadFailed, err
					return
				}
				stopIdle = harness == contract.HarnessAgy
			}
			if stopIdle {
				if err := turns.send(ctx, contract.TurnStop{Reason: "Stopped by request"}); err != nil {
					continue dispatchLoop
				}
			}
			if compact {
				if err := turns.send(ctx, contract.Compact{Turn: compactTurn, OverTokens: idleCompactTokens}); err != nil {
					continue dispatchLoop
				}
			}
			current, err := s.store.Box(ctx, session.Box)
			if err != nil {
				reason, cause = streamBoxReadFailed, err
				return
			}
			if current.State == contract.BoxDeleted {
				reason = streamBoxDeleted
				return
			}
			if current.State == contract.BoxClosing {
				if !diffAsked {
					select {
					case out <- contract.BoxMessage{Body: contract.SaveDiff{Name: session.Name}}:
						diffAsked = true
					case <-ctx.Done():
						reason, cause = streamCanceled, ctx.Err()
						return
					}
				}
				select {
				case <-channel.WakeSignal():
					continue
				case <-ctx.Done():
					reason, cause = streamCanceled, ctx.Err()
					return
				}
			}
			// This comes before dispatch, or a waiting delivery would start the next turn each time and a busy box would never update.
			update := s.binary
			if !stale {
				update = handle.Refresh()
			}
			if update == "" {
				if fence, err := s.store.HandoffFence(ctx, session.ID); err == nil && fence > 0 {
					update = "handoff-" + strconv.FormatInt(fence, 10)
				}
			}
			if update != "" {
				if err := s.applyUpdate(ctx, session, update); err != nil {
					reason, cause = streamAdmissionFailed, err
					return
				}
			}
			allowed, err := s.store.BoxReadyForDispatch(ctx, session.ID)
			if err != nil {
				reason, cause = streamAdmissionFailed, err
				return
			}
			if !allowed {
				select {
				case <-channel.WakeSignal():
					continue
				case <-ctx.Done():
					reason, cause = streamCanceled, ctx.Err()
					return
				}
			}
			turnID, err := id("turn_", s.now())
			if err != nil {
				reason, cause = streamIDFailed, err
				return
			}
			started, err := s.engineEvent(session.Room, contract.TurnStarted{})
			if err != nil {
				reason, cause = streamEventFailed, err
				return
			}
			// A start already assigned when compute disconnected may have
			// been fenced on a warm worker GET. Retry it once on recovery.
			if !ready && channel.ComputeCoreReady() {
				ready = true
				replay = true
			}
			dispatch, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, ready), session.ID, contract.TurnID(turnID), started, replay, update != "", turns.generation())
			if errors.Is(err, store.ErrConversationHeld) || errors.Is(err, store.ErrWorkspaceChanged) {
				dispatch.Conversation.Turn = dispatch.Turn
				if err := s.failRuntimeTurn(ctx, session, dispatch.Conversation, err); err != nil {
					reason, cause = streamDispatchFailed, err
					return
				}
				replay, stopSent = true, ""
				continue
			}
			if err != nil {
				reason, cause = streamDispatchFailed, err
				return
			}
			if !dispatch.WaitUntil.IsZero() {
				wait, cancel := context.WithDeadline(ctx, dispatch.WaitUntil)
				if dispatch.Ask != nil {
					handle.ProtectHandoff(turns.link, dispatch.WaitUntil)
					// Never retry this request, even if the stream disappears mid-send.
					if err := turns.send(wait, *dispatch.Ask); err != nil && wait.Err() == nil {
						cancel()
						continue dispatchLoop
					}
				}
				select {
				case <-channel.WakeSignal():
				case <-turns.done():
				case <-wait.Done():
				}
				cancel()
				if ctx.Err() != nil {
					return
				}
				continue
			}
			turn, deliveries, conversation := dispatch.Turn, dispatch.Inputs, dispatch.Conversation
			replay = false
			turnTime := started.Time
			if turn != "" {
				turnTime, err = s.store.TurnStartedAt(ctx, turn)
				if err != nil {
					reason, cause = streamFrameFailed, err
					return
				}
			}
			var start []contract.TurnInput
			var steer []contract.TurnSteer
			for _, delivery := range deliveries {
				if delivery.Consumed {
					text := "[Dyna] The earlier conversation received this input. Check its result before continuing unfinished work."
					if delivery.Uncertain {
						text = "[Dyna] The model disconnected while handling input " + strconv.FormatInt(int64(delivery.Seq), 10) + ". Its outcome is unknown. Check history, the checkout and jobs before repeating any action."
					} else if delivery.Cleared {
						text = "[Dyna] Reply target retained after clear. No task attached."
					}
					start = append(start, contract.TurnInput{Delivery: delivery.Seq, Surface: delivery.Surface, Reply: delivery.Reply, Text: text})
					continue
				}
				event, err := s.store.Event(ctx, int64(delivery.Seq))
				if err != nil {
					reason, cause = streamDeliveryReadFailed, err
					return
				}
				if body, ok := event.Body.(contract.TurnEnded); ok && body.WaitingNotice != "" {
					// Keep the stored event whole. A waiting turn is not the result yet, but what it said still reaches the reader.
					body.Final = strings.TrimSpace(body.WaitingNotice + "\n\n" + body.Final)
					event.Body = body
				}
				text, err := room.RenderDelivery(event.Body)
				if err != nil {
					reason, cause = streamDeliveryRenderFailed, err
					return
				}
				frame, files, err := s.inputFrameAt(ctx, session.ID, event, turnTime, contract.Delivery{Surface: delivery.Surface, Reply: delivery.Reply, MeantFor: delivery.MeantFor, Why: delivery.Why})
				if err != nil {
					reason, cause = streamFrameFailed, err
					return
				}
				input := contract.TurnInput{Delivery: delivery.Seq, Surface: delivery.Surface, Reply: delivery.Reply, Text: frame + "\n" + quotedDynaMarker.ReplaceAllString(s.deliveryData(event, text), "${1}[quoted]"), Files: files}
				if delivery.Queue == nil {
					start = append(start, input)
				} else {
					var interrupt *contract.Interrupt
					if *delivery.Queue == contract.QueueSteer {
						interrupt, err = s.inputInterrupt(ctx, session.ID, event, delivery.Surface)
						if err != nil {
							reason, cause = streamFrameFailed, err
							return
						}
					}
					steer = append(steer, contract.TurnSteer{Turn: turn, Input: input, Queue: *delivery.Queue, Interrupt: interrupt})
				}
			}
			var message contract.TurnStart
			if len(start) != 0 {
				vars, problem := s.currentPrompt(ctx, session, current.Size)
				if problem != nil {
					reason, cause = streamSnapshotFailed, errors.New(problem.Message)
					return
				}
				vars.Harness = conversation.Harness
				message = contract.TurnStart{Turn: turn, Replay: turn != contract.TurnID(turnID), Inputs: start, Instructions: prompt.Session(vars)}
				if conversation.Turn == turn {
					message.Model = conversation.Model
					message.ModelInstructions = prompt.ModelInstructions(conversation.Model)
					message.CompactTokens = conversation.CompactTokens
					message.TextOnlyModels = dispatch.TextOnlyModels
					if conversation.Generation != "" {
						message.Conversation = &conversation.ConversationStart
					}
				}
				sections, saved, err := s.store.SavedTurnSections(ctx, turn)
				if err != nil {
					reason, cause = streamSectionsReadFailed, err
					return
				}
				if !saved {
					snapshot, problem := s.ContextSnapshot(ctx, caller, contract.ContextSnapshotRequest{})
					if problem != nil {
						reason, cause = streamSnapshotFailed, errors.New(problem.Message)
						return
					}
					sections = snapshot.Sections
					clock, err := s.frameClock(ctx, turnTime, turnTime)
					if err != nil {
						reason, cause = streamSnapshotFailed, err
						return
					}
					sections = append(sections, contract.ContextSection{Key: "dyna_time", Text: "Turn started: " + turnTime.UTC().Format("2006-01-02") + " " + clock + "."})
					sections, err = s.store.TurnSections(ctx, turn, sections)
					if err != nil {
						reason, cause = streamSectionsSaveFailed, err
						return
					}
				}
				message.Sections = sections
				// A new generation already starts empty. Only a legacy harness
				// needs an explicit reset of its existing conversation.
				if message.Conversation == nil {
					message.Fresh, err = s.store.TurnCleared(ctx, turn)
					if err != nil {
						reason, cause = streamDispatchFailed, err
						return
					}
				}
			}
			// A terminal task returns the active binding but no prompt. Reattach
			// only to deliver the named stop and collect the worker's outcome.
			// If the worker never launched, its claim settles NotStarted instead.
			ended := false
			if turn != "" {
				err := s.store.CheckTaskAdmission(ctx, session.ID)
				ended = errors.Is(err, store.ErrTaskEnded)
				if err != nil && !ended {
					reason, cause = streamAdmissionFailed, err
					return
				}
				if ended {
					steer = nil
				}
			}
			if len(start) != 0 || ended && conversation.Activation.Account != "" {
				target := s.runtimeTarget(session, "", conversation)
				if err := turns.bind(s.runtime.links, target); err != nil {
					reason, cause = streamAdmissionFailed, err
					return
				}
				// The opening turn's claim belongs to the link's capacity loop.
				// Later turns (including compute replay) must commit admission
				// before sending anything to the already running worker.
				if turns.link != nil && turns.link.OpeningTurn != turn {
					_, err := s.store.ClaimWorker(ctx, target.binding, turn)
					if errors.Is(err, store.ErrNotFound) {
						// A replay can race the worker settling the same turn.
						replay, stopSent = true, ""
						continue
					}
					if errors.Is(err, store.ErrAdmissionStopped) || errors.Is(err, store.ErrConversationHeld) {
						if err := s.failRuntimeTurn(ctx, session, conversation, err); err != nil {
							reason, cause = streamDispatchFailed, err
							return
						}
						replay, stopSent = true, ""
						continue
					}
					if err != nil {
						reason, cause = streamAdmissionFailed, err
						return
					}
				}
				if !ended {
					if err := turns.send(ctx, message); err != nil {
						continue dispatchLoop
					}
				}
			}
			stopTurn, err := s.store.StopRequested(ctx, session.ID)
			if err != nil {
				reason, cause = streamStopReadFailed, err
				return
			}
			if stopTurn != "" && stopTurn != stopSent {
				if err := turns.send(ctx, contract.TurnStop{Turn: stopTurn, Reason: "Stopped by request"}); err != nil {
					continue dispatchLoop
				}
				stopSent = stopTurn
			}
			for _, input := range steer {
				if err := turns.send(ctx, input); err != nil {
					continue dispatchLoop
				}
			}
			deadline, err := s.store.InputBatchDeadline(ctx, session.ID)
			if err != nil {
				reason, cause = streamDispatchFailed, err
				return
			}
			// One timer belongs to this connected stream, not each delivery.
			// Reconnect derives its deadline from the same committed turn end.
			if !deadline.IsZero() && !deadline.After(s.now()) {
				// Dispatch used started.Time. If the window ended while that
				// transaction ran, retry now rather than dropping the last kick.
				if started.Time.Before(deadline) {
					continue
				}
				deadline = time.Time{}
			}
			if !deadline.Equal(batchAt) {
				if stopBatch != nil {
					stopBatch()
					stopBatch = nil
				}
				batch, batchAt = nil, deadline
				if !deadline.IsZero() {
					batch, stopBatch = s.inputBatchTimer(deadline.Sub(s.now()))
				}
			}
			select {
			case <-turns.done():
				continue
			case <-batch:
				// A monotonic timer can expire before the persisted wall-clock
				// deadline after a clock correction. Forget its consumed identity
				// so a still-future deadline gets a fresh scheduled kick.
				batch, batchAt = nil, time.Time{}
			case <-channel.WakeSignal():
			case <-ctx.Done():
				reason, cause = streamCanceled, ctx.Err()
				return
			}
		}
	}()
	return out, nil
}

func sendWatch(ctx context.Context, out chan<- contract.BoxMessage, changed bool, desired uint64, start, stop contract.BoxMessageBody) bool {
	if !changed {
		return true
	}
	body := stop
	if desired != 0 {
		body = start
	}
	select {
	case out <- contract.BoxMessage{Body: body}:
		return true
	case <-ctx.Done():
		return false
	}
}

// queueWakes never waits for the engine mutex or the box loops.
func (s *Service) queueWakes(ids []contract.SessionID, events []contract.Event) {
	if len(ids) > 0 {
		s.reconciler.Kick()
	}
	for _, event := range events {
		switch event.Body.(type) {
		case contract.SessionStarted, contract.RoomResumed, contract.GoalEnded, contract.BoxChanged, contract.SessionClosed, contract.TurnEnded:
			s.pokeTasks()
			s.reconciler.Kick()
		}
	}
	s.live.Wake(ids, events)
	if len(events) > 0 {
		s.pokeSubscriptions()
	}
}

func (s *Service) deliverWakes(pending map[contract.SessionID]struct{}) {
	for id := range pending {
		handle, ok := s.live.LookupSession(id)
		if !ok || !handle.Lock() {
			continue
		}
		if handle.Runtime() != nil && errors.Is(s.store.CheckTaskAdmission(context.Background(), id), store.ErrTaskEnded) {
			// A stream sending the opening prompt is blocked on the provider
			// slot. Waking dispatch alone cannot interrupt its capacity wait.
			handle.WakeAdmission()
		}
		if channel := handle.Channel(); channel != nil {
			channel.Wake()
		}
		handle.Unlock()
	}
}
