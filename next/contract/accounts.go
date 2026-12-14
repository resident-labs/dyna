package contract

import "time"

// AgyLegacyRetired is also returned locally by the CLI, which may be talking to an older engine.
const AgyLegacyRetired = "Antigravity in boxes is retired. Use a PiG profile until the isolated runtime is active. To store a sign-in without activating it, use dyna agy import without --active."

type AccountID string

// AccountProvider is one of these or, for a provider the owner added, "custom-<name>".
type AccountProvider string

const (
	ProviderAnthropic   AccountProvider = "anthropic"
	ProviderOpenAI      AccountProvider = "openai"
	ProviderKimi        AccountProvider = "kimi"
	ProviderXAI         AccountProvider = "xai"
	ProviderZAI         AccountProvider = "zai"
	ProviderOpencodeGo  AccountProvider = "opencode-go"
	ProviderDeepSeek    AccountProvider = "deepseek"
	ProviderMeta        AccountProvider = "meta"
	ProviderAntigravity AccountProvider = "antigravity"
	// ProviderAgy is an Antigravity CLI sign-in (`agy`), kept as a token file by the engine host. ProviderAntigravity above is the model
	// proxy's own provider, a different thing.
	ProviderAgy AccountProvider = "agy"
	// ProviderVibe is an isolated official Mistral Vibe CLI sign-in, never a proxy key.
	ProviderVibe AccountProvider = "vibe"
)

type AccountAction string

const (
	AccountActionConnect     AccountAction = "connect"
	AccountActionReconnect   AccountAction = "reconnect"
	AccountActionCallback    AccountAction = "callback"
	AccountActionSetKey      AccountAction = "set_key"
	AccountActionImportOAuth AccountAction = "import_oauth"
	AccountActionComplete    AccountAction = "complete"
	AccountActionCancel      AccountAction = "cancel"
	AccountActionRemove      AccountAction = "remove"
	AccountActionSetLimits   AccountAction = "set_limits"
	AccountActionRename      AccountAction = "rename"
	AccountActionResume      AccountAction = "resume"
)

// AccountsActionArgs contains only the action kind, never account secrets.
type AccountsActionArgs struct {
	Action  AccountAction `json:"action"`
	Account AccountID     `json:"account,omitempty"`
}

func (AccountsActionArgs) OpKind() OpKind { return "accounts.action" }
func (AccountsActionArgs) isOpArgs()      {}

type ConnectMethod string

const (
	ConnectOAuth ConnectMethod = "oauth"
	ConnectKey   ConnectMethod = "key"
)

type AccountState string

const (
	AccountConnected AccountState = "connected"
	// AccountSignInNeeded is a refused renewal whose access token still serves until SignInBy.
	AccountSignInNeeded  AccountState = "sign_in_needed"
	AccountSignInExpired AccountState = "sign_in_expired"
	AccountQuotaLowState AccountState = "quota_low"
	AccountUnknown       AccountState = "unknown"
	AccountFailedState   AccountState = "failed"
)

type AccountProviderInfo struct {
	ID            AccountProvider `json:"id"`
	DisplayName   string          `json:"displayName"`
	ConnectMethod ConnectMethod   `json:"connectMethod"`
	ConnectFlow   ConnectFlow     `json:"connectFlow"`
	// AlsoKey says a sign-in provider also accepts accounts.set_key.
	AlsoKey bool `json:"alsoKey,omitempty"`
}
type Account struct {
	ID       AccountID       `json:"id"`
	Provider AccountProvider `json:"provider"`
	Label    string          `json:"label"`
	Rooms    []RoomID        `json:"rooms"`
	// Preferred are the rooms that try this account first whenever it is usable, each one it serves.
	Preferred []RoomID             `json:"preferred"`
	State     AccountState         `json:"state"`
	Reason    AccountFailureReason `json:"reason,omitempty"`
	// Models are what the proxy routes for this account.
	Models []string `json:"models,omitempty"`
	// Active is set on the one Antigravity account every agy session uses.
	Active bool `json:"active,omitempty"`
	// SignInBy is when a sign_in_needed account stops serving.
	SignInBy *time.Time `json:"signInBy,omitempty"`
	// RenewalError is the account's last failed sign-in renewal, as the model proxy classified it.
	RenewalError *AccountRenewalError `json:"renewalError,omitempty"`
	// LimitedUntil is when a remembered quota limit or cooldown on this account expires.
	LimitedUntil *time.Time `json:"limitedUntil,omitempty"`
	// PauseReason explains why the account is paused or limited (e.g. "quota_reached", "cooldown", "insufficient_balance", "unavailable").
	PauseReason string `json:"pauseReason,omitempty"`
}

// AccountRenewalError is a failed renewal: the proxy's code for it and the HTTP status it read, if any, and when the
// provider first refused the grant for good; a renewal that is retried has no time.
type AccountRenewalError struct {
	Code       string     `json:"code"`
	HTTPStatus int        `json:"httpStatus,omitempty"`
	At         *time.Time `json:"at,omitempty"`
}
type AccountsListRequest struct{}
type AccountsListResponse struct {
	Providers []AccountProviderInfo `json:"providers"`
	Accounts  []Account             `json:"accounts"`
	// AgySwitch was sent by older engines during a legacy host switch.
	AgySwitch *AgySwitch `json:"agySwitch,omitempty"`
	// Activations lists the providers that serve with one account the owner activated, and any switch of theirs. A provider
	// not listed still chooses among its accounts per request.
	Activations []ProviderActivation `json:"activations,omitempty"`
	// AgyExecOnly names current host-command registrations, even before activation.
	AgyExecOnly []AgyExecOnlyHost `json:"agyExecOnly,omitempty"`
}

// ProviderSwitchState is where a governed provider stands: serving, or in the owner's switch to another account.
type ProviderSwitchState string

const (
	ProviderActive ProviderSwitchState = "active"
	// ProviderDraining admits no new work while the work already running on the old account settles.
	ProviderDraining ProviderSwitchState = "draining"
	// ProviderSwitching serves nothing while the old runtime stops and the new one starts.
	ProviderSwitching ProviderSwitchState = "switching"
	// ProviderHeld serves nothing: a switch stopped short, and Detail says why. Running the switch again finishes it.
	ProviderHeld ProviderSwitchState = "held"
)

// ProviderActivation is a governed provider's active account and switch, as the owner sees them.
type ProviderActivation struct {
	Provider AccountProvider     `json:"provider"`
	Account  AccountID           `json:"account,omitempty"`
	State    ProviderSwitchState `json:"state"`
	Target   AccountID           `json:"target,omitempty"`
	Detail   string              `json:"detail,omitempty"`
}

// ProviderHold says why a provider admits no work for a session now.
type ProviderHold string

const (
	// ProviderHoldAgyRetired: legacy Antigravity is retired and no verified runtime has taken its place.
	ProviderHoldAgyRetired ProviderHold = "agy_retired"
	// ProviderHoldSwitching: the provider's account switch is under way or held.
	ProviderHoldSwitching ProviderHold = "switching"
	// ProviderHoldRoomDenied: the active account does not serve the session's room. Dyna never widens a room's accounts.
	ProviderHoldRoomDenied ProviderHold = "room_denied"
	// ProviderHoldPinConflict: the owner chose another account of the provider for the session. Dyna never overrides it.
	ProviderHoldPinConflict ProviderHold = "pin_conflict"
	// ProviderHoldAmbiguous: more than one provider serves the model, one of them governed, and no profile names its provider.
	ProviderHoldAmbiguous ProviderHold = "ambiguous"
	// ProviderHoldPiPackages: the session's box has Pi packages, whose extensions do not run in a provider's conversation.
	// Disabling or removing them, or making them root-only for a session that is not root, lets the work start.
	ProviderHoldPiPackages ProviderHold = "pi_packages"
	// ProviderHoldInactive: no active runtime serves this model.
	ProviderHoldInactive ProviderHold = "runtime_inactive"
)

// AccountsActivateRequest makes an account the one its provider serves every room with. Without Confirm it changes nothing
// and says what the switch would hold. With Confirm it admits no new work for the provider, lets running work settle within
// a bound, stops the old runtime and makes sure it is gone, starts the new one, and only then publishes it. A switch that
// stops short holds the provider and names why; running it again finishes it. Other providers are untouched. The owner only.
type AccountsActivateRequest struct {
	Account  AccountID `json:"account"`
	Confirm  bool      `json:"confirm,omitempty"`
	WhenIdle bool      `json:"whenIdle,omitempty"` // Wait up to five minutes before a confirmed first PiG activation.
}

// AccountsRefreshRequest previews the published PiG or Vibe generation by account ID.
// Confirmation names that exact generation and refuses a busy provider.
type AccountsRefreshRequest struct {
	Account    AccountID `json:"account"`
	Generation int64     `json:"generation,omitempty"`
	Confirm    bool      `json:"confirm,omitempty"`
}

// AccountsRefreshResponse identifies the generation published after this call.
type AccountsRefreshResponse struct {
	Account    AccountID `json:"account"`
	Generation int64     `json:"generation"`
}

// ActivationSession is an open session whose model the provider serves. Hold is what keeps it waiting once the account is
// active, if anything does.
type ActivationSession struct {
	Session SessionID    `json:"session"`
	Room    RoomID       `json:"room"`
	Name    string       `json:"name"`
	Profile ProfileName  `json:"profile"`
	Hold    ProviderHold `json:"hold,omitempty"`
	// Workflows are the profiles of the session's live workflow agents the provider would serve.
	Workflows []ProfileName `json:"workflows,omitempty"`
	// Stranded says the session's conversations would split between governed providers, which run only in compute-only
	// boxes, and legacy ones, which never share a box with them: the side its box does not run waits.
	Stranded bool `json:"stranded,omitempty"`
	// LegacyBox says the session's current box is laid out for the legacy harness, so the provider's work waits until the
	// box is replaced compute-only.
	LegacyBox bool `json:"legacyBox,omitempty"`
}

type AccountsActivateResponse struct {
	Provider AccountProvider     `json:"provider"`
	Sessions []ActivationSession `json:"sessions"`
	// Ambiguous lists the models the provider serves along with another provider that no profile assigns: they are held.
	Ambiguous []string `json:"ambiguous"`
	// Activation is the provider as the confirmed switch left it.
	Activation *ProviderActivation `json:"activation,omitempty"`
	// AgyCutover is what beginning the Antigravity cutover would reserve and leave unproven, from a read-only inspection of
	// every registered host; only the preview of a first Antigravity activation has it.
	AgyCutover *AgyCutoverPreview `json:"agyCutover,omitempty"`
}

// AgyCutoverPreview is what beginning the Antigravity cutover would do beyond holding Antigravity. Nothing in it is
// deleted, moved or read.
type AgyCutoverPreview struct {
	// Retained are the workspaces that hold legacy agy state, which the cutover keeps on their hosts, untouched, for good;
	// those hosts are then kept too.
	Retained []RetainedWorkspace `json:"retained"`
	// Unproven are the host registrations that ended, outside Dyna's reach: a machine that was one may still hold a legacy
	// sign-in copy. The cutover records them unproven, and Dyna places nothing there.
	Unproven []UnprovenHost `json:"unproven"`
	// ExecOnly registrations are current but physically unverified, not ended.
	ExecOnly []AgyExecOnlyHost `json:"execOnly,omitempty"`
	// PreLedger says the installation had hosts before its host ledger began, which are unproven too.
	PreLedger bool `json:"preLedger,omitempty"`
}

type RetainedWorkspace struct {
	Host    HostName  `json:"host"`
	Box     BoxID     `json:"box"`
	Room    RoomID    `json:"room"`
	Session SessionID `json:"session,omitempty"`
}

// AgyExecOnlyHost is denied managed compute and sign-in. Recorded means
// this exact registration was observed when the cutover began, not that
// physical inventory was verified.
type AgyExecOnlyHost struct {
	Host         HostName `json:"host"`
	Registration int64    `json:"registration"`
	Recorded     bool     `json:"recorded,omitempty"`
}

type UnprovenHost struct {
	Host         HostName `json:"host"`
	Registration int64    `json:"registration"`
}

// AgySwitch is a held switch of the active Antigravity account: the account it moves to, and the host it stopped at, when it did.
type AgySwitch struct {
	Target AccountID `json:"target"`
	Host   HostName  `json:"host,omitempty"`
}

// AgyStopHeldRequest previews the recorded runtime with an empty request.
// Confirm must name the exact account and generation seen in that preview.
type AgyStopHeldRequest struct {
	Confirm    bool      `json:"confirm,omitempty"`
	Account    AccountID `json:"account,omitempty"`
	Generation int64     `json:"generation,omitempty"`
}

// An empty account means a held provider has no live runtime recorded.
// Stopped means absence was confirmed and recorded; the provider stays held.
type AgyStopHeldResponse struct {
	Account    AccountID `json:"account,omitempty"`
	Generation int64     `json:"generation,omitempty"`
	Stopped    bool      `json:"stopped,omitempty"`
}

// AgyInspectRequest asks for strict inventory before cutover. It neither selects
// an account nor checks activation eligibility. Only the owner may ask.
type AgyInspectRequest struct{}

type AgyInspectHost struct {
	Host         HostName `json:"host"`
	Registration int64    `json:"registration"`
	ElapsedMS    int64    `json:"elapsedMs"`
	// Failure names only the failed stage, never host output. Inert is present
	// only on a complete observation, even when the count is zero.
	Failure string `json:"failure,omitempty"`
	Inert   *int   `json:"inert,omitempty"`
	// ExecOnly reports a fresh role observation, never a physical inventory.
	ExecOnly bool `json:"execOnly,omitempty"`
}

type AgyInspectResponse struct {
	Hosts []AgyInspectHost `json:"hosts"`
}

// AgyUseRequest is retained for older clients. The engine always refuses this legacy operation.
type AgyUseRequest struct {
	Account string `json:"account"`
}

// AgyUseHost is how one host ended: its result, "ok" or "ok, already", with the count of agy processes ended.
type AgyUseHost struct {
	Host   HostName `json:"host"`
	Result string   `json:"result"`
}

// AgyResumedRoom counts the agy sessions of one room that a finished switch released with something waiting: a held retry or a message.
type AgyResumedRoom struct {
	Room  string `json:"room"`
	Count int    `json:"count"`
}
type AgyUseResponse struct {
	Hosts   []AgyUseHost     `json:"hosts"`
	Resumed []AgyResumedRoom `json:"resumed"`
}

// AgyImportRequest takes an existing sign-in as an account the owner labels: File is a plain name in the engine host's agy accounts folder, which
// boxes do not mount, of a token file or of a sign-in folder whose antigravity-acp/antigravity-oauth-token is taken, with no link on the way;
// it is copied whole and never read. Dyna never reads main. Active is retired and always refused. The owner only.
type AgyImportRequest struct {
	Label  string `json:"label"`
	File   string `json:"file"`
	Active bool   `json:"active,omitempty"`
}
type AgyImportResponse struct {
	Account AccountID `json:"account"`
}

// VibeImportRequest names a sign-in directory under the engine host's vibe/imports.
// Only the owner socket accepts it. No credential travels with this request.
type VibeImportRequest struct {
	Label string `json:"label"`
	File  string `json:"file"`
}
type VibeImportResponse struct {
	Account AccountID `json:"account"`
}

type ConnectFlow string

const (
	ConnectFlowCallback ConnectFlow = "callback"
	ConnectFlowDevice   ConnectFlow = "device"
	ConnectFlowKey      ConnectFlow = "key"
	// ConnectFlowCode: the link is opened and the code the page shows (or the page's address) is sent back as the callback's RedirectURL.
	ConnectFlowCode ConnectFlow = "code"
)

type ConnectStatus string

const (
	ConnectPending   ConnectStatus = "pending"
	ConnectConnected ConnectStatus = "connected"
	ConnectFailed    ConnectStatus = "failed"
	ConnectExpired   ConnectStatus = "expired"
)

type AccountsConnectRequest struct {
	Provider AccountProvider `json:"provider"`
	Label    string          `json:"label"`
}
type AccountsReconnectRequest struct {
	AccountID AccountID `json:"accountId"`
}

type AccountsConnectResponse struct {
	Attempt   string      `json:"attempt"`
	Flow      ConnectFlow `json:"flow"`
	Link      string      `json:"link"`
	Code      string      `json:"code,omitempty"`
	ExpiresAt time.Time   `json:"expiresAt"`
}
type AccountsReconnectResponse struct {
	Attempt   string      `json:"attempt"`
	Flow      ConnectFlow `json:"flow"`
	Link      string      `json:"link"`
	Code      string      `json:"code,omitempty"`
	ExpiresAt time.Time   `json:"expiresAt"`
}
type AccountsConnectCallbackRequest struct {
	Attempt     string `json:"attempt"`
	RedirectURL string `json:"redirectUrl"`
}
type AccountsConnectCallbackResponse struct{}

// AccountsConnectCancelRequest ends a sign-in that waits, on the engine: an Antigravity sign-in is a process, which this kills and deletes. Another attempt's id is not found.
type AccountsConnectCancelRequest struct {
	Attempt string `json:"attempt"`
}
type AccountsConnectCancelResponse struct{}
type AccountsConnectStatusRequest struct {
	Attempt string `json:"attempt"`
}
type ConnectFailureReason string

const (
	ConnectAdoptionFailed ConnectFailureReason = "adoption_failed"
	ConnectWrongAccount   ConnectFailureReason = "wrong_account"
)

type AccountsConnectStatusResponse struct {
	Status    ConnectStatus        `json:"status"`
	AccountID AccountID            `json:"accountId,omitempty"`
	Reason    ConnectFailureReason `json:"reason,omitempty"`
}

// AccountsSetKeyRequest adds a key to a listed provider. With no Provider it adds an
// OpenAI-compatible provider from DisplayName and BaseURL. Models are hand-entered IDs
// for a provider that does not list its own.
type AccountsSetKeyRequest struct {
	Provider    AccountProvider `json:"provider,omitempty"`
	Label       string          `json:"label"`
	Key         string          `json:"key"`
	DisplayName string          `json:"displayName,omitempty"`
	BaseURL     string          `json:"baseUrl,omitempty"`
	Models      []string        `json:"models,omitempty"`
}
type AccountsSetKeyResponse struct {
	AccountID AccountID `json:"accountId"`
}

// Credential is an opaque JSON object parsed only by the model proxy. It holds
// access_token and refresh_token. Kimi may also supply domain and device_id.
// Anthropic may also supply email. OpenAI must supply account_id and may supply
// email. Meta's refresh_token is its identity token, and it may supply email.
// ExpiresAt is the access token expiry. The proxy may refresh after activation.
type AccountsImportOAuthRequest struct {
	Provider   AccountProvider `json:"provider"`
	Label      string          `json:"label"`
	ExpiresAt  time.Time       `json:"expiresAt"`
	Credential string          `json:"credential"`
}
type AccountsImportOAuthResponse struct {
	AccountID AccountID `json:"accountId"`
}
type AccountsRemoveRequest struct {
	AccountID AccountID `json:"accountId"`
}
type AccountsRemoveResponse struct{}
type AccountsSetLimitsRequest struct {
	AccountID AccountID `json:"accountId"`
	Rooms     []RoomID  `json:"rooms"`
	Preferred []RoomID  `json:"preferred"`
}
type AccountsSetLimitsResponse struct{}
type AccountsRenameRequest struct {
	AccountID AccountID `json:"accountId"`
	Label     string    `json:"label"`
}
type AccountsRenameResponse struct{}
type AccountsResumeRequest struct {
	AccountID AccountID `json:"accountId"`
}
type AccountsResumeResponse struct{}

// Profile is the stored profile. Images nil means true when set; profile.list always fills it.
type Profile struct {
	Description   string        `json:"description"`
	Taste         int           `json:"taste"`
	Diagnostics   int           `json:"diagnostics"`
	Intelligence  int           `json:"intelligence"`
	Cost          int           `json:"cost"`
	Name          ProfileName   `json:"name"`
	Provider      ModelProvider `json:"provider"`
	Model         string        `json:"model"`
	Images        *bool         `json:"images,omitempty"`
	Thinking      ThinkingLevel `json:"thinking"`
	AllowedModels []string      `json:"allowedModels"`
	CompactTokens int           `json:"compactTokens"`
	MaxConcurrent int           `json:"maxConcurrent"`
	// Harness is empty for pig in a request; profile.list always names it.
	Harness Harness `json:"harness,omitempty"`
	// AccountProvider names the account provider that serves the profile's models where more than one provider serves the
	// same model and one of them is governed. Dyna never picks between such providers itself. Profiles that name a model
	// must agree on its provider.
	AccountProvider AccountProvider `json:"accountProvider,omitempty"`
}
type ProfileSetRequest struct {
	Create  bool    `json:"create"`
	Profile Profile `json:"profile"`
}
type ProfileSetResponse struct{}
type ProfileRemoveRequest struct {
	Name ProfileName `json:"name"`
	// Replacement receives every open session on Name. Without it, a profile in use is not removed.
	Replacement ProfileName `json:"replacement,omitempty"`
}
type ProfileRemoveResponse struct{}
type AccountFailureReason string

const (
	AccountSignInRejected    AccountFailureReason = "sign_in_rejected"
	AccountRefreshFailed     AccountFailureReason = "refresh_failed"
	AccountProxyFailed       AccountFailureReason = "proxy_failed"
	AccountCredentialMissing AccountFailureReason = "credential_missing"
)

// AccountFailed tells room roots that an account needs the owner, once until it serves again.
type AccountFailed struct {
	AccountID AccountID            `json:"accountId"`
	Reason    AccountFailureReason `json:"reason"`
	// Name is the account as the owner sees it, such as "Claude account pipsqueak.tasks".
	Name string `json:"name,omitempty"`
	// SignInBy is when an account whose renewal was refused stops serving; none once it has.
	SignInBy     *time.Time           `json:"signInBy,omitempty"`
	RenewalError *AccountRenewalError `json:"renewalError,omitempty"`
}

func (AccountFailed) EventType() EventType { return "account.failed" }
func (AccountFailed) isEventBody()         {}

type AccountQuotaLow struct {
	AccountID        AccountID `json:"accountId"`
	Window           string    `json:"window"`
	RemainingPercent float64   `json:"remainingPercent"`
	Floor            float64   `json:"floor"`
}

func (AccountQuotaLow) EventType() EventType { return "account.quota_low" }
func (AccountQuotaLow) isEventBody()         {}
