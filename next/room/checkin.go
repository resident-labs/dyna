package room

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
)

const (
	// CheckinEscalate is how long a session may leave a report unread before the next one goes past it.
	CheckinEscalate = time.Hour
	// CheckinHung is how long a running turn may go without a tool call or a model request before it no longer counts as
	// running: a live turn makes one far sooner, since a tool call moves to the background after 30 s.
	CheckinHung = 30 * time.Minute
	// TodoSettle is how long a turn's end settles before Dyna looks at the list, so a job or a CI run it started shows up.
	TodoSettle = time.Minute
	// TodoWait is how long a step may wait before whoever the agent reports to hears of it. A report that goes out anyway
	// takes along the steps that get there within TodoTogether.
	TodoWait     = 30 * time.Minute
	TodoTogether = 10 * time.Minute
	// TodoNudges is how often Dyna nudges a session until somebody else writes to it, however often it changes its list.
	TodoNudges = 3
	// TodoAsk is how long a turn may run in a session without a list before Dyna asks for one.
	TodoAsk = 20 * time.Minute
)

// CheckinSession holds what the engine knows about one open session of a room when it plans failure notices and looks at lists.
type CheckinSession struct {
	ID      contract.SessionID
	Parent  contract.SessionID
	Name    string
	Closing bool

	Box        contract.BoxState
	BoxChanged time.Time            // when the box reached its state
	Turn       contract.TurnID      // the running turn, or empty
	Started    time.Time            // when the running turn started
	Last       time.Time            // when the running turn last used a tool or else started, or the last turn ended
	Outcome    contract.TurnOutcome // the last turn's; empty before the first one ends
	Discord    bool                 // the running turn answers people on Discord
	Retrying   bool                 // a model retry is scheduled
	// Wakes says something of its own is running or on its way that ends with a message to it, as far as Dyna can see for itself.
	Wakes bool

	Steps  []contract.TodoStep
	Nudged bool            // since the list last changed
	Told   bool            // whoever it reports to has heard since the list last changed
	Nudges int             // nudges since somebody else wrote to it
	Asked  contract.TurnID // the turn that was asked for a list

	Reported time.Time // when it last received a report or failure notice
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

// working reports a turn that runs and still does something.
func (s CheckinSession) working(now time.Time) bool {
	return s.Turn != "" && now.Sub(s.Last) < CheckinHung
}

// TodoPlan is what to say about the lists of one room now.
type TodoPlan struct {
	Ask     []contract.SessionID // a long turn without a list
	Nudge   []contract.SessionID
	Reports []TodoReport
}

// TodoReport names every stuck session that To hears of, in one message.
type TodoReport struct {
	To    contract.SessionID
	Stuck []CheckinSession
}

// Unfinished lists the steps that are open or being worked on.
func Unfinished(steps []contract.TodoStep) (open []contract.TodoStep) {
	for _, step := range steps {
		if step.State == contract.TodoOpen || step.State == contract.TodoDoing {
			open = append(open, step)
		}
	}
	return open
}

// waitingSince is when the first step that waits for something other than the user began to. waiting also counts those for the user.
func waitingSince(steps []contract.TodoStep) (since time.Time, waiting bool) {
	for _, step := range steps {
		if step.State != contract.TodoWaiting {
			continue
		}
		waiting = true
		if !step.ForUser() && (since.IsZero() || step.Since.Before(since)) {
			since = step.Since
		}
	}
	return since, waiting
}

// PlanTodos looks at the lists of sessions whose turn has ended. Nothing happens while something will wake the session: it,
// or a session below it, is in a turn or has something running. A waiting step is told once it has waited for TodoWait. Open
// steps that nothing moves get one nudge, and if the list is the same when that turn ends, the session's boss hears of it.
// Each of these happens once until the list changes, and there are at most TodoNudges nudges until somebody else writes to the
// session, so a nudge can never keep a session going by itself.
func PlanTodos(sessions []CheckinSession, now time.Time) TodoPlan {
	byID := make(map[contract.SessionID]*CheckinSession, len(sessions))
	nodes := make([]Node, len(sessions))
	for i := range sessions {
		s := &sessions[i]
		byID[s.ID] = s
		nodes[i] = Node{ID: s.ID, Parent: s.Parent, Down: !s.canRead(now)}
	}
	tree := NewTree(nodes)
	busy := make(map[contract.SessionID]bool)
	for _, s := range sessions {
		if s.working(now) || s.Wakes {
			for p := &s; p != nil && !busy[p.ID]; p = byID[p.Parent] {
				busy[p.ID] = true
			}
		}
	}
	var plan TodoPlan
	var soon []CheckinSession
	reports := map[contract.SessionID]int{}
	report := func(s CheckinSession, start bool) {
		to := reader(tree, byID, s, now)
		if to == "" {
			return
		}
		i, ok := reports[to]
		if !ok {
			if !start {
				return
			}
			i = len(plan.Reports)
			reports[to] = i
			plan.Reports = append(plan.Reports, TodoReport{To: to})
		}
		plan.Reports[i].Stuck = append(plan.Reports[i].Stuck, s)
	}
	for _, s := range sessions {
		if s.Closing {
			continue
		}
		if s.working(now) && len(s.Steps) == 0 && s.Asked != s.Turn && !s.Discord && now.Sub(s.Started) >= TodoAsk {
			plan.Ask = append(plan.Ask, s.ID)
		}
		if busy[s.ID] || s.Turn != "" || s.Retrying || s.Failure != "" || s.Outcome != contract.TurnCompleted || now.Sub(s.Last) < TodoSettle {
			continue
		}
		since, waiting := waitingSince(s.Steps)
		switch {
		case waiting:
			if since.IsZero() || s.Told {
				continue
			}
			if now.Sub(since) >= TodoWait {
				report(s, true)
			} else if now.Sub(since) >= TodoWait-TodoTogether {
				soon = append(soon, s)
			}
		case len(Unfinished(s.Steps)) == 0:
		case !s.Nudged && s.Nudges < TodoNudges:
			plan.Nudge = append(plan.Nudge, s.ID)
		case !s.Told:
			report(s, true)
		}
	}
	for _, s := range soon {
		report(s, false)
	}
	return plan
}

// reader is whoever hears of a stuck session: its parent, or the next one up that can read, and for a member another one.
// Nobody hears of a lone root.
func reader(tree Tree, byID map[contract.SessionID]*CheckinSession, s CheckinSession, now time.Time) contract.SessionID {
	at := s
	for at.Parent != "" {
		up := byID[at.Parent]
		if up == nil {
			return ""
		}
		if up.canRead(now) {
			return up.ID
		}
		at = *up
	}
	if other := byID[tree.OtherMember(at.ID)]; other != nil && other.ID != s.ID && other.canRead(now) {
		return other.ID
	}
	return ""
}

// FailurePlan is one failure notice to send, with the told count of each session in it.
type FailurePlan struct {
	To       contract.SessionID
	Failures []contract.SessionFailure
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
			plans = append(plans, FailurePlan{To: to.ID})
		}
		failure := contract.SessionFailure{Session: s.ID, Name: s.Name}
		if s.Failure == FailureBox {
			failure.Box, failure.BoxID, failure.Host = s.Box, s.BoxID, s.Host
		}
		if at > 0 {
			failure.Parent = byID[s.Parent].Name
		}
		plans[i].Failures = append(plans[i].Failures, failure)
	}
	return plans, settled
}

// TodoAskText asks for a list in a turn that has gone on for a while without one.
const TodoAskText = "This is taking a while. Write a short list of the steps that are left with `todo`."

// NudgeText tells a session what it left open.
func NudgeText(steps []contract.TodoStep) string {
	return fmt.Sprintf("You still have %s, and you're not waiting for anything. Keep going, or change the list.", StepList(Unfinished(steps)))
}

// ReportText tells a session what is stuck, with a line for each session.
func (r TodoReport) ReportText(now time.Time, names map[contract.SessionID]string) string {
	lines := make([]string, 0, len(r.Stuck))
	for _, s := range r.Stuck {
		name := s.Name
		if s.Parent != "" && s.Parent != r.To {
			name += " (under " + names[s.Parent] + ")"
		}
		if _, waiting := waitingSince(s.Steps); !waiting {
			lines = append(lines, fmt.Sprintf("%s stopped with %s, and nothing is running.", name, StepList(Unfinished(s.Steps))))
			continue
		}
		for _, step := range s.Steps {
			if step.State == contract.TodoWaiting && !step.ForUser() {
				lines = append(lines, fmt.Sprintf("%s has been waiting for %s on “%s”: %s", name, minutes(now.Sub(step.Since)), step.Text, sentence(step.For)))
			}
		}
	}
	return strings.Join(lines, "\n")
}

// StepList names steps that are left, such as: 2 open steps, “…” and “…”.
func StepList(steps []contract.TodoStep) string {
	quoted := make([]string, len(steps))
	for i, step := range steps {
		quoted[i] = "“" + step.Text + "”"
	}
	if len(quoted) == 1 {
		return "1 open step, " + quoted[0]
	}
	last := len(quoted) - 1
	return fmt.Sprintf("%d open steps, %s and %s", len(quoted), strings.Join(quoted[:last], ", "), quoted[last])
}

func sentence(text string) string {
	if strings.HasSuffix(text, ".") || strings.HasSuffix(text, "!") || strings.HasSuffix(text, "?") {
		return text
	}
	return text + "."
}

// minutes says a length of time in words, in minutes and from two hours in hours.
func minutes(d time.Duration) string {
	switch n := int(d / time.Minute); {
	case n == 1:
		return "1 minute"
	case n < 120:
		return fmt.Sprintf("%d minutes", n)
	default:
		return fmt.Sprintf("%d hours", n/60)
	}
}
