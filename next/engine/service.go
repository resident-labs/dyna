package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/browser"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/addons"
	"github.com/resident-labs/dyna/engine/approve"
	"github.com/resident-labs/dyna/engine/compose"
	"github.com/resident-labs/dyna/engine/credential"
	"github.com/resident-labs/dyna/engine/discord"
	"github.com/resident-labs/dyna/engine/githubaccount"
	"github.com/resident-labs/dyna/engine/gitsign"
	"github.com/resident-labs/dyna/engine/images"
	"github.com/resident-labs/dyna/engine/lifecycle"
	"github.com/resident-labs/dyna/engine/live"
	"github.com/resident-labs/dyna/engine/prs"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/voice"
)

type Profiles interface {
	List() []contract.Profile
	TextOnlyModels() []contract.TextOnlyModel
	CompactionTokens(contract.ProfileName) int
	Harness(contract.ProfileName) contract.Harness
	MaxConcurrent(contract.ProfileName) int
	Model(contract.ProfileName) (contract.ModelChoice, []string, error)
	// ModelProvider is the account provider a profile names for a model, or none.
	ModelProvider(model string) contract.AccountProvider
}

// Repositories reads room repositories and prepares their host caches.
type Repositories interface {
	Get(context.Context, contract.SessionID, contract.HostName, bool) ([]contract.BoxRepo, error)
	// RemoteBranch checks an exact branch and reads the current default from the same remote response.
	RemoteBranch(context.Context, contract.RepoName, string) (exists bool, defaultBranch string, err error)
	// Unavailable is the branch names no session may have on a repository: protected names, its default and the mirror's.
	Unavailable(context.Context, contract.RepoName) (map[string]bool, error)
	// Seed is Get with a bounded refresh from GitHub; the string is a notice for the session when the refresh did not happen.
	Seed(context.Context, contract.SessionID, contract.HostName) ([]contract.BoxRepo, string, error)
}

// Usage gives the newest usage reading without waiting on a provider.
type Usage interface {
	Latest() []contract.AccountUsage
}

// restartClaim is process-local serialization, including a monotonic completion
// time so an API call delayed in authorization cannot act on a newer failed box.
// It is neither durable state nor deletion permission.
type restartClaim struct {
	sync.Mutex
	completed time.Time
}

type Service struct {
	relays            agentRelays
	admissions        runtimeLines
	runtimeTools      runtimeTools
	computeCalls      computeCalls
	voice             voice.Manager
	dialRealtime      voiceDialer
	gitName, gitEmail string
	signing           struct {
		sync.Mutex
		key *gitsign.Key
	}
	maxDepth          int
	store             *store.Store
	usage             Usage
	boxes             lifecycle.BoxAdapter
	reconciler        *lifecycle.Reconciler
	binary            string
	startStatus       func(contract.BoxID) *contract.BoxStartStatus
	providerGate      *AccountActions
	runtime           conversationRuntime
	profiles          Profiles
	repos             Repositories
	compose           *compose.Files
	approvals         *approve.Service
	pulls             *prs.Client
	githubAccounts    *githubaccount.Resolver
	githubClients     *prs.Accounts
	githubChange      sync.Mutex
	discordChange     sync.Mutex
	discordFolderMu   sync.Mutex
	discordTokens     *credential.Files
	discordEndpoint   string
	discordDirectory  discord.Directory
	discordEventsLost atomic.Int64
	discordRuntime    sync.Mutex
	discordClientKey  string
	discordHTTP       *discord.Client
	discordTyping     map[string]time.Time
	discordAnswers    map[string]discordAnswerWindow
	discordDownloadMu sync.Mutex
	discordDownloads  map[contract.RoomID][]*discordDownloadCharge
	githubTools       http.Handler
	hostexec          HostexecRunner
	hostexecTimeout   func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	hooks             HookRunner
	hookPoke          chan struct{}
	taskPoke          chan struct{}
	settlementPoke    chan struct{}
	taskHandlerMu     sync.Mutex
	taskHandlers      map[contract.SessionID]int
	hookStarts        hookStarts
	now               func() time.Time
	batchTimer        func(time.Duration) (<-chan time.Time, func())
	live              *live.Live
	readMu            sync.Mutex // preserves commit and live broadcast order
	restarts          sync.Map   // SessionID -> *restartClaim; completion fences delayed API callers too
	// transcriptMu serializes appends, so each offset check and write runs alone.
	transcriptMu           sync.Mutex
	servedMu               sync.Mutex
	served                 map[servedKey]store.ProxyAccount           // the account that answered an affinity's last request on a provider, under servedMu
	toolCalls              map[contract.SessionID]map[string]seenCall // under transcriptMu
	promptUpdates          map[contract.SessionID]promptUpdate        // under transcriptMu
	unsent                 map[contract.SessionID]*unsent             // under transcriptMu
	layout                 box.Layout
	agyOps                 agyOps
	browserMu              sync.Mutex
	browserLocks           map[string]*sync.Mutex
	browserJars            map[string]*browser.Jar
	browserMigrationFailed map[string]bool
	readV1Cookies          func(context.Context, string) (browser.V1CookieDB, error)
	roomData               sync.RWMutex // writers of a room folder share it; removing one takes it alone
	instructionsMu         sync.Mutex
	publishInstructions    func(context.Context)
	addons                 *addons.Files
	images                 *images.Store
	migrator               *images.Migrator
	runnerImageProblems    func() map[contract.HostName][]contract.RunnerImageProblem
	addonSources           *addons.Sources
	feedMu                 sync.Mutex
	feedRates              map[contract.ServiceID][]time.Time
	feedOutboxWait         map[contract.ServiceID]chan struct{}
}

// createSession publishes before checking the store, so close can retire the handle.
func (s *Service) createSession(ctx context.Context, id contract.SessionID) (*live.Session, *contract.Error) {
	handle, _ := s.live.CreateSession(id)
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	_, open, err := s.store.OpenSession(check, id)
	cancel()
	if err != nil {
		// A failed store read after close can leave an empty handle.
		return nil, failure(err)
	}
	if !open {
		s.retireSession(s.live.RetireHandle(handle), id)
	}
	if err := ctx.Err(); err != nil {
		return nil, failure(err)
	}
	if !open {
		return nil, &contract.Error{Code: contract.ErrNotFound, Message: "session is closed"}
	}
	return handle, nil
}

func (s *Service) lockSession(ctx context.Context, id contract.SessionID) (*live.Session, *contract.Error) {
	handle, problem := s.createSession(ctx, id)
	if problem != nil {
		return nil, problem
	}
	if !handle.Lock() {
		return nil, &contract.Error{Code: contract.ErrNotFound, Message: "session is closed"}
	}
	return handle, nil
}

// lookupSession reads existing session state without creating it.
func (s *Service) lookupSession(id contract.SessionID) (*live.Session, bool) {
	handle, ok := s.live.LookupSession(id)
	if !ok || !handle.Lock() {
		return nil, false
	}
	return handle, true
}

func (s *Service) SetStartStatus(read func(contract.BoxID) *contract.BoxStartStatus) {
	s.startStatus = read
}

func New(st *store.Store, boxes lifecycle.BoxAdapter, profiles Profiles, now func() time.Time) *Service {
	s := &Service{hostexecTimeout: context.WithTimeout, store: st, boxes: boxes, profiles: profiles, now: now, hookPoke: make(chan struct{}, 1), taskPoke: make(chan struct{}, 1), settlementPoke: make(chan struct{}, 1), taskHandlers: make(map[contract.SessionID]int), addons: &addons.Files{}, addonSources: addons.NewSources()}
	s.providerGate = newAccountActions(s)
	s.reconciler = lifecycle.New(st, boxes, s, nil, s.event, now)
	s.reconciler.SetRoomData(s)
	s.live = live.New(s.deliverWakes)
	st.SetWake(s.queueWakes)
	go s.live.Run(st.Done())
	return s
}

// SetGitIdentity configures the commit identity sent to boxes.
func (s *Service) SetGitIdentity(name, email string) { s.gitName, s.gitEmail = name, email }

// SetGitHubTools gives boxes GitHub's read-only MCP server, before the service starts. Box hellos then offer it to Pi.
func (s *Service) SetGitHubTools(tools http.Handler) { s.githubTools = tools }

// GitHubTools is the MCP server a box socket serves at /github/, or nil when the engine has no GitHub token.
func (s *Service) GitHubTools() http.Handler { return s.githubTools }

// SetUsage gives snapshots their usage readings, before the service starts.
func (s *Service) SetUsage(usage Usage) { s.usage = usage }

// SetMaxDepth sets the session depth limit before the service starts; zero disables it.
func (s *Service) SetMaxDepth(depth int) { s.maxDepth = depth }

// SetRepositories configures repository lookup before the service starts.
func (s *Service) SetRepositories(repos Repositories) {
	s.repos = repos
	s.reconciler.SetRepositories(repos)
}

// SetCompose configures compose files before the service starts.
func (s *Service) SetCompose(files *compose.Files) {
	s.compose = files
}

func (s *Service) Reconciler() *lifecycle.Reconciler { return s.reconciler }

// SessionClosed retires live session state after the close commits.
func (s *Service) SessionClosed(id contract.SessionID) {
	s.servedMu.Lock()
	for key := range s.served {
		if key.session == id {
			delete(s.served, key)
		}
	}
	s.servedMu.Unlock()
	s.retireSession(s.live.RetireSession(id), id)
	s.reapWorkers()
}

func (s *Service) retireSession(handle *live.Session, id contract.SessionID) {
	if handle == nil {
		return
	}
	defer handle.Unlock()
	channel := handle.Channel()
	handle.SetChannel(nil)
	handle.DetachRuntime()
	room, stopped := handle.ClearComputer()
	handle.ClearShell()
	channel.Close()
	s.closeCompute(id)
	if stopped {
		_ = s.computerEvent(context.Background(), id, room, contract.ComputerStopped)
	}
}

func (s *Service) OpenTerminal(id contract.SessionID) bool {
	handle, ok := s.live.LookupSession(id)
	return ok && handle.HasTerminal()
}

// RunTurnsWithoutAccounts lets the box run a model that no provider account serves, before the service starts. Only
// dyna-webdev calls it: its models are scripts.
func (s *Service) RunTurnsWithoutAccounts() { s.providerGate.legacyFixture = true }

// SetBinary sets the checksum of the box agent new boxes get, before the service starts. Empty turns off the stale check.
func (s *Service) SetBinary(sum string) { s.binary = sum }

// SetLayout sets where room data is kept, before the service starts.
func (s *Service) SetLayout(layout box.Layout) {
	s.layout = layout
	s.addons = addons.Open(layout)
	s.images = &images.Store{Layout: layout}
}

func (s *Service) transition(ctx context.Context, room contract.RoomID, b box.Box, state contract.BoxState, reason string, cause contract.FailureCause) (box.Box, error) {
	event, err := s.engineEvent(room, contract.BoxChanged{Cause: cause})
	if err != nil {
		return box.Box{}, err
	}
	return s.store.TransitionBox(ctx, b, state, reason, event)
}

func id(prefix string, now time.Time) (string, error) {
	var raw [16]byte
	ms := uint64(now.UnixMilli())
	for i := 5; i >= 0; i-- {
		raw[i] = byte(ms)
		ms >>= 8
	}
	if _, err := rand.Read(raw[6:]); err != nil {
		return "", err
	}
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	n := new(big.Int).SetBytes(raw[:])
	mask := big.NewInt(31)
	var result [26]byte
	for i := len(result) - 1; i >= 0; i-- {
		result[i] = alphabet[new(big.Int).And(n, mask).Int64()]
		n.Rsh(n, 5)
	}
	return prefix + string(result[:]), nil
}

func failure(err error) *contract.Error {
	code := contract.ErrUnavailable
	var held *store.HostHeldError
	var used *store.PoolInUseError
	if errors.Is(err, approve.ErrForbidden) || errors.Is(err, store.ErrStandingHostexec) {
		code = contract.ErrForbidden
	} else if errors.Is(err, approve.ErrInvalid) {
		code = contract.ErrInvalid
	} else if errors.Is(err, approve.ErrConflict) || errors.Is(err, store.ErrProfilePlacement) {
		code = contract.ErrConflict
	} else if errors.Is(err, store.ErrNotFound) {
		code = contract.ErrNotFound
	} else if errors.Is(err, store.ErrSessionClosing) {
		code = contract.ErrSessionClosing
	} else if errors.Is(err, store.ErrParentClosing) {
		code = contract.ErrParentClosing
	} else if errors.Is(err, store.ErrPoolExists) || errors.Is(err, store.ErrNameTaken) || errors.As(err, &held) || errors.As(err, &used) {
		code = contract.ErrConflict
	} else if errors.Is(err, store.ErrTaskEnded) || errors.Is(err, store.ErrTurnConflict) || errors.Is(err, store.ErrRoomDeleting) || errors.Is(err, store.ErrQuestionNotWaiting) || errors.Is(err, store.ErrPRTracked) || errors.Is(err, store.ErrIssueTracked) {
		code = contract.ErrConflict
	} else if errors.Is(err, store.ErrNoAskGrant) {
		code = contract.ErrNoGrant
	}
	return &contract.Error{Code: code, Message: err.Error()}
}
func invalid(message string) *contract.Error {
	return &contract.Error{Code: contract.ErrInvalid, Message: message}
}
func forbidden() *contract.Error {
	return &contract.Error{Code: contract.ErrForbidden, Message: "caller cannot access this resource"}
}

func (s *Service) event(room contract.RoomID, from contract.Principal, body contract.EventBody) (contract.Event, error) {
	now := s.now()
	value, err := id("ev_", now)
	return contract.Event{ID: contract.EventID(value), Time: now, Room: room, From: from, Body: body}, err
}

func (s *Service) engineEvent(room contract.RoomID, body contract.EventBody) (contract.Event, error) {
	return s.event(room, contract.Principal{Kind: contract.PrincipalEngine}, body)
}

func (s *Service) roomAccess(ctx context.Context, caller contract.Principal, room contract.RoomID) *contract.Error {
	if caller.Kind == contract.PrincipalOwner {
		return nil
	}
	if caller.Kind != contract.PrincipalSession {
		return forbidden()
	}
	session, err := s.store.Session(ctx, caller.Session)
	if err != nil {
		return failure(err)
	}
	if session.Room != room {
		return contract.ForeignRoom(room, session.Room)
	}
	return nil
}
