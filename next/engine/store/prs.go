package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// ErrPRTracked means another session already tracks this open PR.
var ErrPRTracked = errors.New("another session tracks this pull request")

// TrackedPR is one pr_owners row. Baseline means the next pass records the PR without a wake. SeenReviews is the newest
// review ID seen, because reviews have no repository feed. OwnWakeAt and MetaWakeAt are when a comment by the token's own
// account and a metadata change last woke a session, in Unix milliseconds.
type TrackedPR struct {
	contract.PrSummary
	Room     contract.RoomID
	HeadRepo contract.RepoName
	// HeadBranch is the fetched GitHub head.ref used only when tracking. It is not a push right
	// until TrackPR matches it against the tracking session's recorded branches or its descendants'.
	HeadBranch  string
	Baseline    bool
	CITold      string
	SeenReviews int64
	OwnWakeAt   int64
	Meta        ItemMeta
	MetaWakeAt  int64
}

// PRUpdate is a pass's result for one PR, read while the row's state was Was. A nil Change writes the row and tells nobody.
type PRUpdate struct {
	PR          contract.PrSummary
	Was         contract.PrState
	HeadRepo    contract.RepoName
	CITold      string
	SeenReviews int64
	OwnWakeAt   int64
	Meta        ItemMeta
	MetaWakeAt  int64
	Change      *contract.PrChange
}

// MainCI is the settled CI of a repository's default-branch head. A Result of none settles a head that has no CI and tells nobody; success, failure and cancelled settle it and become one git.main_ci_finished.
type MainCI struct {
	Repo   contract.RepoName
	Branch string
	Head   string
	Result contract.PrCI
	Runs   []contract.CIRun
	// RunsTruncated is true when the rollup holds more checks than Runs lists.
	RunsTruncated bool
}

// RepoHead is a repository's default branch head.
type RepoHead struct {
	Repo contract.RepoName
	Head string
}

const prColumns = `p.repo,p.number,p.url,p.title,p.author,p.session,p.draft,p.state,p.head,p.review,p.ci,p.merge,s.room,p.head_repo,p.baseline,p.ci_told,p.seen_reviews,p.own_wake_at,p.meta,p.meta_wake_at,coalesce(l.stack,p.stack,0),coalesce(l.position,p.position,0),coalesce(l.size,0) FROM pr_owners p JOIN sessions s ON s.id=p.session LEFT JOIN pr_stack_layers l ON l.repo=p.repo COLLATE NOCASE AND l.number=p.number`

func scanPR(row interface{ Scan(...any) error }) (TrackedPR, error) {
	var p TrackedPR
	var meta string
	err := row.Scan(&p.Repo, &p.Number, &p.URL, &p.Title, &p.Author, &p.Session, &p.Draft, &p.State, &p.Head, &p.Review, &p.CI, &p.Merge, &p.Room, &p.HeadRepo, &p.Baseline, &p.CITold, &p.SeenReviews, &p.OwnWakeAt, &meta, &p.MetaWakeAt, &p.Stack, &p.Position, &p.StackSize)
	if err != nil {
		return p, err
	}
	p.Meta, err = decodeMeta(meta)
	p.CancelledChecks = p.Meta.CancelledChecks
	return p, err
}

func (s *Store) queryPRs(ctx context.Context, query string, args ...any) ([]TrackedPR, error) {
	return queryAll(ctx, s.Read(), scanPR, query, args...)
}

// A repository's list of recent heads keeps the newest HeadsKept and none first read HeadsWithin or longer ago (spec 7.7). A head past either is
// pruned when a head is added and is not read before, and an unsettled one goes with no event.
const (
	HeadsKept   = 20
	HeadsWithin = 2 * time.Hour
)

// ListedHead is a default-branch head of the recent list, with when a pass first read it.
type ListedHead struct {
	Sha    string
	SeenAt time.Time
}

// RepoState is what is stored of a repository's default branch (spec 7.7): its head, which is empty until a poll reads one, and the heads in its recent list whose CI is not settled, oldest first.
type RepoState struct {
	Registration string // changes when a repository link is removed
	Head         string
	Unsettled    []ListedHead
}

// RepoHeads lists every repository a room lists, with its stored state. A head past the list's bounds at now is not unsettled, as it is dropped.
func (s *Store) RepoHeads(ctx context.Context, now time.Time) (map[contract.RepoName]RepoState, error) {
	rows, err := s.Read().QueryContext(ctx, "SELECT r.repo,r.main_head,COALESCE(g.generation,'') FROM repos r LEFT JOIN repo_registrations g ON g.repo=r.repo")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	heads := map[contract.RepoName]RepoState{}
	for rows.Next() {
		var repo contract.RepoName
		var state RepoState
		if err := rows.Scan(&repo, &state.Head, &state.Registration); err != nil {
			return nil, err
		}
		heads[repo] = state
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	listed, err := s.Read().QueryContext(ctx, `SELECT repo,sha,seen_at FROM repo_heads h WHERE settled=0 AND seen_at>? AND seq IN (SELECT seq FROM repo_heads WHERE repo=h.repo ORDER BY seq DESC LIMIT ?) ORDER BY seq`, now.Add(-HeadsWithin).UnixMilli(), HeadsKept)
	if err != nil {
		return nil, err
	}
	defer listed.Close()
	for listed.Next() {
		var repo contract.RepoName
		var head ListedHead
		var seenAt int64
		if err := listed.Scan(&repo, &head.Sha, &seenAt); err != nil {
			return nil, err
		}
		head.SeenAt = time.UnixMilli(seenAt)
		state := heads[repo]
		state.Unsettled = append(state.Unsettled, head)
		heads[repo] = state
	}
	return heads, listed.Err()
}

// TrackedPRs lists every tracked PR. A merged or closed one is read no more, but a feed can still reopen it.
func (s *Store) TrackedPRs(ctx context.Context) ([]TrackedPR, error) {
	return s.queryPRs(ctx, `SELECT `+prColumns+` ORDER BY p.repo,p.number`)
}

// RoomPRs lists a room's PRs, or every room's when room is empty. all adds merged and closed ones, newest numbers first.
func (s *Store) RoomPRs(ctx context.Context, room contract.RoomID, repo contract.RepoName, all bool) ([]TrackedPR, error) {
	return s.queryPRs(ctx, `SELECT `+prColumns+` WHERE (?1='' OR s.room=?1) AND (?2='' OR p.repo=?2 COLLATE NOCASE)
		AND (?3 OR p.state='open') ORDER BY p.state='open' DESC,p.repo,p.number DESC LIMIT 500`, room, repo, all)
}

// PR reads one tracked PR by its case-insensitive GitHub identity, refusing ambiguous legacy rows.
func (s *Store) PR(ctx context.Context, repo contract.RepoName, number int) (TrackedPR, error) {
	return scanPR(s.Read().QueryRowContext(ctx, `SELECT `+prColumns+` WHERE p.repo=? COLLATE NOCASE AND p.number=? AND (SELECT count(*) FROM pr_owners WHERE repo=? COLLATE NOCASE AND number=?)=1`, repo, number, repo, number))
}

// A task's sessions stay open but can no longer follow their watches. Even a
// closed PR or issue can reopen, so transfer every row as session close does.
func (s *Store) settleTaskWatches(ctx context.Context, tx *sql.Tx, lead, root contract.SessionID, at time.Time) error {
	const members = "SELECT session FROM task_sessions WHERE lead=?"
	for _, table := range []string{"pr_owners", "issue_owners"} {
		if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET session=? WHERE session IN ("+members+")", root, lead); err != nil {
			return err
		}
	}
	return s.withdrawPendingQuestions(ctx, tx, at, members, lead)
}

// A GitHub response can arrive after settlement or before a delayed expiry
// timer transfers the watches. In either case the task lead's parent is root.
func watchOwner(ctx context.Context, tx *sql.Tx, session contract.SessionID) (contract.SessionID, error) {
	if err := checkTaskAdmission(ctx, tx, session); !errors.Is(err, ErrTaskEnded) {
		return session, err
	}
	var root contract.SessionID
	err := tx.QueryRowContext(ctx, `SELECT s.parent FROM task_sessions m JOIN sessions s ON s.id=m.lead WHERE m.session=?`, session).Scan(&root)
	return root, err
}

// RecordPROpen makes session the owner of a PR and appends its event and deliveries in one transaction.
// The goal and approved head start empty. A new PR has no baseline: everything the poll sees on it is news.
func (s *Store) RecordPROpen(ctx context.Context, repo contract.RepoName, number int, session contract.SessionID, branch, title, url string, event contract.Event, deliveries []contract.Delivery) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, exists, err := prClaimRepo(ctx, tx, repo, number)
		if err != nil {
			return err
		}
		if exists {
			return ErrPRTracked
		}
		// The nearest open session owns the PR. Notify the nearest open parent,
		// which can be that same session if the opener closed while GitHub replied.
		var owner, recipient contract.SessionID
		err = tx.QueryRowContext(ctx, `WITH RECURSIVE ancestors(id,parent,closed_at,depth) AS (
 SELECT id,parent,closed_at,0 FROM sessions WHERE id=?
 UNION ALL SELECT s.id,s.parent,s.closed_at,a.depth+1 FROM sessions s JOIN ancestors a ON s.id=a.parent
) SELECT id,COALESCE((SELECT id FROM ancestors WHERE closed_at IS NULL AND depth>0 ORDER BY depth LIMIT 1),'')
 FROM ancestors WHERE closed_at IS NULL ORDER BY depth LIMIT 1`, session).Scan(&owner, &recipient)
		if err != nil {
			return err
		}
		if target, err := watchOwner(ctx, tx, owner); err != nil {
			return err
		} else if target != owner {
			owner, recipient = target, target
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO pr_owners(repo,number,session,goal,approved_head,branch,head_repo,title,url,baseline) VALUES(?,?,?,'','',?,?,?,?,0)", repo, number, owner, branch, repo, title, url); err != nil {
			return err
		}
		seq, err := s.AppendEvent(tx, event)
		if err != nil {
			return err
		}
		if recipient != "" {
			deliveries = append(deliveries, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: recipient}, Surface: contract.SurfaceSession, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}, Wake: true})
		}
		for _, delivery := range deliveries {
			if err := s.InsertDelivery(ctx, tx, seq, event.Body, delivery); err != nil {
				return err
			}
		}
		return nil
	})
}

// TrackPR adds a PR with a baseline, so what it already shows wakes nobody. A same-repository head can
// recover a push right only from a branch recorded for this session or its descendants (including closed ones).
// A merged or closed row can be tracked again.
// TrackPR may require that the session's room still lists the repository. The owner may track an unlisted repository.
func (s *Store) TrackPR(ctx context.Context, pr TrackedPR, requireListed bool) error {
	meta, err := encodeMeta(pr.Meta)
	if err != nil {
		return err
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		if err := checkTaskAdmission(ctx, tx, pr.Session); err != nil {
			return err
		}
		if requireListed {
			if err := requireTrackerRepo(ctx, tx, pr.Session, pr.Repo, pr.HeadRepo); err != nil {
				return err
			}
		}
		recorded, exists, err := prClaimRepo(ctx, tx, pr.Repo, pr.Number)
		if err != nil {
			return err
		}
		if exists {
			pr.Repo = recorded
		}
		branch := ""
		if pr.HeadBranch != "" && strings.EqualFold(string(pr.HeadRepo), string(pr.Repo)) {
			// This is narrower than team push access: a sibling's or ancestor's branch cannot be claimed by tracking.
			var recorded bool
			err := tx.QueryRowContext(ctx, `WITH RECURSIVE descendants(id,room) AS (
 SELECT id,room FROM sessions WHERE id=?
 UNION ALL SELECT s.id,s.room FROM sessions s JOIN descendants d ON s.parent=d.id AND s.room=d.room
 ) SELECT EXISTS(SELECT 1 FROM session_branches b JOIN descendants d ON d.id=b.session
 WHERE b.repo=? COLLATE NOCASE AND b.branch=?)`, pr.Session, pr.Repo, pr.HeadBranch).Scan(&recorded)
			if err != nil {
				return err
			}
			if recorded {
				branch = pr.HeadBranch
			}
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO pr_owners(repo,number,session,goal,approved_head,branch,head_repo,url,title,author,draft,state,head,meta,stack,position) VALUES(?,?,?,'','',?,?,?,?,?,?,?,?,?,(SELECT stack FROM pr_stack_layers WHERE repo=? COLLATE NOCASE AND number=?),(SELECT position FROM pr_stack_layers WHERE repo=? COLLATE NOCASE AND number=?))
ON CONFLICT(repo,number) DO UPDATE SET branch=CASE WHEN session=excluded.session AND branch<>'' THEN branch ELSE excluded.branch END,session=excluded.session,approved_head='',
head_repo=excluded.head_repo,url=excluded.url,title=excluded.title,author=excluded.author,draft=excluded.draft,state=excluded.state,head=excluded.head,
stack=excluded.stack,position=excluded.position,review='',ci='',merge='',ci_told='',seen_reviews=0,own_wake_at=0,meta=excluded.meta,meta_wake_at=0,baseline=1 WHERE state<>'open'`,
			pr.Repo, pr.Number, pr.Session, branch, pr.HeadRepo, pr.URL, pr.Title, pr.Author, pr.Draft, pr.State, pr.Head, meta, pr.Repo, pr.Number, pr.Repo, pr.Number)
		if err != nil {
			return err
		}
		return s.refuseOtherOwner(ctx, tx, result, "pr_owners", pr.Repo, pr.Number, pr.Session, ErrPRTracked)
	})
}

// refuseOtherOwner reads an insert that leaves an open row alone: tracking twice is fine, but the row may be another session's.
func (s *Store) refuseOtherOwner(ctx context.Context, tx *sql.Tx, result sql.Result, table string, repo contract.RepoName, number int, session contract.SessionID, taken error) error {
	if n, err := result.RowsAffected(); err != nil || n == 1 {
		return err
	}
	var owner contract.SessionID
	if err := tx.QueryRowContext(ctx, "SELECT session FROM "+table+" WHERE repo=? AND number=?", repo, number).Scan(&owner); err != nil {
		return err
	}
	if owner != session {
		return taken
	}
	return nil
}

// UntrackPR stops tracking a PR.
func (s *Store) UntrackPR(ctx context.Context, repo contract.RepoName, number int) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM pr_owners WHERE repo=? AND number=?", repo, number)
		return err
	})
}

// recipient finds who hears about a PR or an issue: its owner, or the nearest open ancestor if the owner has closed.
func recipient(table string) string {
	return `WITH RECURSIVE ancestors(id,parent,closed_at,room,depth) AS (
	SELECT s.id,s.parent,s.closed_at,s.room,0 FROM ` + table + ` p JOIN sessions s ON s.id=p.session WHERE p.repo=? AND p.number=?
	UNION ALL SELECT s.id,s.parent,s.closed_at,s.room,a.depth+1 FROM sessions s JOIN ancestors a ON s.id=a.parent
) SELECT id,room FROM ancestors WHERE closed_at IS NULL ORDER BY depth LIMIT 1`
}

// acted finds the action behind a change's kind, for who did it. A read that found a close has none.
func acted(actions []contract.GitHubItem, item contract.GitHubItem) contract.GitHubItem {
	for _, action := range actions {
		if action.Action == item.Action {
			item.Actor, item.Outside = action.Actor, action.Outside
		}
	}
	return item
}

// prEvents are what a change states to subscribers. The github.pr.changed beside them is what tells the owner, so they stay undelivered here.
func prEvents(change contract.PrChange) []contract.EventBody {
	var bodies []contract.EventBody
	pr := change.PR
	item := contract.GitHubItem{Repo: pr.Repo, Number: pr.Number, Kind: contract.GitHubPR, Session: pr.Session, Author: pr.Author, URL: pr.URL}
	for _, kind := range change.Kinds {
		switch kind {
		case contract.PrChangeMerged, contract.PrChangeClosed:
			item.Action = contract.GitHubAction(kind)
			bodies = append(bodies, acted(change.Actions, item).Event())
		case contract.PrChangeCIFailed, contract.PrChangeCIPassed, contract.PrChangeCICancelled:
			bodies = append(bodies, contract.CIFinished{Repo: pr.Repo, Number: pr.Number, Session: pr.Session, URL: pr.URL, Head: pr.Head, Result: pr.CI})
		}
	}
	return bodies
}

// appendEngineEvent adds an event from the engine.
func (s *Store) appendEngineEvent(tx *sql.Tx, room contract.RoomID, at time.Time, body contract.EventBody) (int64, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return 0, err
	}
	return s.AppendEvent(tx, contract.Event{ID: contract.EventID("ev_" + hex.EncodeToString(id[:])), Room: room, Time: at, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: body})
}

// moveRepoHead stores a head a poll read. The first head ever read is no move. A move is one event in the repository's
// default room, where the default subscription wakes root, and one quiet delivery to the root of each other room that
// lists the repository (spec 7.6). A repository no room lists has no row and no one to tell.
func (s *Store) moveRepoHead(ctx context.Context, tx *sql.Tx, head RepoHead, at time.Time) error {
	var previous string
	var room contract.RoomID
	err := tx.QueryRowContext(ctx, "SELECT main_head,default_room FROM repos WHERE repo=?", head.Repo).Scan(&previous, &room)
	if errors.Is(err, sql.ErrNoRows) || err == nil && previous == head.Head {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE repos SET main_head=? WHERE repo=?", head.Head, head.Repo); err != nil {
		return err
	}
	// The first head ever read starts settled, so enabling git.main_ci_finished reports nothing from before it. A later one waits for its CI, and the list is pruned with it.
	if _, err := tx.ExecContext(ctx, "INSERT INTO repo_heads(repo,sha,seen_at,settled) VALUES(?,?,?,?) ON CONFLICT(repo,sha) DO NOTHING", head.Repo, head.Head, at.UnixMilli(), previous == ""); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM repo_heads WHERE repo=?1 AND (seen_at<=?2 OR seq NOT IN (SELECT seq FROM repo_heads WHERE repo=?1 ORDER BY seq DESC LIMIT ?3))", head.Repo, at.Add(-HeadsWithin).UnixMilli(), HeadsKept); err != nil {
		return err
	}
	if previous == "" {
		return nil
	}
	body := contract.GitMainUpdated{Repo: head.Repo, Head: head.Head}
	seq, err := s.appendEngineEvent(tx, room, at, body)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT s.id FROM room_repos r JOIN sessions s ON s.room=r.room WHERE r.repo=? AND r.room<>? AND s.parent IS NULL AND s.closed_at IS NULL", head.Repo, room)
	if err != nil {
		return err
	}
	var roots []contract.SessionID
	for rows.Next() {
		var root contract.SessionID
		if err := rows.Scan(&root); err != nil {
			rows.Close()
			return err
		}
		roots = append(roots, root)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, root := range roots {
		if err := s.InsertDelivery(ctx, tx, seq, body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: root}, Surface: contract.SurfaceEngine, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}}); err != nil {
			return err
		}
	}
	return nil
}

// GitHubPass is what one pass found, across every repository it read.
type GitHubPass struct {
	Registrations map[contract.RepoName]string // repository identities captured before polling; empty identity means unlisted
	RoomPRs       []RoomPRPass
	PRs           []PRUpdate
	Issues        []IssueUpdate
	Heads         []RepoHead
	MainCIs       []MainCI
	Feeds         []GitHubFeed          // cursors that moved
	Items         []contract.GitHubItem // what no session tracks
}

// ApplyPRPoll writes one pass and its events in one transaction with the cursors that found them, so a restart can neither
// lose a wake nor repeat one. Each recipient gets one delivered event for the pass, whatever moved for it: github.pr.changed if any
// of its PRs did, with its issues inside, and otherwise github.issue.changed. A pass that moved both also commits an undelivered
// github.issue.changed, as github.pr.merged sits beside github.pr.changed, so a subscriber sees every issue change. A row that went away meanwhile
// drops out.
func (s *Store) ApplyPRPoll(ctx context.Context, pass GitHubPass, at time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		stale := map[contract.RepoName]bool{}
		for repo, was := range pass.Registrations {
			var now string
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT generation FROM repo_registrations WHERE repo=?),'')`, repo).Scan(&now); err != nil {
				return err
			}
			if now != was {
				stale[repo] = true
			}
		}
		if len(stale) > 0 {
			pass.RoomPRs = slices.DeleteFunc(pass.RoomPRs, func(row RoomPRPass) bool { return stale[row.Repo] })
			pass.PRs = slices.DeleteFunc(pass.PRs, func(row PRUpdate) bool { return stale[row.PR.Repo] })
			pass.Issues = slices.DeleteFunc(pass.Issues, func(row IssueUpdate) bool { return stale[row.Issue.Repo] })
			pass.Heads = slices.DeleteFunc(pass.Heads, func(row RepoHead) bool { return stale[row.Repo] })
			pass.MainCIs = slices.DeleteFunc(pass.MainCIs, func(row MainCI) bool { return stale[row.Repo] })
			pass.Feeds = slices.DeleteFunc(pass.Feeds, func(row GitHubFeed) bool { return stale[row.Repo] })
			pass.Items = slices.DeleteFunc(pass.Items, func(row contract.GitHubItem) bool { return stale[row.Repo] })
		}
		for i := range pass.RoomPRs {
			changes := pass.RoomPRs[i].Changes[:0]
			for _, change := range pass.RoomPRs[i].Changes {
				duplicate := false
				for _, update := range pass.PRs {
					if update.Change != nil && update.PR.Repo == change.PR.Repo && update.PR.Number == change.PR.Number {
						var room contract.RoomID
						err := tx.QueryRowContext(ctx, recipient("pr_owners"), change.PR.Repo, change.PR.Number).Scan(new(contract.SessionID), &room)
						if err != nil && !errors.Is(err, sql.ErrNoRows) {
							return err
						}
						duplicate = err == nil && room == pass.RoomPRs[i].Room
						break
					}
				}
				if !duplicate {
					changes = append(changes, change)
				}
			}
			pass.RoomPRs[i].Changes = changes
		}
		if err := s.applyRoomPRs(ctx, tx, pass.RoomPRs, at); err != nil {
			return err
		}
		type batch struct {
			session contract.SessionID
			room    contract.RoomID
			changes []contract.PrChange
			issues  []contract.IssueChange
		}
		var batches []*batch
		bySession := map[contract.SessionID]*batch{}
		// batchFor finds the batch of whoever hears about a row that changed, or nil if nobody can.
		batchFor := func(result sql.Result, table string, repo contract.RepoName, number int) (*batch, error) {
			if n, err := result.RowsAffected(); err != nil || n == 0 {
				return nil, err
			}
			var session contract.SessionID
			var room contract.RoomID
			err := tx.QueryRowContext(ctx, recipient(table), repo, number).Scan(&session, &room)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			session, err = watchOwner(ctx, tx, session)
			if err != nil {
				return nil, err
			}
			group := bySession[session]
			if group == nil {
				group = &batch{session: session, room: room}
				bySession[session] = group
				batches = append(batches, group)
			}
			return group, nil
		}
		for _, update := range pass.PRs {
			pr := update.PR
			meta, err := encodeMeta(update.Meta)
			if err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `UPDATE pr_owners SET head_repo=?,url=?,title=?,author=?,draft=?,state=?,head=?,review=?,ci=?,merge=?,ci_told=?,seen_reviews=?,own_wake_at=?,meta=?,meta_wake_at=?,baseline=0 WHERE repo=? AND number=? AND state=?`,
				update.HeadRepo, pr.URL, pr.Title, pr.Author, pr.Draft, pr.State, pr.Head, pr.Review, pr.CI, pr.Merge, update.CITold, update.SeenReviews, update.OwnWakeAt, meta, update.MetaWakeAt, pr.Repo, pr.Number, update.Was)
			if err != nil {
				return err
			}
			if update.Change == nil {
				continue
			}
			group, err := batchFor(result, "pr_owners", pr.Repo, pr.Number)
			if err != nil {
				return err
			}
			if group != nil {
				change := *update.Change
				change.PR.Session = group.session
				group.changes = append(group.changes, change)
			}
		}
		for _, update := range pass.Issues {
			issue := update.Issue
			meta, err := encodeMeta(update.Meta)
			if err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `UPDATE issue_owners SET url=?,title=?,author=?,state=?,own_wake_at=?,meta=?,meta_wake_at=?,baseline=0 WHERE repo=? AND number=? AND state=?`,
				issue.URL, issue.Title, issue.Author, issue.State, update.OwnWakeAt, meta, update.MetaWakeAt, issue.Repo, issue.Number, update.Was)
			if err != nil {
				return err
			}
			if update.Change == nil {
				continue
			}
			group, err := batchFor(result, "issue_owners", issue.Repo, issue.Number)
			if err != nil {
				return err
			}
			if group != nil {
				change := *update.Change
				change.Issue.Session = group.session
				group.issues = append(group.issues, change)
			}
		}
		for _, group := range batches {
			var body interface {
				contract.EventBody
				WakesOwner() bool
			} = contract.IssueChanged{Session: group.session, Changes: group.issues}
			if len(group.changes) > 0 {
				body = contract.PrChanged{Session: group.session, Changes: group.changes, Issues: group.issues}
			}
			seq, err := s.appendEngineEvent(tx, group.room, at, body)
			if err != nil {
				return err
			}
			if body.WakesOwner() {
				reply, err := NoticeReply(ctx, tx, group.session)
				if err != nil {
					return err
				}
				if err := s.InsertDelivery(ctx, tx, seq, body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: group.session}, Surface: contract.SurfaceEngine, Reply: reply, Wake: true}); err != nil {
					return err
				}
			}
			events := []contract.EventBody{}
			if len(group.changes) > 0 && len(group.issues) > 0 {
				events = append(events, contract.IssueChanged{Session: group.session, Changes: group.issues})
			}
			for _, change := range group.changes {
				events = append(events, prEvents(change)...)
			}
			for _, change := range group.issues {
				if issue := change.Issue; slices.Contains(change.Kinds, contract.PrChangeClosed) {
					item := contract.GitHubItem{Repo: issue.Repo, Number: issue.Number, Kind: contract.GitHubIssue, Action: contract.GitHubClosed, Session: issue.Session, Author: issue.Author, URL: issue.URL}
					events = append(events, acted(change.Actions, item).Event())
				}
			}
			for _, event := range events {
				if _, err := s.appendEngineEvent(tx, group.room, at, event); err != nil {
					return err
				}
			}
		}
		for _, head := range pass.Heads {
			if err := s.moveRepoHead(ctx, tx, head, at); err != nil {
				return err
			}
		}
		// A head is settled once: the update changes the row only for a listed head not yet settled, so only that pass writes its event, and a pruned head has none.
		for _, ci := range pass.MainCIs {
			var room contract.RoomID
			err := tx.QueryRowContext(ctx, "UPDATE repo_heads SET settled=1 WHERE repo=?1 AND sha=?2 AND settled=0 RETURNING (SELECT default_room FROM repos WHERE repo=?1)", ci.Repo, ci.Head).Scan(&room)
			if errors.Is(err, sql.ErrNoRows) || err == nil && ci.Result == contract.PrCINone {
				continue
			}
			if err != nil {
				return err
			}
			if _, err := s.appendEngineEvent(tx, room, at, contract.GitMainCIFinished{Repo: ci.Repo, Branch: ci.Branch, Sha: ci.Head, Result: ci.Result, Runs: ci.Runs, RunsTruncated: ci.RunsTruncated}); err != nil {
				return err
			}
		}
		if err := s.appendItems(ctx, tx, pass.Items, at); err != nil {
			return err
		}
		return saveFeeds(ctx, tx, pass.Feeds)
	})
}

// OwnsPRBranch reports whether a session, an ancestor or a session in its parent's subtree
// owns an open PR on this branch. A session with no parent uses its own subtree.
func (s *Store) OwnsPRBranch(ctx context.Context, repo contract.RepoName, session contract.SessionID, branch string) (bool, error) {
	var found bool
	err := s.Read().QueryRowContext(ctx, `WITH RECURSIVE up(id) AS (SELECT parent FROM sessions WHERE id=? AND parent IS NOT NULL UNION SELECT s.parent FROM sessions s JOIN up ON s.id=up.id WHERE s.parent IS NOT NULL),
down(id) AS (SELECT coalesce(parent,id) FROM sessions WHERE id=? UNION SELECT s.id FROM sessions s JOIN down ON s.parent=down.id)
SELECT ?<>'' AND (EXISTS(SELECT 1 FROM pr_owners WHERE repo=? AND session=? AND branch=? AND state='open')
 OR EXISTS(SELECT 1 FROM pr_owners WHERE repo=? AND branch=? AND state='open' AND session IN (SELECT id FROM up UNION SELECT id FROM down)))`, session, session, session, repo, session, branch, repo, branch).Scan(&found)
	return found, err
}

// OwnsPR reports whether exactly one recorded PR has this identity and its owner is this session or a descendant of it, including closed PRs.
// GitHub repository names are case-insensitive; recorded names preserve their supplied spelling.
func (s *Store) OwnsPR(ctx context.Context, repo contract.RepoName, session contract.SessionID, number int) (bool, error) {
	var found bool
	// The owner's ancestors manage it too, as a parent manages its children; an ambiguous identity still answers no.
	err := s.Read().QueryRowContext(ctx, `WITH owner AS (SELECT CASE WHEN count(*)=1 THEN min(session) END AS id FROM pr_owners WHERE repo=? COLLATE NOCASE AND number=?),
up(id) AS (SELECT id FROM owner WHERE id IS NOT NULL UNION SELECT s.parent FROM sessions s JOIN up ON s.id=up.id WHERE s.parent IS NOT NULL)
SELECT ?<>'' AND EXISTS(SELECT 1 FROM up WHERE id=?)`, repo, number, session, session).Scan(&found)
	return found, err
}

// prClaimRepo resolves a GitHub PR identity inside the serialized write transaction.
// Preserve the existing spelling so a claim uses the existing primary key. Historical
// case-collisions are ambiguous even when their sessions match; never pick a winner.
func prClaimRepo(ctx context.Context, tx *sql.Tx, repo contract.RepoName, number int) (contract.RepoName, bool, error) {
	var count int
	var recorded contract.RepoName
	err := tx.QueryRowContext(ctx, "SELECT count(*),coalesce(min(repo),'') FROM pr_owners WHERE repo=? COLLATE NOCASE AND number=?", repo, number).Scan(&count, &recorded)
	if err != nil {
		return "", false, err
	}
	if count > 1 {
		return "", false, ErrPRTracked
	}
	return recorded, count == 1, nil
}
