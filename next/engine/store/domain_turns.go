package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	randv2 "math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/room"
)

func (s *Store) DeliveryDone(ctx context.Context, session contract.SessionID, seq contract.DeliverySeq) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE deliveries SET state='read' WHERE to_kind=? AND to_id=? AND seq=? AND state IN ('taken','read')", contract.PrincipalSession, session, seq)
		return noRows(result, err, sql.ErrNoRows)
	})
}

var ErrTurnConflict = errors.New("turn output differs from the committed result")

func (s *Store) EndTurn(ctx context.Context, session contract.SessionID, output contract.TurnOutputRequest, event contract.Event, also ...func(*sql.Tx) error) error {
	return s.endTurn(ctx, session, output, event, 0, nil, also...)
}

// before validates an external stop against the still-open turn in the same
// transaction that settles it. No host work can run inside either callback.
func (s *Store) endTurn(ctx context.Context, session contract.SessionID, output contract.TurnOutputRequest, event contract.Event, lostGeneration int64, before func(*sql.Tx) error, also ...func(*sql.Tx) error) error {
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if before != nil {
			if err := before(tx); err != nil {
				return err
			}
		}
		// Ending a turn removes its admission marker. Read it under this write
		// before fencing the lost generation: a provider hold or a workspace
		// change while queued cannot make the original input uncertain.
		if output.Outcome == contract.TurnFailed && output.Cause == contract.CauseInterrupted {
			var pending bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM runtime_admissions WHERE turn=?)", output.Turn).Scan(&pending); err != nil {
				return err
			}
			if pending {
				output.Cause = contract.CauseSetupFailed
				body := event.Body.(contract.TurnEnded)
				body.Cause = output.Cause
				event.Body = body
			}
		}
		// A job can report its end after compute took the snapshot but before
		// this write. Its report left the count to us while the turn was open.
		if len(output.Jobs) > 0 {
			jobs, err := listIDs[contract.ShellJobID](ctx, tx, `SELECT j.value FROM json_each(?) j
 WHERE NOT EXISTS (SELECT 1 FROM shell_jobs x WHERE x.session=? AND x.job=j.value)`, mustJSON(output.Jobs), session)
			if err != nil {
				return err
			}
			output.ShellJobs = len(jobs)
			body := event.Body.(contract.TurnEnded)
			body.ShellJobs, body.Jobs = len(jobs), jobs
			body.HostJobs = slices.DeleteFunc(slices.Clone(output.HostJobs), func(id contract.ShellJobID) bool { return !slices.Contains(jobs, id) })
			event.Body = body
		}
		result, err := tx.ExecContext(ctx, "UPDATE turns SET ended_at=?,outcome=?,model=?,input_tokens=?,output_tokens=?,cache_read_tokens=?,cache_write_tokens=?,shell_jobs=?,sections=NULL WHERE id=? AND session=? AND ended_at IS NULL", event.Time.UnixMilli(), output.Outcome, output.Model, output.Usage.InputTokens, output.Usage.OutputTokens, output.Usage.CacheReadTokens, output.Usage.CacheWriteTokens, output.ShellJobs, output.Turn, session)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			var body []byte
			err := tx.QueryRowContext(ctx, "SELECT e.body FROM events e JOIN sessions s ON e.room=s.room WHERE s.id=? AND e.type='turn.ended' AND json_extract(e.body,'$.turn')=?", session, output.Turn).Scan(&body)
			if err != nil {
				return err
			}
			var previous contract.TurnEnded
			if err := json.Unmarshal(body, &previous); err != nil {
				return err
			}
			current := event.Body.(contract.TurnEnded)
			if previous.Session != current.Session || previous.Turn != current.Turn || previous.Outcome != current.Outcome || previous.Final != current.Final || string(previous.Data) != string(current.Data) || previous.Usage != current.Usage || previous.Error != current.Error {
				return ErrTurnConflict
			}
			return nil
		}
		// Only a turn started after the handoff became due can carry it. Failed setup never
		// reached the harness, so a restarted box still needs the handoff at hello.
		if output.Cause != contract.CauseSetupFailed && output.Cause != contract.CauseNotStarted {
			if _, err := tx.ExecContext(ctx, "UPDATE sessions SET handoff=0 WHERE id=? AND handoff>0 AND handoff<(SELECT COALESCE(started_seq,0) FROM turns WHERE id=?)", session, output.Turn); err != nil {
				return err
			}
		}
		deferred := false
		var retryActivation int64
		if output.Outcome == contract.TurnCompleted {
			if _, err := tx.ExecContext(ctx, `DELETE FROM session_handoffs WHERE session=? AND carrier<>''`, session); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE session_conversations SET recovery='' WHERE session=? AND turn=? AND recovery<>''", session, output.Turn); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE boxes SET failures=0 WHERE session=?", session); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE sessions SET model_retry_at=0,model_retries=0 WHERE id=?", session); err != nil {
				return err
			}
		} else if output.Outcome == contract.TurnFailed && output.Cause == contract.CauseModelFailed {
			var retries int
			var cancelled bool
			if err := tx.QueryRowContext(ctx, "SELECT model_retries,state!='open' OR EXISTS (SELECT 1 FROM turns WHERE id=? AND stop_requested_at IS NOT NULL) FROM sessions WHERE id=?", output.Turn, session).Scan(&retries, &cancelled); err != nil {
				return err
			}
			var retryAt int64
			// Cancellation ends the retry, not the attempt's non-terminal status.
			deferred = cancelled
			if cancelled {
				retryAt = -1
			}
			if output.OneWake && !cancelled {
				// One wake per failed turn, at the stated reset exactly, whatever came before; no reset, no retry.
				retryAt, deferred = 0, output.ModelRetryAfterSeconds > 0
				if deferred {
					retryAt = event.Time.Add(time.Duration(output.ModelRetryAfterSeconds) * time.Second).UnixMilli()
				}
			} else if retries < 8 && !cancelled {
				delay := 5 * time.Minute * time.Duration(1<<retries)
				if output.ModelRetryAfterSeconds > 0 {
					base := max(time.Duration(output.ModelRetryAfterSeconds)*time.Second, 30*time.Second)
					jitter := randv2.Int64N(int64(min(base/10, 30*time.Second)))
					retryAt = event.Time.Add(base + time.Duration(jitter)).UnixMilli()
				} else {
					retryAt = event.Time.Add(min(delay, time.Hour)).UnixMilli()
				}
				retries++
				deferred = true
			}
			if output.OneWake && output.ModelRetryAfterSeconds > 0 {
				// A late result still belongs to the activation that served the
				// turn. A different account need not wait for its predecessor's reset.
				served, err := s.limitACP(ctx, tx, event, output.ModelRetryAfterSeconds)
				if err != nil {
					return err
				}
				if !cancelled {
					current, err := scanActivation(tx.QueryRowContext(ctx, "SELECT "+activationColumns+" FROM provider_activations WHERE provider=?", served.Provider))
					if err != nil && err != sql.ErrNoRows {
						return err
					}
					retryActivation = current.Generation
					if current.Serving() && current.Account != served.Account {
						retryAt = event.Time.UnixMilli()
					}
				}
			}
			if !output.OneWake && retryAt > 0 {
				var switched bool
				retryActivation, switched, err = pigRetryOwner(ctx, tx, session, output.Turn)
				if err != nil {
					return err
				}
				if switched {
					retryAt = event.Time.UnixMilli()
				}
			}
			// Stop or another dispatch can change the timer, not the result of this attempt.
			if deferred {
				if _, err := tx.ExecContext(ctx, "INSERT INTO deferred_model_turns(turn) VALUES(?)", output.Turn); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "UPDATE sessions SET model_retry_at=?,model_retries=? WHERE id=?", retryAt, retries, session); err != nil {
				return err
			}
		} else {
			// Legacy active retries had a zero timer. Recover their deferral from
			// event facts, not the counter alone: owner work after exhaustion or
			// a non-model failure must remain terminal when stopped.
			if err := tx.QueryRowContext(ctx, `UPDATE sessions AS s SET model_retry_at=CASE WHEN ? THEN 0 WHEN model_retry_at!=0 OR `+legacyModelRetryPending+` THEN -1 ELSE 0 END WHERE id=? RETURNING model_retry_at<0`, output.Outcome == contract.TurnFailed, session).Scan(&deferred); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET shell_jobs=MAX(0,?) WHERE id=?", output.ShellJobs, session); err != nil {
			return err
		}
		// A worker that disappeared cannot flush its native delivery ledger. An
		// unacknowledged start or steer may already have produced side effects.
		// Preserve routing and the wake of a later steer, never replay its body.
		if output.Cause == contract.CauseInterrupted {
			if _, err := tx.ExecContext(ctx, `INSERT INTO conversation_receipts(session,seq,generation)
 SELECT to_id,seq,?3 FROM deliveries WHERE to_kind='session' AND to_id=?1 AND turn=?2 AND state='taken'
 ON CONFLICT(session,seq) DO UPDATE SET generation=excluded.generation WHERE generation=''`, session, output.Turn, uncertainReceipt); err != nil {
				return err
			}
		}
		// Unconsumed steers never reached a model request. Keep their wake even
		// when the turn stops or fails: Stop cancels only the work present when
		// requested, not new inputs that arrive while the turn is ending.
		// The redundant IN matches the deliveries_open partial index so SQLite can use it.
		if _, err := tx.ExecContext(ctx, "UPDATE deliveries SET state='pending',turn=NULL,queue=NULL WHERE to_kind=? AND to_id=? AND turn=? AND state='taken' AND state IN ('pending','taken') AND queue IS NOT NULL", contract.PrincipalSession, session, output.Turn); err != nil {
			return err
		}
		// A failed turn hands back its consumed inputs below, without waking.
		if output.Outcome != contract.TurnFailed && output.Cause != contract.CauseNotStarted {
			for _, seq := range output.Unread {
				if _, err := tx.ExecContext(ctx, "UPDATE deliveries SET state='pending',turn=NULL,queue=NULL WHERE to_kind=? AND to_id=? AND seq=? AND turn=? AND state='taken'", contract.PrincipalSession, session, seq, output.Turn); err != nil {
					return err
				}
			}
		}
		// Only explicit delivery.done receipts precede the bulk read below. A failed
		// turn gives its inputs back for routing, not to repeat work in a fresh ledger.
		retry := (output.Outcome == contract.TurnFailed && output.Cause != contract.CauseOutputLimit) || output.Cause == contract.CauseNotStarted
		if retry {
			// Keep the original generation (including cleared or uncertain), but
			// remember the latest attempt that explicitly acknowledged this input.
			if _, err := tx.ExecContext(ctx, `INSERT INTO conversation_receipts(session,seq,generation,confirmed_turn)
 SELECT d.to_id,d.seq,COALESCE(c.generation,''),d.turn FROM deliveries d LEFT JOIN session_conversations c ON c.session=d.to_id AND c.turn=d.turn
 WHERE d.to_kind='session' AND d.to_id=? AND d.turn=? AND d.state='read'
 ON CONFLICT(session,seq) DO UPDATE SET confirmed_turn=excluded.confirmed_turn`, session, output.Turn); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `DELETE FROM conversation_receipts WHERE session=?1 AND seq IN (SELECT seq FROM deliveries WHERE to_kind='session' AND to_id=?1 AND turn=?2)`, session, output.Turn); err != nil {
			return err
		}
		// The redundant IN matches the deliveries_open partial index so SQLite can use it.
		if _, err := tx.ExecContext(ctx, "UPDATE deliveries SET state='read' WHERE to_kind=? AND to_id=? AND turn=? AND state='taken' AND state IN ('pending','taken')", contract.PrincipalSession, session, output.Turn); err != nil {
			return err
		}
		inputs, posts, err := s.turnReplies(ctx, tx, event.Room, session, output.Turn)
		if err != nil {
			return err
		}
		if retry {
			// Steers the model never consumed have already been returned to the queue.
			if output.Cause == contract.CauseModelFailed && deferred {
				if _, err := tx.ExecContext(ctx, `INSERT INTO model_retry_inputs(session,seq,due,attempts,agy,activation)
 SELECT s.id,d.seq,s.model_retry_at,s.model_retries,?,? FROM sessions s JOIN deliveries d ON d.to_kind='session' AND d.to_id=s.id
 WHERE s.id=? AND s.model_retry_at>0 AND d.turn=?`, output.OneWake, retryActivation, session, output.Turn); err != nil {
					return err
				}
			}
			// Keep one wake for an interrupted provider generation. Leave the
			// receipt intact: the next worker must see a recovery notice instead
			// of any instruction which may already have had side effects.
			if lostGeneration != 0 {
				result, err := tx.ExecContext(ctx, `UPDATE deliveries SET state='pending',turn=NULL,queue=NULL,runtime_retry=?
 WHERE to_kind='session' AND to_id=? AND turn=? AND state='read' AND wake=1 AND runtime_retry=0
 AND EXISTS (SELECT 1 FROM turns WHERE id=? AND stop_requested_at IS NULL)`, lostGeneration, session, output.Turn, output.Turn)
				if err != nil {
					return err
				}
				n, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if n != 0 {
					deferred = true
					if _, err := tx.ExecContext(ctx, `INSERT INTO deferred_model_turns(turn) VALUES(?)`, output.Turn); err != nil {
						return err
					}
					s.wakePending = append(s.wakePending, session)
				}
			}
			if _, err := tx.ExecContext(ctx, "UPDATE deliveries SET state='pending',turn=NULL,queue=NULL,wake=0 WHERE to_kind=? AND to_id=? AND turn=? AND state IN ('taken','read')", contract.PrincipalSession, session, output.Turn); err != nil {
				return err
			}
			// If this turn carried a pending clear and ended before the harness wrote a fresh turn,
			// restore sessions.cleared_at so the next turn still starts fresh and clear the divider on this unstarted turn.
			var clearedAt int64
			if err := tx.QueryRowContext(ctx, "SELECT cleared_at FROM turns WHERE id=?", output.Turn).Scan(&clearedAt); err != nil {
				return err
			}
			if clearedAt > 0 {
				var written bool
				if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM transcript_turns WHERE session=? AND turn=?)", session, output.Turn).Scan(&written); err != nil {
					return err
				}
				if !written {
					if _, err := tx.ExecContext(ctx, "UPDATE sessions SET cleared_at=CASE WHEN cleared_at=0 THEN ? ELSE cleared_at END WHERE id=?", clearedAt, session); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, "UPDATE turns SET cleared_at=0 WHERE id=?", output.Turn); err != nil {
						return err
					}
				}
			}
		}
		if err := nextModelRetry(ctx, tx, session); err != nil {
			return err
		}
		ended, err := s.endPosts(ctx, tx, event.Room, session, output)
		if err != nil {
			return err
		}
		endIDs := make([]contract.EventID, len(ended))
		for i, post := range ended {
			endIDs[i] = post.ID
		}
		body := event.Body.(contract.TurnEnded)
		replyPosts := room.PostsForReplies(inputs, posts, session)
		body.Replies = room.FinalReplies(inputs, replyPosts, endIDs)
		// A channel is one destination; reply to its newest input in this turn.
		for i := range body.Replies {
			if body.Replies[i].Reply.Home.Kind != contract.ConversationDiscord {
				continue
			}
			for _, input := range inputs {
				if input.Reply.Home == body.Replies[i].Reply.Home {
					body.Replies[i].Reply.ReplyTo = input.Reply.ReplyTo
				}
			}
		}
		// A deferred model failure has not settled the input's reply channel.
		// Terminal outcomes deliver failure; posts already sent by tools remain sent.
		// A turn the close ended is answered by the closing session's notice.
		if deferred || output.Cause == contract.CauseClosed {
			body.Replies = nil
		}
		// A turn that completes while its session still has a job running or a child at work has not given its result yet.
		// A notice wakes the sessions it answers, and the session keeps owing them a reply: the first
		// turn that ends any other way answers them too, whatever started it. A stopped turn pays as well, as it answers its own
		// inputs, so a stop leaves nothing for the recovery pass to wake.
		var waiting bool
		var kept []byte
		if err := tx.QueryRowContext(ctx, `SELECT ?2 AND (?3 OR EXISTS(SELECT 1 FROM sessions c WHERE c.parent=?1 AND `+childAtWork+`))
   AND NOT EXISTS(SELECT 1 FROM task_sessions m JOIN task_cycles tc ON tc.lead=m.lead WHERE m.session=?1 AND tc.state!='running'),
   COALESCE((SELECT replies FROM replies_owed WHERE session=?1),'[]')`,
			session, output.Outcome == contract.TurnCompleted, output.ShellJobs > 0).Scan(&waiting, &kept); err != nil {
			return err
		}
		if waiting && len(ended) == 0 {
			waits, err := sessionWaits(ctx, tx, event.Room)
			if err != nil {
				return err
			}
			wait := waits[session]
			if wait == nil {
				// dyna_children reports actual running turns; reply debt also counts a child's pending waking inputs as work.
				wait = &contract.SessionWaiting{Kind: contract.WaitChildren}
				if err := tx.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(MIN(c.name),'') FROM sessions c WHERE c.parent=? AND "+childAtWork, session).Scan(&wait.Count, &wait.Name); err != nil {
					return err
				}
			}
			var name string
			if err := tx.QueryRowContext(ctx, "SELECT name FROM sessions WHERE id=?", session).Scan(&name); err != nil {
				return err
			}
			body.WaitingNotice = name + "'s turn ended; it is waiting for " + wait.Label() + "."
		}
		var later []contract.ReplyChannel
		if err := json.Unmarshal(kept, &later); err != nil {
			return err
		}
		// discordText is what this turn sends to Discord for a reply, "" when it sends nothing.
		discordText := func(reply contract.FinalReply) string {
			if reply.Posted == "" {
				return output.Final
			}
			if waiting && len(ended) == 0 {
				return ""
			}
			for _, post := range posts {
				if post.ID == reply.Posted {
					return post.Body.(contract.PostCreated).Text
				}
			}
			return output.Final
		}
		if !deferred && output.Cause != contract.CauseClosed {
			answers := func(to contract.ReplyChannel) func(contract.FinalReply) bool {
				return func(r contract.FinalReply) bool { return r.Reply.Target == to.Target && r.Reply.Home == to.Home }
			}
			if waiting {
				for _, reply := range body.Replies {
					// A session is answered again once the wait ends. Discord got this turn's text as its reply, which also settles what
					// an earlier silent turn left owed to that channel, so only a turn that said nothing still owes it.
					if reply.Reply.Home.Kind == contract.ConversationDiscord {
						if discordText(reply) != "" {
							later = slices.DeleteFunc(later, func(to contract.ReplyChannel) bool { return to.Home == reply.Reply.Home })
						}
						for i := range later {
							if later[i].Home == reply.Reply.Home {
								later[i] = reply.Reply
							}
						}
					}
					// A mid-turn post to a session is not the result of the work still in progress.
					owesSession := reply.Reply.Target.Kind == contract.PrincipalSession && len(ended) == 0
					owesDiscord := reply.Reply.Home.Kind == contract.ConversationDiscord && output.Final == "" && reply.Posted == ""
					if (owesSession || owesDiscord) && !slices.ContainsFunc(later, func(to contract.ReplyChannel) bool { return answers(to)(reply) }) {
						later = append(later, reply.Reply)
					}
				}
			}
			if !waiting || len(endIDs) > 0 {
				remaining := later[:0]
				for _, to := range later {
					if waiting && to.Target.Kind != contract.PrincipalSession {
						remaining = append(remaining, to)
						continue
					}
					if !slices.ContainsFunc(body.Replies, answers(to)) {
						// A turn that ended on a post has no final text, so its last post is what answers.
						paid := contract.FinalReply{Reply: to}
						if len(endIDs) > 0 {
							paid.Posted = endIDs[len(endIDs)-1]
						}
						body.Replies = append(body.Replies, paid)
					}
				}
				later = remaining
			}
			if kept, err = json.Marshal(later); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO replies_owed(session,replies) SELECT ?1,?2 WHERE ?3 ON CONFLICT(session) DO UPDATE SET replies=excluded.replies; DELETE FROM replies_owed WHERE session=?1 AND NOT ?3", session, kept, len(later) > 0); err != nil {
				return err
			}
		}
		owed := slices.ContainsFunc(inputs, func(d contract.Delivery) bool { return d.Reply.Kind == contract.ReplyFinal })
		event.Body = body
		seq, err := s.AppendEvent(tx, event)
		if err != nil {
			return err
		}
		for _, file := range output.Attachments {
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO event_files(seq,sha256,media) VALUES(?,?,?)", seq, file.SHA256, file.Media); err != nil {
				return err
			}
		}
		if output.Outcome != contract.TurnStopped && !deferred && owed && output.Final == "" && !slices.ContainsFunc(posts, func(post contract.Event) bool {
			return post.From.Kind == contract.PrincipalSession && post.From.Session == session
		}) {
			if err := markSilent(ctx, tx, session, output.Turn); err != nil {
				return err
			}
		}
		emptyFinal := body.Outcome == contract.TurnCompleted && body.Final == "" && len(body.Data) == 0 && body.DataAttachment == nil && len(body.Attachments) == 0
		for _, reply := range body.Replies {
			if reply.Reply.Home.Kind == contract.ConversationDiscord {
				if text := discordText(reply); text != "" {
					var message string
					if err := tx.QueryRowContext(ctx, "SELECT json_extract(body,'$.message') FROM events WHERE id=?", reply.Reply.ReplyTo).Scan(&message); err != nil {
						return err
					}
					for _, chunk := range room.SplitDiscord(text) {
						if _, err := tx.ExecContext(ctx, "INSERT INTO discord_outbox(room,session,channel,message,text,group_key) VALUES(?,?,?,?,?,?)", event.Room, session, reply.Reply.Home.Channel, message, chunk, string(event.ID)+":"+reply.Reply.Home.Channel); err != nil {
							return err
						}
						message = ""
					}
				}
				continue
			}
			if reply.Reply.Target.Kind != contract.PrincipalSession {
				continue
			}
			if output.Outcome == contract.TurnFailed {
				if err := markFailureTold(ctx, tx, session); err != nil {
					return err
				}
			}
			// If the target got a post, a turn that still waits has no result to add.
			if waiting && reply.Posted != "" && len(ended) == 0 {
				continue
			}
			// The target may already have read the post. Wake it unless the post was the only result.
			d := contract.Delivery{To: reply.Reply.Target, Surface: contract.SurfaceSession, Reply: contract.ReplyChannel{Kind: contract.ReplyPost, Target: event.From, Home: reply.Reply.Home}, Wake: reply.Posted == "" || !emptyFinal}
			// The engine opened this channel, so reach does not apply, but a reply to a parent that can't receive goes up.
			if _, err := reroute(ctx, tx, event.From, &d); err != nil {
				return err
			}
			if len(ended) > 0 {
				if err := s.deliverEndPost(ctx, tx, ended, reply.Posted, d); err != nil {
					return err
				}
				continue
			}
			if err := s.InsertDelivery(ctx, tx, seq, event.Body, d); err != nil {
				return err
			}
		}
		for _, step := range also {
			if err := step(tx); err != nil {
				return err
			}
		}
		if !waiting && !deferred {
			return s.checkTaskWait(ctx, tx, session, output.Outcome)
		}
		return nil
	})
	if err == nil {
		s.stamped.Delete(output.Turn)
		s.logged.Delete(output.Turn)
	}
	return err
}

// A generation is a turn ID, or empty for legacy. Neither can equal this
// marker, even if the next delivery also goes to a legacy harness.
const (
	clearedReceipt   = "!cleared"
	uncertainReceipt = "!uncertain"
)

// FeedInput describes a delivery selected for a box channel.
type FeedInput struct {
	Consumed  bool // an earlier generation may have received this input
	Uncertain bool // no delivery ledger survived to confirm it
	Cleared   bool // routing only; do not seek its earlier context
	Seq       contract.DeliverySeq
	Surface   contract.Surface
	Reply     contract.ReplyChannel
	Queue     *contract.TurnQueue
	MeantFor  contract.SessionID
	Why       string
}

// Keep open lookups separate from replay so ordinary polls never scan history.
const dispatchHasInputs = `SELECT EXISTS (SELECT 1 FROM deliveries WHERE to_kind=?1 AND to_id=?2 AND state IN ('pending','taken'))
 OR CASE WHEN ?3 THEN EXISTS (SELECT 1 FROM deliveries WHERE to_kind=?1 AND to_id=?2 AND state='read' AND queue IS NULL) ELSE 0 END`

const dispatchProjection = `SELECT d.seq,d.surface,d.state,d.queue,e.id,d.turn,d.reply_kind,d.reply_target_kind,d.reply_target_id,d.reply_home,d.reply_to,d.wake,COALESCE(d.meant_for,''),d.meant_why,d.immediate,d.runtime_retry,(SELECT generation FROM conversation_receipts WHERE session=d.to_id AND seq=d.seq),(SELECT attempts FROM model_retry_inputs WHERE session=d.to_id AND seq=d.seq) FROM deliveries d JOIN events e ON e.seq=d.seq `
const dispatchInputs = dispatchProjection + `WHERE d.to_kind=?1 AND d.to_id=?2 AND d.state IN ('pending','taken')
 UNION ALL ` + dispatchProjection + `WHERE ?4 AND d.to_kind=?1 AND d.to_id=?2 AND d.state='read' AND d.turn=?3 AND d.queue IS NULL ORDER BY d.seq`

// supersededNotices marks read the waiting restart and low-disk notices that a newer one of the same kind (and, for disk, the same
// host) has replaced. A root of a paused room gathers hundreds of them; only the newest says anything that is still true.
const supersededNotices = `UPDATE deliveries SET state='read' WHERE to_kind=?1 AND to_id=?2 AND state='pending' AND turn IS NULL AND EXISTS (
	SELECT 1 FROM events old JOIN deliveries n ON n.to_kind=deliveries.to_kind AND n.to_id=deliveries.to_id AND n.state IN ('pending','taken') AND n.seq>deliveries.seq
	JOIN events new ON new.seq=n.seq AND new.type=old.type
	WHERE old.seq=deliveries.seq AND old.type IN ('engine.restarted','host.disk_low')
	AND (old.type='engine.restarted' OR json_extract(CAST(new.body AS TEXT),'$.host')=json_extract(CAST(old.body AS TEXT),'$.host')))`

// DrainDispatch prevents further turn dispatches and waits for any active dispatch.
func (s *Store) DrainDispatch() {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	s.draining = true
}

// DeferLegacyDispatch briefly takes the dispatch fence to install one
// request's immutable model set. No turn or delivery is changed by the wait.
func (s *Store) DeferLegacyDispatch(routes LegacyRoutes) (release func()) {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	if s.draining || s.idleRoutes != nil {
		return nil
	}
	s.idleRoutes = &routes
	return func() {
		s.dispatchMu.Lock()
		s.idleRoutes = nil
		s.dispatchMu.Unlock()
	}
}

// DispatchConversation binds a turn and takes its inputs in the same commit.
// A stale box opens no new turn unless a job or terminal still needs it. A
// replay uses the turn's original binding even if its profile has changed.
func (s *Store) DispatchConversation(ctx context.Context, session contract.SessionID, turn contract.TurnID, started contract.Event, replay, stale bool, plan ConversationPlan) (SessionDispatch, error) {
	var terminals map[contract.SessionID]bool
	if stale {
		terminals = s.openTerminals([]contract.SessionID{session})
	}
	decision := conversationDispatch{ConversationPlan: plan}
	s.dispatchMu.RLock()
	defer s.dispatchMu.RUnlock()
	if s.draining {
		return SessionDispatch{}, nil
	}
	var hasDeliveries bool
	err := s.Read().QueryRowContext(ctx, dispatchHasInputs, contract.PrincipalSession, session, replay).Scan(&hasDeliveries)
	if err != nil || !hasDeliveries && plan.HandoffGeneration == "" {
		return SessionDispatch{}, err
	}
	var active contract.TurnID
	var inputs []FeedInput
	var profile contract.ProfileName
	var paused bool
	err = s.Write(ctx, func(tx *sql.Tx) error {
		if s.runtimeFenced() {
			return nil
		}
		var boxID contract.BoxID
		var harness string
		var handoff, computeOnly bool
		err := tx.QueryRowContext(ctx, `SELECT b.id,s.profile,r.paused_at IS NOT NULL,b.harness,s.handoff>0 AND b.launch_gen!=s.handoff,b.harness='' AND `+computeWorkspace+` FROM sessions s JOIN boxes b ON b.session=s.id JOIN rooms r ON r.id=s.room WHERE s.id=? AND s.state='open' AND s.closed_at IS NULL AND b.want='run' AND b.state='ready' AND NOT `+legacyAgyBox, session).Scan(&boxID, &profile, &paused, &harness, &handoff, &computeOnly)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if s.volumeRemovals[boxID] != nil {
			return nil
		}
		var served contract.Harness
		err = tx.QueryRowContext(ctx, "SELECT id,harness FROM turns WHERE session=? AND ended_at IS NULL", session).Scan(&active, &served)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Replays belong to the harness that took the input, not a later
		// assignment of this box. A retired local turn is settled by replacement.
		if (served == contract.HarnessAgy || served == contract.HarnessVibe) && !computeOnly {
			active = ""
			return nil
		}
		if (handoff || plan.ReplayOnly) && active == "" {
			return nil
		}
		if plan.Admission.Profile != "" && plan.Admission.Profile != profile {
			return ErrAdmissionStale
		}
		prev, err := sessionConversation(ctx, tx, session)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := checkTaskAdmission(ctx, tx, session); errors.Is(err, ErrTaskEnded) {
			// A running worker still needs its named stop and outcome settlement.
			// Never send it a prompt or steer again, even on strict reconnect.
			if active != "" && prev.Turn == active {
				decision.Conversation = prev
			}
			return nil
		} else if err != nil {
			return err
		}
		if err := s.CheckAdmission(ctx, tx, plan.Admission); err != nil {
			return err
		}
		limited, err := acpLimited(ctx, tx, plan.Binding.Activation, started.Time)
		if err != nil {
			return err
		}
		// Finish the old local turn on its original route, but keep new
		// inputs for the governed conversation after the box restarts.
		switching := active != "" && !computeOnly && (plan.Binding.Activation.Account != "" || plan.Admission.Hold != "")
		if active == "" && !paused {
			// A legacy model cannot run on compute; a governed one cannot run in a legacy box.
			if limited || plan.Admission.Hold != "" || computeOnly != (plan.Binding.Activation.Account != "") {
				return nil
			}
			if routes := s.idleRoutes; routes != nil && !computeOnly && plan.Binding.Harness != contract.HarnessAgy && plan.Binding.Harness != contract.HarnessVibe && routes.Affects(plan.Binding.Model.ID) {
				return nil
			}
			if err := decision.handoff(ctx, s, tx, session, prev, turn, started.Time); err != nil || !decision.WaitUntil.IsZero() || !hasDeliveries {
				return err
			}
		} else if active != "" && computeOnly && (prev.Turn != active || prev.Activation.Account == "") {
			// A pre-migration turn has no worker to resume on a compute-only box.
			return ErrWorkspaceChanged
		} else if active != "" && prev.Turn == active {
			// Reconnect can finish a drain on the existing worker, but never a
			// held activation or a replacement workspace. Do not assign new work.
			if prev.Activation.Account != "" {
				decision.Conversation = prev
				var matches bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM box_workspaces WHERE box=? AND generation=? AND conversations)`, boxID, prev.Workspace).Scan(&matches); err != nil {
					return err
				}
				if !matches {
					return ErrWorkspaceChanged
				}
				if serves, err := s.ActivationServesTx(ctx, tx, prev.Activation); err != nil {
					return err
				} else if !serves {
					return ErrConversationHeld
				}
			}
			if !handoff || prev.Generation != "" {
				decision.Conversation = prev
				switching = switching || limited || handoff || prev.Generation != "" && (!prev.Compatible(plan.Binding) || plan.Admission.Hold != "")
			}
		}
		// A profile edit alone can wake an idle stream for a private handoff.
		// Process it above, then defer new turns and steers. Reconnects can
		// still replay deliveries already assigned to the running turn.
		if s.refreshWait[plan.Binding.Activation] != nil {
			if active == "" {
				return nil
			}
			switching = true
		}
		if _, err := tx.ExecContext(ctx, supersededNotices, contract.PrincipalSession, session); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, dispatchInputs, contract.PrincipalSession, session, active, replay)
		if err != nil {
			return err
		}
		type item struct {
			input     FeedInput
			state     string
			receipt   sql.NullString
			attempts  sql.NullInt64
			queue     sql.NullString
			event     contract.EventID
			turn      sql.NullString
			home      string
			wake      bool
			immediate bool
		}
		var items []item
		discordTaken := false
		for rows.Next() {
			var v item
			var lost int64
			if err := rows.Scan(&v.input.Seq, &v.input.Surface, &v.state, &v.queue, &v.event, &v.turn, &v.input.Reply.Kind, &v.input.Reply.Target.Kind, &v.input.Reply.Target.Session, &v.home, &v.input.Reply.ReplyTo, &v.wake, &v.input.MeantFor, &v.input.Why, &v.immediate, &lost, &v.receipt, &v.attempts); err != nil {
				rows.Close()
				return err
			}
			if active == "" && v.wake && lost != 0 && lost == plan.Binding.Activation.Generation {
				// Publication wakes this session. Never spend a recovery wake
				// against the same dead activation, even if settlement won the race.
				decision.LostRuntime = plan.Binding.Activation
				return rows.Close()
			}
			if (switching || plan.ReplayOnly) && !v.turn.Valid {
				continue
			}
			kind, session, _ := strings.Cut(v.home, ":")
			v.input.Reply.Home = contract.Conversation{Kind: contract.ConversationKind(kind), Session: contract.SessionID(session)}
			if contract.ConversationKind(kind) == contract.ConversationDiscord {
				v.input.Reply.Home.Session = ""
				v.input.Reply.Home.Channel = session
			}
			v.input.Cleared = v.receipt.String == clearedReceipt
			v.input.Uncertain = v.receipt.String == uncertainReceipt
			if (!paused || (replay && v.turn.Valid && contract.TurnID(v.turn.String) == active)) && (active == "" || v.wake || v.turn.Valid) {
				if v.input.Surface == contract.SurfaceDiscord && v.wake && !v.turn.Valid {
					if active != "" || discordTaken {
						continue
					}
					discordTaken = true
				}
				items = append(items, v)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// A confined input is one conversation and one turn. Do not let unrelated input lend
		// it authority, including steering input arriving while the turn runs.
		confinedRows, err := tx.QueryContext(ctx, "SELECT d.seq,d.turn FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_kind=? AND d.to_id=? AND (d.state IN ('pending','taken') OR d.turn=?) AND e.type='discord.message' AND (json_extract(CAST(e.body AS TEXT),'$.confined')=1 OR (json_extract(CAST(e.body AS TEXT),'$.direct')=1 AND COALESCE(json_extract(CAST(e.body AS TEXT),'$.owner'),0)!=1))", contract.PrincipalSession, session, active)
		if err != nil {
			return err
		}
		confinedSeqs := map[contract.DeliverySeq]bool{}
		activeConfined := false
		for confinedRows.Next() {
			var seq contract.DeliverySeq
			var taken sql.NullString
			if err := confinedRows.Scan(&seq, &taken); err != nil {
				confinedRows.Close()
				return err
			}
			confinedSeqs[seq] = true
			activeConfined = activeConfined || active != "" && taken.Valid && taken.String == string(active)
		}
		err = confinedRows.Err()
		confinedRows.Close()
		if err != nil {
			return err
		}
		if activeConfined {
			items = slices.DeleteFunc(items, func(v item) bool { return !v.turn.Valid || v.turn.String != string(active) })
		} else if active == "" {
			// A failed DM stays pending without a wake. It may take its own
			// scheduled retry, but cannot borrow the next input's wake.
			first := slices.IndexFunc(items, func(v item) bool { return v.wake })
			if first >= 0 && confinedSeqs[items[first].input.Seq] {
				items = items[first : first+1]
			} else {
				items = slices.DeleteFunc(items, func(v item) bool { return confinedSeqs[v.input.Seq] })
			}
		}
		if active == "" {
			var immediate bool
			for _, item := range items {
				immediate = immediate || (item.wake && item.immediate)
			}
			if !immediate {
				var ended sql.NullInt64
				if err := tx.QueryRowContext(ctx, "SELECT MAX(ended_at) FROM turns WHERE session=?", session).Scan(&ended); err != nil {
					return err
				}
				if ended.Valid && time.UnixMilli(ended.Int64).Add(InputBatchWindow).After(started.Time) {
					return nil
				}
			}
			for _, item := range items {
				if item.wake {
					active = turn
					break
				}
			}
			if active == "" {
				return nil
			}
			if stale {
				held, err := s.responsibilities(ctx, tx, []contract.SessionID{session}, terminals)
				if err != nil {
					return err
				}
				if !held[session].RunsInBox() {
					active = ""
					s.wakePending = append(s.wakePending, session)
					return nil
				}
			}
			var clearedAt int64
			if err := tx.QueryRowContext(ctx, "SELECT cleared_at FROM sessions WHERE id=?", session).Scan(&clearedAt); err != nil {
				return err
			}
			// Only this turn's own retries count towards its backoff. The
			// remaining deadlines will be restored when the turn ends.
			var attempts sql.NullInt64
			for _, v := range items {
				if v.attempts.Valid {
					attempts.Valid = true
					attempts.Int64 = max(attempts.Int64, v.attempts.Int64)
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET cleared_at=0,
 model_retry_at=CASE WHEN ?1 IS NOT NULL OR model_retry_at<0 THEN -1 ELSE 0 END,
 model_retries=coalesce(?1,0) WHERE id=?2`, attempts, session); err != nil {
				return err
			}
			if err := decision.start(ctx, tx, session, active, prev, clearedAt > 0); err != nil {
				return err
			}
			model := decision.Conversation.Model.ID
			if decision.Conversation.Harness != "" {
				harness = string(decision.Conversation.Harness)
			}
			var ids []contract.EventID
			for _, v := range items {
				// Do not index a cleared input in the new turn's transcript.
				if !v.input.Cleared {
					ids = append(ids, v.event)
				}
			}
			started.Body = contract.TurnStarted{Session: session, Turn: active, Inputs: ids}
			seq, err := s.AppendEvent(tx, started)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO turns(id,session,started_at,started_seq,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,cleared_at,harness,dispatched_model) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)", active, session, started.Time.UnixMilli(), seq, "", "", 0, 0, 0, 0, clearedAt, harness, model)
			if err != nil {
				return err
			}
			if decision.Conversation.Generation != "" {
				// The handoff link may detach before bind. Every governed turn
				// starts unadmitted, even one that could reuse a live worker.
				if decision.Conversation.Activation.Account != "" {
					if _, err := tx.ExecContext(ctx, "INSERT INTO runtime_admissions(turn) VALUES(?)", active); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(ctx, "INSERT INTO turn_conversations(turn,generation,workspace) VALUES(?,?,?)", active, decision.Conversation.Generation, decision.Conversation.Workspace); err != nil {
					return err
				}
			}
		}
		for _, v := range items {
			assigned := v.turn.Valid && contract.TurnID(v.turn.String) == active
			if assigned && !replay {
				continue
			}
			if !assigned {
				var queue *contract.TurnQueue
				if active != turn {
					q := contract.QueueSteer
					queue = &q
				}
				_, err := tx.ExecContext(ctx, "UPDATE deliveries SET state='taken',turn=?,queue=?,taken_at=? WHERE to_kind=? AND to_id=? AND seq=? AND state IN ('pending','taken')", active, queue, started.Time.UnixMilli(), contract.PrincipalSession, session, v.input.Seq)
				if err != nil {
					return err
				}
				if v.attempts.Valid {
					if _, err := tx.ExecContext(ctx, "DELETE FROM model_retry_inputs WHERE session=? AND seq=?", session, v.input.Seq); err != nil {
						return err
					}
				}
				v.input.Queue = queue
			} else if v.queue.Valid {
				q := contract.TurnQueue(v.queue.String)
				v.input.Queue = &q
			}
			if v.input.Cleared || v.receipt.Valid && v.receipt.String != decision.Conversation.Generation {
				v.input.Consumed = true
			}
			inputs = append(inputs, v.input)
		}
		return nil
	})
	decision.Turn, decision.Inputs = active, inputs
	return decision.SessionDispatch, err
}
