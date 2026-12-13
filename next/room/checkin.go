package room

import (
	"cmp"
	"slices"
	"time"

	"github.com/resident-labs/dyna/contract"
)

const (
	// CheckinInterval is the least time between two check-ins to one session. Each one costs a model turn.
	CheckinInterval = 30 * time.Minute
	// CheckinIdle is how long a goal holder may sit still before its parent hears of it.
	CheckinIdle = 30 * time.Minute
	// CheckinEscalate is how long one ancestor has with a stall before the next one up hears of it.
	CheckinEscalate = time.Hour
	// CheckinStuck is how long a box start may last before its goal holder counts as blocked.
	CheckinStuck = 2 * time.Hour
	// CheckinHung is how long a running turn may go without a tool call or a model request before its goal holder counts as
	// blocked: a live turn makes one far sooner, since a tool call moves to the background after 30 s.
	CheckinHung = 30 * time.Minute
	// CheckinRows caps the rows one check-in shows.
	CheckinRows = 12
)

// CheckinSession holds what the engine knows about one open session of a room when it plans check-ins.
type CheckinSession struct {
	ID      contract.SessionID
	Parent  contract.SessionID
	Name    string
	Closing bool

	Box        contract.BoxState
	BoxChanged time.Time // when the box reached its state
	Turn       bool      // a turn is running
	Serving    bool      // that turn is a workflow service's, which runs for as long as the service does and so is never stalled
	Last       time.Time // when the running turn last used a tool or else started, the last turn ended, or the session was created
	Failed     bool      // the last turn failed
	Retrying   bool      // a model retry is scheduled
	Jobs       int       // background shell jobs still running, each of which wakes the session when it ends
	PRs        int       // open tracked PRs whose CI or review wakes the session
	Pending    bool      // a waking input or a running operation will move it
	Asking     bool      // it has an open question for the owner; a report says so, and it excuses nothing
	Blocked    bool      // one of those questions left it nothing safe to do, so only the answer will move it
	Waiting    time.Time // when its oldest undecided operation was asked; zero for none

	// A session with no goal reports nothing. Goal is its oldest active goal with
	// an open item, or its oldest active goal if none has open items.
	Goal     contract.GoalID
	Text     string
	Open     int
	Total    int       // all checklist items, including done and dropped
	Progress time.Time // the newest change to any goal it holds
	Silent   bool      // its last turn ended with an open goal and no reply

	Told   int       // how many ancestors have heard of this stall
	ToldAt time.Time // when the last of them did

	Reported time.Time // when it last received a check-in or failure notice
	Unread   bool      // that report has not reached the model

	Failure     string // FailureBox, FailureTurn, or empty
	FailureTold string // the failure its ancestors already know of
	BoxID       contract.BoxID
	Host        contract.HostName
	BoxQuiet    bool // a stop or close is in progress
}

// A session's failure, the same one until it recovers, so a run of failed retries is told once.
const (
	FailureBox  = "box"
	FailureTurn = "turn"
)

// FailureLostWait lets a disconnected agent reconnect or the engine recover its box before asking for help.
const FailureLostWait = 2 * time.Minute

// FailureSettle is how long a box must stay up after a failure before it counts as recovered. A box that comes back and goes
// again within it, as on a host that keeps dropping out, is the failure its ancestors already heard of, not a new one.
const FailureSettle = 10 * time.Minute

// recovering reports a box failure that is told and whose box is back, but not for long enough to count as recovered. The
// record stays until then, along with any turn the box took down.
func (s CheckinSession) recovering(now time.Time) bool {
	return s.Failure != FailureBox && s.FailureTold == FailureBox && now.Sub(s.BoxChanged) < FailureSettle
}

// canRead reports whether a report sent here would reach a model.
func (s CheckinSession) canRead(now time.Time) bool {
	broken := s.Box == contract.BoxFailed || s.Box == contract.BoxLost
	return !s.Closing && !broken && (!s.Unread || now.Sub(s.Reported) < CheckinEscalate)
}

// CheckinPlan is one report to send, with the new told count of each child in it.
type CheckinPlan struct {
	To       contract.SessionID
	Children []contract.CheckinChild
	Told     map[contract.SessionID]int
}

// stillness says how a session that is not moving sits: a state, why, and since when. moving is true while something will
// still move it. Past CheckinStuck a box start, and past CheckinHung a quiet turn, no longer counts as moving.
func (s CheckinSession) stillness(now time.Time) (state contract.CheckinState, reason string, since time.Time, moving bool) {
	stuck := func(from time.Time) bool { return now.Sub(from) >= CheckinStuck }
	switch s.Box {
	case contract.BoxFailed, contract.BoxLost:
		return contract.CheckinBlocked, "its box failed", s.BoxChanged, false
	case contract.BoxPending, contract.BoxCreating, contract.BoxStarting:
		return contract.CheckinBlocked, "its box has not started", s.BoxChanged, !stuck(s.BoxChanged)
	}
	switch {
	case s.Serving:
		return contract.CheckinIdle, "", s.Last, false
	case s.Turn:
		return contract.CheckinBlocked, "its turn has made no tool call or model request in that time and may be hung; stop the session, and close it if a stop does not clear it", s.Last, now.Sub(s.Last) < CheckinHung
	case s.Pending, s.Retrying, s.Blocked, s.Jobs > 0:
		return "", "", time.Time{}, true
	case s.Failed:
		return contract.CheckinBlocked, "its last turn failed", s.Last, false
	case s.PRs > 0, !s.Waiting.IsZero():
		return "", "", time.Time{}, true
	case s.Box == contract.BoxStopped:
		return contract.CheckinStopped, "", s.Last, false
	}
	return contract.CheckinIdle, "", s.Last, false
}

// PlanCheckins picks who hears of which stalled session now. A stall is a goal holder that nothing moves, with nothing
// moving below it either: a lead that waits on working children is not stalled. Each stall goes to the parent once, then up
// one ancestor per CheckinEscalate until root has it. Time alone drives that, so a parent that never ends its turn cannot
// hold a stall back. The caller resets Told when the goal moves on.
func PlanCheckins(sessions []CheckinSession, now time.Time) []CheckinPlan {
	byID := make(map[contract.SessionID]*CheckinSession, len(sessions))
	for i := range sessions {
		byID[sessions[i].ID] = &sessions[i]
	}
	busyBelow := make(map[contract.SessionID]bool)
	for _, s := range sessions {
		if _, _, _, moving := s.stillness(now); moving {
			for p := byID[s.Parent]; p != nil && !busyBelow[p.ID]; p = byID[p.Parent] {
				busyBelow[p.ID] = true
			}
		}
	}
	plans := make(map[contract.SessionID]*CheckinPlan)
	for _, s := range sessions {
		if s.Goal == "" || s.Serving || s.Closing || busyBelow[s.ID] || s.Failure != "" && s.Failure != s.FailureTold {
			continue // A failure goes out as its own notice, first.
		}
		if s.Total > 0 && s.Open == 0 {
			continue // A settled checklist waits for new work.
		}
		state, reason, since, moving := s.stillness(now)
		if moving {
			continue
		}
		if s.Total == 0 && !s.Silent && !s.Failed && state != contract.CheckinBlocked {
			continue // A standing session with no checklist waits cleanly between tasks.
		}
		if s.Progress.After(since) {
			since = s.Progress
		}
		// A silent turn counts until someone records progress after it.
		if silent := s.Silent && !s.Progress.After(s.Last); !silent && now.Sub(since) < CheckinIdle {
			continue
		}
		if s.Told > 0 && now.Sub(s.ToldAt) < CheckinEscalate {
			continue
		}
		var above []*CheckinSession
		for p := byID[s.Parent]; p != nil; p = byID[p.Parent] {
			above = append(above, p)
		}
		for i := s.Told; i < len(above); i++ {
			to := above[i]
			if !to.canRead(now) {
				continue // The stall goes past it.
			}
			plan := plans[to.ID]
			if plan == nil {
				if to.Unread || now.Sub(to.Reported) < CheckinInterval {
					break
				}
				plan = &CheckinPlan{To: to.ID, Told: make(map[contract.SessionID]int)}
				plans[to.ID] = plan
			}
			child := contract.CheckinChild{Session: s.ID, Name: s.Name, State: state, Reason: reason, Idle: contract.DurationMS(now.Sub(since).Milliseconds()), Silent: s.Silent, Asking: s.Asking, Goal: s.Goal, Text: s.Text, Open: s.Open}
			if i > 0 {
				child.Parent = byID[s.Parent].Name
			}
			plan.Children = append(plan.Children, child)
			plan.Told[s.ID] = i + 1
			break
		}
	}
	result := make([]CheckinPlan, 0, len(plans))
	for _, plan := range plans {
		slices.SortFunc(plan.Children, func(a, b contract.CheckinChild) int {
			return cmp.Or(cmp.Compare(b.Idle, a.Idle), cmp.Compare(a.Session, b.Session))
		})
		result = append(result, *plan)
	}
	slices.SortFunc(result, func(a, b CheckinPlan) int { return cmp.Compare(a.To, b.To) })
	return result
}

// FailurePlan is one failure notice to send, with the told count of each session in it.
type FailurePlan struct {
	To       contract.SessionID
	Failures []contract.SessionFailure
	Told     map[contract.SessionID]int
}

// PlanFailures sends box failures to room root, which can coordinate recovery across the whole tree.
// Failed turns go to the nearest ancestor that can read, with root as the last resort. A failure stays
// recorded until recovery; neither a flapping box nor a turn it took down is another failure.
func PlanFailures(sessions []CheckinSession, now time.Time) (plans []FailurePlan, settled map[contract.SessionID]string) {
	byID := make(map[contract.SessionID]*CheckinSession, len(sessions))
	for i := range sessions {
		byID[sessions[i].ID] = &sessions[i]
	}
	settled = make(map[contract.SessionID]string)
	index := make(map[contract.SessionID]int)
	for _, s := range sessions {
		if s.Parent == "" || s.Closing || s.Failure == s.FailureTold || s.recovering(now) {
			continue
		}
		if s.Failure == "" || s.Failure == FailureTurn && s.FailureTold == FailureBox {
			settled[s.ID] = s.Failure
			continue
		}
		var above []*CheckinSession
		for p := byID[s.Parent]; p != nil; p = byID[p.Parent] {
			above = append(above, p)
		}
		if len(above) == 0 {
			continue
		}
		at := len(above) - 1
		if s.Failure == FailureBox {
			root := above[at]
			if s.BoxQuiet || s.Box == contract.BoxLost && now.Sub(s.BoxChanged) < FailureLostWait ||
				root.Parent != "" || root.Closing || root.BoxQuiet || root.Box == contract.BoxFailed || root.Box == contract.BoxLost {
				continue // Leave it untold until root can act, unless the box comes back first.
			}
		} else if reader := slices.IndexFunc(above, func(p *CheckinSession) bool { return p.canRead(now) }); reader >= 0 {
			at = reader
		}
		settled[s.ID] = s.Failure
		to := above[at]
		i, ok := index[to.ID]
		if !ok {
			i = len(plans)
			index[to.ID] = i
			plans = append(plans, FailurePlan{To: to.ID, Told: make(map[contract.SessionID]int)})
		}
		failure := contract.SessionFailure{Session: s.ID, Name: s.Name}
		if s.Failure == FailureBox {
			failure.Box, failure.BoxID, failure.Host = s.Box, s.BoxID, s.Host
		}
		if at > 0 {
			failure.Parent = byID[s.Parent].Name
		}
		plans[i].Failures = append(plans[i].Failures, failure)
		plans[i].Told[s.ID] = max(s.Told, at+1)
	}
	return plans, settled
}
