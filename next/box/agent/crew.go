package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	// stepTimeout is how long a worker or command may run when the script sets no timeout, as in v1.
	stepTimeout = 5 * time.Hour
	// schemaAttempts is how many turns a schema worker gets if it stops without a result.
	schemaAttempts = 3
	// stepResultBytes bounds what one step stores. The rest of a long output belongs in a file in the tree.
	stepResultBytes = 1 << 20
	// stepDetailBytes bounds the prompt or command the journal keeps for the run page.
	stepDetailBytes = 64 << 10
	// commandOutputBytes is how much of each output stream run() returns.
	commandOutputBytes = 64 << 10
	stepNameRunes      = 80
	// laneRunes bounds a step's lane, which names a subject rather than describing it.
	laneRunes = 80
)

// crewEngine is what a crew needs from the box socket.
type crewEngine interface {
	WorkflowPin(context.Context, string) error
	WorkflowStepStart(context.Context, contract.WorkflowStepStartRequest) (contract.WorkflowStepStartResponse, error)
	WorkflowStepEnd(context.Context, contract.WorkflowStepEndRequest) error
	WorkflowStepTranscript(context.Context, contract.WorkflowStepTranscriptRequest) error
	WorkflowSetStatus(context.Context, contract.WorkflowSetStatusRequest) error
	WorkflowState(context.Context, contract.WorkflowStateRequest) (contract.WorkflowStateResponse, error)
	WorkflowEvents(context.Context, contract.WorkflowEventsRequest) (contract.WorkflowEventsResponse, error)
	WorkflowEventDone(context.Context, contract.WorkflowEventDoneRequest) error
	WorkflowPost(context.Context, contract.PostRequest) (contract.PostResponse, error)
}

// crewWorker is one running PiG session. harness/pig's Harness is one.
type crewWorker interface {
	Start(context.Context, contract.TurnID, []contract.TurnInput, func()) (contract.TurnEnded, error)
	Steer(context.Context, contract.TurnInput) error
	Delivered(context.Context, contract.DeliverySeq) (bool, error)
	SessionFile() string
	SetBeforeRequest(func(context.Context) error)
	Close() error
}

// CrewConfig is what a crew's box hands it.
type CrewConfig struct {
	Workflow contract.BoxWorkflow
	Engine   crewEngine
	// Open starts a worker for a step in dir, its working tree. Folder is the worker's own, for the time it runs, and holds
	// its model configuration in models.json.
	Open       func(ctx context.Context, profile contract.WorkflowProfile, folder, dir string, document json.RawMessage, schema *jsonschema.Schema) (crewWorker, error)
	Transcript *Transcript
	Workdir    string
	Branch     string // the session's branch, which names the crew's other branches
	Base       string // the run's pinned commit, when an earlier box reported it
	Sessions   string // PiG's session folder, which all workers share: each gets its own file there
	State      string // the agent's own folder, for the workers' configuration
}

// Crew runs a workflow in place of a session's PiG: to the runner it is a harness whose one turn is the script. Workers are
// PiG sessions in this process, so the session, its box and its socket stay what they are for any other session. The engine's
// journal, not this process, holds what has finished. A restarted box runs the script again and stored steps return at once.
// A reload runs a new version in the same turn, and a step still running here is joined, not started again.
type Crew struct {
	config  CrewConfig
	slots   chan struct{}
	builds  *buildLock
	shims   string
	repo    sync.Mutex    // the changes to the one repository that all trees share
	reloads chan struct{} // a newer version of the script is waiting

	mu           sync.Mutex
	workflow     contract.BoxWorkflow // the newest script, pauses and profiles
	pauseChanged chan struct{}        // a pause change wakes calls waiting to start
	slotsChanged chan struct{}        // a profile or available slot changed
	profileInUse map[contract.ProfileName]int
	running      map[string]*runningStep               // by key, the steps this box is running
	workers      map[string]crewWorker                 // by key, the workers that are open: a post to the run reaches each
	queued       map[contract.DeliverySeq][]crewWorker // the open workers that queued a post and have not said whether they read it
	taken        map[contract.DeliverySeq]bool
	delivery     contract.DeliverySeq // workers carry it, so the engine files their transcripts under the crew's turn
	turn         contract.TurnID
	dryState     json.RawMessage                  // hand-started state lives only in this crew
	boot         string                           // names this start of the script to the engine, which hands an event over again to a new one
	held         map[int64]contract.WorkflowEvent // the events whose handlers have not ended, which a reload runs again
	stop         context.CancelFunc
}

// runningStep is one step in this box. A call with its key waits for its reply.
type runningStep struct {
	done  chan struct{}
	reply crewReply
}

// execution is one run of one version of the script, in its own VM and the VMs of its children.
type execution struct {
	version int
	ctx     context.Context // ends with the version: a reload, or the end of the run
	steps   *sync.WaitGroup // the steps its calls started
	mu      sync.Mutex
	seen    map[string]int // calls to each step hash
}

// number is the version of the script that made a call, or 0 for a call made outside a script.
func (e *execution) number() int {
	if e == nil {
		return 0
	}
	return e.version
}

var _ harness.Harness = (*Crew)(nil)

func NewCrew(config CrewConfig) (*Crew, error) {
	if err := os.MkdirAll(filepath.Join(config.State, "workers"), 0700); err != nil {
		return nil, err
	}
	shims := filepath.Join(config.State, "build-lock")
	builds, err := newBuildLock(shims, buildLockHold)
	if err != nil {
		return nil, err
	}
	return &Crew{config: config, slots: make(chan struct{}, max(config.Workflow.Workers, 1)), builds: builds, shims: shims, reloads: make(chan struct{}, 1), pauseChanged: make(chan struct{}), slotsChanged: make(chan struct{}),
		workflow: config.Workflow, profileInUse: make(map[contract.ProfileName]int), running: make(map[string]*runningStep), workers: make(map[string]crewWorker), queued: make(map[contract.DeliverySeq][]crewWorker), taken: make(map[contract.DeliverySeq]bool)}, nil
}

// Reload updates pauses and profiles without restarting the script or any worker. A newer script starts in the same turn,
// joining any steps it calls that are still running. Steps the new version does not call stop when the run ends.
func (c *Crew) Reload(workflow contract.BoxWorkflow) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if workflow.Version < c.workflow.Version {
		return
	}
	if workflow.Paused != c.workflow.Paused || !slices.Equal(workflow.PausedSteps, c.workflow.PausedSteps) || !slices.Equal(workflow.ReleasedSteps, c.workflow.ReleasedSteps) {
		c.workflow.ReleasedSteps = slices.Clone(workflow.ReleasedSteps)
		c.workflow.PausedSteps = slices.Clone(workflow.PausedSteps)
		c.workflow.Paused = workflow.Paused
		close(c.pauseChanged)
		c.pauseChanged = make(chan struct{})
	}
	if !slices.Equal(workflow.Profiles, c.workflow.Profiles) {
		c.workflow.Profiles = workflow.Profiles
		c.notifySlotsChanged()
	}
	c.workflow.TextOnlyModels = workflow.TextOnlyModels
	if workflow.Version == c.workflow.Version {
		return
	}
	c.workflow = workflow
	select {
	case c.reloads <- struct{}{}:
	default:
	}
}

// Export sets what every process of this box inherits from now on: the build lock's shims, and one Cargo target folder for all
// trees, because a worktree's own would build every dependency again.
func (c *Crew) Export() error {
	if err := os.Setenv("PATH", c.shims+":"+os.Getenv("PATH")); err != nil {
		return err
	}
	if os.Getenv("CARGO_TARGET_DIR") != "" {
		return nil
	}
	return os.Setenv("CARGO_TARGET_DIR", filepath.Join(c.config.Workdir, "target"))
}

// Done never closes: no Pi outlives a crew's workers, so nothing here ends the box.
func (c *Crew) Done() <-chan struct{} { return nil }

// Files lists every session file in the box, including a killed worker's.
func (c *Crew) Files() []string {
	files, _ := filepath.Glob(filepath.Join(c.config.Sessions, "*.jsonl"))
	return files
}

func (c *Crew) Close() error {
	c.Abort(context.Background())
	_ = c.builds.listener.Close()
	return nil
}

func (c *Crew) Abort(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stop != nil {
		c.stop()
	}
	return nil
}

// Delivered reports a turn's own inputs, and a post once a worker's session holds it.
func (c *Crew) Delivered(ctx context.Context, id contract.DeliverySeq) (bool, error) {
	c.mu.Lock()
	taken, workers := c.taken[id], slices.Clone(c.queued[id])
	c.mu.Unlock()
	for _, worker := range workers {
		if taken {
			break
		}
		read, err := worker.Delivered(ctx, id)
		if err != nil {
			return false, err
		}
		taken = read
	}
	return taken, nil
}

// Recover keeps the delivery of a turn a new box takes over, so the workers it starts are filed under that turn too.
func (c *Crew) Recover(_ contract.TurnID, inputs []contract.TurnInput) (contract.TurnEnded, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, input := range inputs {
		c.delivery = input.Delivery
	}
	return contract.TurnEnded{}, false, nil
}

func (c *Crew) Continue(ctx context.Context, id contract.TurnID, started func()) (contract.TurnEnded, error) {
	return c.Start(ctx, id, nil, started)
}

func (c *Crew) TransferModel(context.Context, contract.TurnID, contract.ModelChoice, int, string) (harness.ModelTransfer, error) {
	return harness.ModelTransfer{Path: "unchanged"}, nil
}

// Compact does nothing: a crew has no conversation of its own, and a worker's ends with its step.
func (c *Crew) Compact(context.Context, int64) (harness.Compaction, error) {
	return harness.Compaction{}, nil
}

func (c *Crew) SetPromptSections(context.Context, []contract.ContextSection) error { return nil }

// Steer gives a post to the run to every worker that is running, as a steer of its own turn: each reads it before its next
// model request. The script is code and reads nothing. With no worker running, no one can take the post, and the engine
// keeps it undelivered. The step's result is stored as any other, so its key and a replay do not change.
//
// A worker that queues the post has not read it yet: it may end first. So the post is delivered only once a worker's
// session holds it, which Delivered and the end of each worker check. Every worker is tried before a failure counts, and
// one that queued it is enough: a retry would give it to that worker twice.
func (c *Crew) Steer(ctx context.Context, input contract.TurnInput) error {
	c.mu.Lock()
	workers := slices.Collect(maps.Values(c.workers))
	if input.WorkflowStep != "" {
		workers = nil
		if worker := c.workers[input.WorkflowStep]; worker != nil {
			workers = append(workers, worker)
		}
	}
	c.mu.Unlock()
	var queued []crewWorker
	var failed error
	for _, worker := range workers {
		switch err := worker.Steer(ctx, input); {
		case err == nil:
			queued = append(queued, worker)
		case !errors.Is(err, harness.ErrNoTurn):
			failed = errors.Join(failed, err)
		}
	}
	if len(queued) == 0 {
		if failed != nil {
			return failed
		}
		return harness.ErrNoTurn
	}
	if failed != nil {
		log.Printf("workflow steer %d: %v", input.Delivery, failed)
	}
	c.mu.Lock()
	for _, worker := range queued {
		// The runner may send a post again; a worker is asked about it once.
		if !slices.Contains(c.queued[input.Delivery], worker) {
			c.queued[input.Delivery] = append(c.queued[input.Delivery], worker)
		}
	}
	c.mu.Unlock()
	return nil
}

// settle asks a worker whose turn has ended which queued posts its session holds, and forgets the worker.
func (c *Crew) settle(ctx context.Context, worker crewWorker) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, workers := range c.queued {
		at := slices.Index(workers, worker)
		if at < 0 {
			continue
		}
		if read, err := worker.Delivered(ctx, id); err == nil && read {
			c.taken[id] = true
		}
		if c.queued[id] = slices.Delete(workers, at, at+1); len(c.queued[id]) == 0 {
			delete(c.queued, id)
		}
	}
}

// FollowUp is a steer here: a worker has one turn, so input for after it has nowhere else to go.
func (c *Crew) FollowUp(ctx context.Context, input contract.TurnInput) error {
	return c.Steer(ctx, input)
}
func (c *Crew) ClearQueue(context.Context) error      { return nil }
func (c *Crew) NewConversation(context.Context) error { return nil }

// Start runs the script as the session's turn and returns when it settles. A script that throws fails the run; a failed
// worker only fails its step, which the script may handle.
func (c *Crew) Start(ctx context.Context, id contract.TurnID, inputs []contract.TurnInput, started func()) (contract.TurnEnded, error) {
	defer func() {
		c.mu.Lock()
		c.dryState = nil
		c.mu.Unlock()
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.mu.Lock()
	for _, input := range inputs {
		c.taken[input.Delivery] = true
		c.delivery = input.Delivery
	}
	c.turn, c.stop = id, cancel
	c.boot, c.held = rand.Text(), make(map[int64]contract.WorkflowEvent)
	profiles := c.workflow.Profiles
	c.mu.Unlock()
	started()
	result := contract.TurnEnded{Turn: id, Outcome: contract.TurnCompleted}
	if len(profiles) > 0 {
		result.Usage.Model = profiles[0].Model.ID
	}
	var final string
	var err error
	if head, noRepo := runGit(ctx, c.config.Workdir, "", "rev-parse", "HEAD"); noRepo == nil {
		err = c.config.Engine.WorkflowPin(ctx, head)
		if c.config.Base == "" {
			c.config.Base = head
		}
	}
	if err == nil {
		final, err = c.script(ctx)
	}
	switch {
	case ctx.Err() != nil:
		result.Outcome = contract.TurnStopped
	case err != nil:
		result.Outcome, result.Error, result.Cause = contract.TurnFailed, err.Error(), contract.CauseWorkflowFailed
	case len(final) > stepResultBytes:
		result.Outcome, result.Error, result.Cause = contract.TurnFailed, fmt.Sprintf("the result is %d bytes, over the limit of %d", len(final), stepResultBytes), contract.CauseWorkflowFailed
	default:
		var text string
		if json.Unmarshal([]byte(final), &text) == nil && final != "null" {
			result.Final = text
		} else {
			result.Final, result.Data = final, contract.JSONData(final)
		}
	}
	return result, nil
}
