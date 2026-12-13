// Package api serves the engine's local HTTP API.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/coder/websocket"
	"io"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
	"github.com/resident-labs/dyna/engine/agyexit"
	"github.com/resident-labs/dyna/engine/connect"
	"github.com/resident-labs/dyna/engine/githubwrites"
	"github.com/resident-labs/dyna/engine/store"
)

type API struct {
	service    Service
	Build      string
	model      func(Caller) http.Handler
	localModel http.Handler
	git        func(Caller) http.Handler
	github     http.Handler
	githubRoom func(contract.RoomID) http.Handler
	web        *Web
	files      func(Caller) http.Handler
	shared     func(Caller) http.Handler
	browser    func(Caller) http.Handler
	connect    ConnectOperations

	conversations     Conversations
	conversationModel func(Conversation, Pin) http.Handler
}

type ConnectOperations interface {
	Start(context.Context, contract.ConnectStartRequest) error
	Status(context.Context) (contract.ConnectStatusResponse, error)
	Cancel(context.Context) error
	Unlink(context.Context) error
}

func (a *API) SetConnectOperations(ops ConnectOperations) { a.connect = ops }

func New(service Service, model func(Caller) http.Handler) *API {
	return &API{service: service, model: model}
}

func (a *API) SetFilesRoute(route func(Caller) http.Handler)   { a.files = route }
func (a *API) SetSharedRoute(route func(Caller) http.Handler)  { a.shared = route }
func (a *API) SetBrowserRoute(route func(Caller) http.Handler) { a.browser = route }

// SetLocalModelRoute configures the owner socket's model route before opening sockets.
func (a *API) SetLocalModelRoute(route http.Handler) { a.localModel = route }

// SetGitHubRead configures the GitHub route of a Run's socket before opening sockets.
func (a *API) SetGitHubRead(route http.Handler) { a.github = route }

func (a *API) SetGitHubRoomRead(route func(contract.RoomID) http.Handler) { a.githubRoom = route }

// githubTools serves GitHub's MCP tools to a box: the reads, and the writes the room's githubWrites setting allows unless readOnly.
// The service holds them, because a box's hello says whether they are there; a service without them, such as a test's, has none.
func (a *API) githubTools(c Caller, w http.ResponseWriter, r *http.Request, readOnly bool) {
	if held, ok := a.service.(interface{ GitHubTools() http.Handler }); ok {
		if tools := held.GitHubTools(); tools != nil {
			// The room is the socket's: the engine fixed it when it opened this socket for the box, and the request has no say.
			var grant contract.GitHubWrites
			if writes, ok := a.service.(interface {
				GitHubWritesOf(context.Context, contract.RoomID) (contract.GitHubWrites, error)
			}); ok && !readOnly {
				var err error
				if grant, err = writes.GitHubWritesOf(r.Context(), c.Room); err != nil {
					writeError(w, &contract.Error{Code: contract.ErrUnavailable, Message: "the room's githubWrites setting could not be read"})
					return
				}
			}
			tools.ServeHTTP(w, r.WithContext(githubwrites.WithSession(githubwrites.WithAllowed(r.Context(), grant), c.Principal.Session)))
			return
		}
	}
	writeError(w, &contract.Error{Code: contract.ErrUnavailable, Message: "GitHub reads are not available: the engine has no GitHub token"})
}

// SetGitRoute configures the per-box git route before opening sockets.
func (a *API) SetGitRoute(route func(Caller) http.Handler) { a.git = route }

// runTrackRequest is a Run's pr.track or issue.track. A Run lists no sessions, so it names one as a post does.
type runTrackRequest struct {
	Repo    contract.RepoName `json:"repo"`
	Number  int               `json:"number"`
	Session string            `json:"session,omitempty"`
}

// runCall serves one path of a Run's socket.
func runCall[Req, Res any](mux *http.ServeMux, method contract.Method, fn func(context.Context, Req) (Res, *contract.Error)) {
	mux.HandleFunc("POST /v1/"+string(method), func(w http.ResponseWriter, r *http.Request) {
		var req Req
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeError(w, badBody(err))
			return
		}
		result, err := fn(r.Context(), req)
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
}

// runHandler is all a Run's socket serves. POST /v1/post posts in the room, and POST /v1/pr.track and /v1/issue.track
// track a PR or an issue for one of its sessions. Every other path is GitHub's, because gh sends its API paths unchanged
// over a Unix socket. The method table is not involved: no method is open to a Run.
func (a *API) runHandler(sub contract.SubscriptionID, room contract.RoomID) http.Handler {
	mux := http.NewServeMux()
	runCall(mux, contract.MethodPost, func(ctx context.Context, req contract.PostRequest) (contract.PostResponse, *contract.Error) {
		return a.service.HookPost(ctx, sub, room, req)
	})
	runCall(mux, contract.MethodPrTrack, func(ctx context.Context, req runTrackRequest) (contract.PrTrackResponse, *contract.Error) {
		return a.service.HookTrack(ctx, room, req.Session, contract.PrTrackRequest{Repo: req.Repo, Number: req.Number})
	})
	runCall(mux, contract.MethodIssueTrack, func(ctx context.Context, req runTrackRequest) (contract.IssueTrackResponse, *contract.Error) {
		return a.service.HookTrackIssue(ctx, room, req.Session, contract.IssueTrackRequest{Repo: req.Repo, Number: req.Number})
	})
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, _ *http.Request) { writeError(w, forbidden()) })
	if a.githubRoom != nil {
		mux.Handle("/", a.githubRoom(room))
	} else if a.github != nil {
		mux.Handle("/", a.github)
	}
	return mux
}

type callerKey struct{}

func requestCaller(ctx context.Context, fallback Caller) Caller {
	if c, ok := ctx.Value(callerKey{}).(Caller); ok {
		return c
	}
	return fallback
}

func (a *API) handler(c Caller) http.Handler {
	if box(c) {
		// A listener can predate hello or be recreated after it. Read the assignment at admission.
		c.boxHarness = a.service.BoxHarness
	}
	mux := http.NewServeMux()
	call(mux, contract.MethodWebSearch, c, a.service.WebSearch)
	call(mux, contract.MethodGitSign, c, a.service.GitSign)
	call(mux, contract.MethodSigningKey, c, a.service.SigningKey)
	call(mux, contract.MethodWebsearchSetKey, c, a.service.WebsearchSetKey)
	call(mux, contract.MethodWebsearchRemoveKey, c, a.service.WebsearchRemoveKey)
	call(mux, contract.MethodConnectStart, c, func(ctx context.Context, _ contract.Principal, req contract.ConnectStartRequest) (contract.ConnectStartResponse, *contract.Error) {
		if a.connect == nil {
			return contract.ConnectStartResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Connect unavailable"}
		}
		if err := a.connect.Start(ctx, req); err != nil {
			return contract.ConnectStartResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Connect start failed"}
		}
		return contract.ConnectStartResponse{}, nil
	})
	call(mux, contract.MethodConnectStatus, c, func(ctx context.Context, _ contract.Principal, _ contract.ConnectStatusRequest) (contract.ConnectStatusResponse, *contract.Error) {
		if a.connect == nil {
			return contract.ConnectStatusResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Connect unavailable"}
		}
		out, err := a.connect.Status(ctx)
		if err != nil {
			return contract.ConnectStatusResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Connect status unavailable"}
		}
		if a.web != nil {
			routes, tunnel := a.web.routeOrigins(ctx)
			out.Routes = connect.RankedRoutes(routes, tunnel)
			out.Tunnel = tunnel
		}
		return out, nil
	})
	call(mux, contract.MethodConnectCancel, c, func(ctx context.Context, _ contract.Principal, _ contract.ConnectCancelRequest) (contract.ConnectCancelResponse, *contract.Error) {
		if a.connect == nil || a.connect.Cancel(ctx) != nil {
			return contract.ConnectCancelResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Connect cancel failed"}
		}
		return contract.ConnectCancelResponse{}, nil
	})
	call(mux, contract.MethodConnectUnlink, c, func(ctx context.Context, _ contract.Principal, _ contract.ConnectUnlinkRequest) (contract.ConnectUnlinkResponse, *contract.Error) {
		if a.connect == nil || a.connect.Unlink(ctx) != nil {
			return contract.ConnectUnlinkResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Connect unlink failed"}
		}
		return contract.ConnectUnlinkResponse{}, nil
	})
	call(mux, contract.MethodWebLogin, c, func(ctx context.Context, p contract.Principal, req contract.WebLoginRequest) (contract.WebLoginResponse, *contract.Error) {
		if a.web == nil {
			return contract.WebLoginResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "the engine was started without --web.listen"}
		}
		return a.web.login(ctx, p, req)
	})
	call(mux, contract.MethodContextSnapshot, c, a.service.ContextSnapshot)
	call(mux, contract.MethodGoalSet, c, a.service.GoalSet)
	call(mux, contract.MethodGoalList, c, a.service.GoalList)
	call(mux, contract.MethodGoalItem, c, a.service.GoalItem)
	call(mux, contract.MethodGoalDone, c, a.service.GoalDone)
	call(mux, contract.MethodGoalJournal, c, a.service.GoalJournal)
	call(mux, contract.MethodWorkflow2Run, c, a.service.Workflow2Run)
	call(mux, contract.MethodWorkflow2Script, c, a.service.Workflow2Script)
	call(mux, contract.MethodWorkflow2Apply, c, a.service.Workflow2Apply)
	call(mux, contract.MethodWorkflow2Send, c, a.service.Workflow2Send)
	call(mux, contract.MethodWorkflow2Steer, c, a.service.Workflow2Steer)
	call(mux, contract.MethodWorkflow2Stop, c, a.service.Workflow2Stop)
	call(mux, contract.MethodWorkflow2List, c, a.service.Workflow2List)
	call(mux, contract.MethodWorkflow2Status, c, a.service.Workflow2Status)
	call(mux, contract.MethodWorkflow2Node, c, a.service.Workflow2Node)
	call(mux, contract.MethodWorkflow2NodeStart, c, a.service.Workflow2NodeStart)
	call(mux, contract.MethodWorkflow2NodeEnd, c, a.service.Workflow2NodeEnd)
	call(mux, contract.MethodWorkflow2Take, c, a.service.Workflow2Take)
	call(mux, contract.MethodWorkflow2ItemEnd, c, a.service.Workflow2ItemEnd)
	call(mux, contract.MethodWorkflow2Post, c, a.service.Workflow2Post)
	call(mux, contract.MethodWorkflow2StatusLine, c, a.service.Workflow2StatusLine)
	call(mux, contract.MethodWorkflow2Ended, c, a.service.Workflow2Ended)
	// Workflows v2's methods answer under workflow2.* too, their name before the switch from v1: a box keeps the binary it
	// started with until it restarts, and its runs and its agents' dyna command go on through the deploy. Removed with v1.
	for _, m := range []contract.Method{contract.MethodWorkflow2Run, contract.MethodWorkflow2Send, contract.MethodWorkflow2Steer, contract.MethodWorkflow2Stop, contract.MethodWorkflow2List, contract.MethodWorkflow2Status, contract.MethodWorkflow2Node, contract.MethodWorkflow2NodeStart, contract.MethodWorkflow2NodeEnd, contract.MethodWorkflow2Take, contract.MethodWorkflow2ItemEnd, contract.MethodWorkflow2Post, contract.MethodWorkflow2StatusLine, contract.MethodWorkflow2Ended} {
		mux.HandleFunc("POST /v1/workflow2."+strings.TrimPrefix(string(m), "workflow."), func(w http.ResponseWriter, r *http.Request) {
			r = r.Clone(r.Context())
			r.URL.Path, r.URL.RawPath = "/v1/"+string(m), ""
			mux.ServeHTTP(w, r)
		})
	}
	call(mux, contract.MethodSubscriptionAdd, c, a.service.SubscriptionAdd)
	call(mux, contract.MethodSubscriptionList, c, a.service.SubscriptionList)
	call(mux, contract.MethodSubscriptionRemove, c, a.service.SubscriptionRemove)
	call(mux, contract.MethodSubscriptionSetEnabled, c, a.service.SubscriptionSetEnabled)
	call(mux, contract.MethodAddonList, c, a.service.AddonList)
	call(mux, contract.MethodAddonSetEnabled, c, a.service.AddonSetEnabled)
	call(mux, contract.MethodAddonSetRootOnly, c, a.service.AddonSetRootOnly)
	call(mux, contract.MethodAddonSetHosts, c, a.service.AddonSetHosts)
	call(mux, contract.MethodBoxNotice, c, a.service.BoxNotice)
	call(mux, contract.MethodMCPAdd, c, a.service.MCPAdd)
	call(mux, contract.MethodMCPList, c, a.service.MCPList)
	call(mux, contract.MethodMCPRemove, c, a.service.MCPRemove)
	call(mux, contract.MethodPackageAdd, c, a.service.PackageAdd)
	call(mux, contract.MethodPackageList, c, a.service.PackageList)
	call(mux, contract.MethodPackageRemove, c, a.service.PackageRemove)
	call(mux, contract.MethodSkillList, c, a.service.SkillList)
	call(mux, contract.MethodSkillRemove, c, a.service.SkillRemove)
	call(mux, contract.MethodSkillSave, c, a.service.SkillSave)
	call(mux, contract.MethodImageList, c, a.service.ImageList)
	call(mux, contract.MethodImageRemove, c, a.service.ImageRemove)
	call(mux, contract.MethodImageSave, c, a.service.ImageSave)
	call(mux, contract.MethodImageShow, c, a.service.ImageShow)
	call(mux, contract.MethodInstructionsGet, c, a.service.InstructionsGet)
	call(mux, contract.MethodInstructionsSet, c, a.service.InstructionsSet)
	call(mux, contract.MethodDevicePair, c, func(ctx context.Context, p contract.Principal, req contract.DevicePairRequest) (contract.DevicePairResponse, *contract.Error) {
		out, problem := a.service.DevicePair(ctx, p, req)
		if a.web != nil {
			out.Routes = a.web.PublicRoutes()
		}
		return out, problem
	})
	call(mux, contract.MethodDeviceList, c, a.service.DeviceList)
	call(mux, contract.MethodDeviceScopes, c, func(ctx context.Context, _ contract.Principal, _ contract.DeviceScopesRequest) (contract.DeviceScopesResponse, *contract.Error) {
		c := requestCaller(ctx, c)
		if c.Web {
			return contract.DeviceScopesResponse{Scopes: c.Scopes, Host: c.Host}, nil
		}
		return contract.DeviceScopesResponse{Scopes: store.FullDeviceScopes}, nil
	})
	call(mux, contract.MethodDeviceRevoke, c, a.service.DeviceRevoke)
	call(mux, contract.MethodDeviceSetScopes, c, a.service.DeviceSetScopes)
	call(mux, contract.MethodDeviceSetHost, c, a.service.DeviceSetHost)
	call(mux, contract.MethodConversationRead, c, a.service.ConversationRead)
	call(mux, contract.MethodRoomSetLimits, c, a.service.RoomSetLimits)
	call(mux, contract.MethodRoomPause, c, a.service.RoomPause)
	call(mux, contract.MethodSessionStop, c, a.service.SessionStop)
	call(mux, contract.MethodAgentDispatch, c, a.service.AgentDispatch)
	call(mux, contract.MethodAgentStarted, c, a.service.AgentStarted)
	call(mux, contract.MethodAgentEnded, c, a.service.AgentEnded)
	call(mux, contract.MethodAgentPost, c, a.service.AgentPost)
	call(mux, contract.MethodRoomList, c, a.service.RoomList)
	call(mux, contract.MethodSessionList, c, a.service.SessionList)
	call(mux, contract.MethodHostexecRun, c, a.service.HostexecRun)
	call(mux, contract.MethodHostexecStop, c, a.service.HostexecStop)
	call(mux, contract.MethodHostexecList, c, a.service.HostexecList)
	call(mux, contract.MethodOpSubmit, c, func(ctx context.Context, p contract.Principal, req contract.OpSubmitRequest) (contract.OpSubmitResponse, *contract.Error) {
		c := requestCaller(ctx, c)
		if c.Web {
			scope := a.service.OperationScope(req.Operation.Kind)
			if scope == "" || !hasScope(c, scope) {
				return contract.OpSubmitResponse{}, forbidden()
			}
		}
		if req.Operation.Kind == (contract.HostexecRunArgs{}).OpKind() {
			return contract.OpSubmitResponse{}, forbidden()
		}
		if box(c) {
			if problem := pinRoom(&req.Operation.Room, c); problem != nil {
				return contract.OpSubmitResponse{}, problem
			}
			if grant, ok := req.Operation.Args.(contract.HostexecGrantArgs); ok {
				grant.Room = c.Room
				// A to with a session and no kind names that session; only an empty to means the caller.
				if grant.To == (contract.Principal{}) {
					grant.To = c.Principal
				}
				req.Operation.Args = grant
			}
		}
		return a.service.OpSubmit(ctx, p, req)
	})
	call(mux, contract.MethodOpDecide, c, a.service.OpDecide)
	call(mux, contract.MethodOpWithdraw, c, a.service.OpWithdraw)
	call(mux, contract.MethodOpList, c, a.service.OpList)
	call(mux, contract.MethodQuestionAsk, c, a.service.QuestionAsk)
	call(mux, contract.MethodQuestionAnswer, c, a.service.QuestionAnswer)
	call(mux, contract.MethodQuestionList, c, a.service.QuestionList)
	call(mux, contract.MethodHostAdd, c, a.service.HostAdd)
	call(mux, contract.MethodHostList, c, a.service.HostList)
	call(mux, contract.MethodHostRemove, c, a.service.HostRemove)
	call(mux, contract.MethodPoolAdd, c, a.service.PoolAdd)
	call(mux, contract.MethodPoolList, c, a.service.PoolList)
	call(mux, contract.MethodPoolRemove, c, a.service.PoolRemove)
	call(mux, contract.MethodPoolSet, c, a.service.PoolSet)
	call(mux, contract.MethodServiceSet, c, a.service.ServiceSet)
	call(mux, contract.MethodServiceList, c, a.service.ServiceList)
	call(mux, contract.MethodServiceShow, c, a.service.ServiceShow)
	call(mux, contract.MethodServiceLogs, c, a.service.ServiceLogs)
	call(mux, contract.MethodServiceRestart, c, a.service.ServiceRestart)
	call(mux, contract.MethodServiceStop, c, a.service.ServiceStop)
	call(mux, contract.MethodServiceStart, c, a.service.ServiceStart)
	call(mux, contract.MethodServiceUpdate, c, a.service.ServiceUpdate)
	call(mux, contract.MethodServiceRollback, c, a.service.ServiceRollback)
	call(mux, contract.MethodServiceRemove, c, a.service.ServiceRemove)
	call(mux, contract.MethodServiceSecretSet, c, a.service.ServiceSecretSet)
	call(mux, contract.MethodServiceSend, c, a.service.ServiceSend)
	call(mux, contract.MethodRoomHosts, c, a.service.RoomHosts)
	call(mux, contract.MethodProfileList, c, a.service.ProfileList)
	call(mux, contract.MethodProfileSet, c, a.service.ProfileSet)
	call(mux, contract.MethodProfileRemove, c, a.service.ProfileRemove)
	call(mux, contract.MethodAccountsList, c, a.service.AccountsList)
	call(mux, contract.MethodAccountsSetLimits, c, a.service.AccountsSetLimits)
	call(mux, contract.MethodAccountsActivate, c, a.service.AccountsActivate)
	call(mux, contract.MethodAccountsRemove, c, a.service.AccountsRemove)
	call(mux, contract.MethodAccountsRename, c, a.service.AccountsRename)
	call(mux, contract.MethodAccountsResume, c, a.service.AccountsResume)
	call(mux, contract.MethodAccountsConnect, c, a.service.AccountsConnect)
	call(mux, contract.MethodAccountsReconnect, c, a.service.AccountsReconnect)
	call(mux, contract.MethodAccountsConnectCallback, c, a.service.AccountsConnectCallback)
	call(mux, contract.MethodAccountsConnectStatus, c, a.service.AccountsConnectStatus)
	call(mux, contract.MethodAccountsConnectCancel, c, a.service.AccountsConnectCancel)
	call(mux, contract.MethodAgyUse, c, a.service.AgyUse)
	call(mux, contract.MethodAgyImport, c, a.service.AgyImport)
	call(mux, contract.MethodAccountsSetKey, c, a.service.AccountsSetKey)
	call(mux, contract.MethodAccountsImportOAuth, c, a.service.AccountsImportOAuth)
	call(mux, contract.MethodAccountsQuota, c, a.service.AccountsQuota)
	call(mux, contract.MethodProxyKey, c, a.service.ProxyKey)
	call(mux, contract.MethodProxyUsage, c, a.service.ProxyUsage)
	call(mux, contract.MethodRoomCreate, c, a.service.RoomCreate)
	call(mux, contract.MethodRoomDelete, c, a.service.RoomDelete)
	call(mux, contract.MethodHostSetLimits, c, a.service.HostSetLimits)
	call(mux, contract.MethodHostAgySeed, c, a.service.HostAgySeed)
	call(mux, contract.MethodHostSet, c, a.service.HostSet)
	call(mux, contract.MethodRoomGitHub, c, func(ctx context.Context, who contract.Principal, req contract.RoomGitHubRequest) (contract.RoomGitHubResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			RoomGitHub(context.Context, contract.Principal, contract.RoomGitHubRequest) (contract.RoomGitHubResponse, *contract.Error)
		}); ok {
			return service.RoomGitHub(ctx, who, req)
		}
		return contract.RoomGitHubResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "GitHub accounts unavailable"}
	})
	call(mux, contract.MethodDiscordConfigure, c, func(ctx context.Context, who contract.Principal, req contract.DiscordConfigureRequest) (contract.DiscordConfigureResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordConfigure(context.Context, contract.Principal, contract.DiscordConfigureRequest) (contract.DiscordConfigureResponse, *contract.Error)
		}); ok {
			return service.DiscordConfigure(ctx, who, req)
		}
		return contract.DiscordConfigureResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(mux, contract.MethodRoomDiscord, c, func(ctx context.Context, who contract.Principal, req contract.RoomDiscordRequest) (contract.RoomDiscordResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			RoomDiscord(context.Context, contract.Principal, contract.RoomDiscordRequest) (contract.RoomDiscordResponse, *contract.Error)
		}); ok {
			return service.RoomDiscord(ctx, who, req)
		}
		return contract.RoomDiscordResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(mux, contract.MethodDiscordAPI, c, func(ctx context.Context, who contract.Principal, req contract.DiscordAPIRequest) (contract.DiscordAPIResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordAPI(context.Context, contract.Principal, contract.DiscordAPIRequest) (contract.DiscordAPIResponse, *contract.Error)
		}); ok {
			return service.DiscordAPI(ctx, who, req)
		}
		return contract.DiscordAPIResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(mux, contract.MethodDiscordExport, c, func(ctx context.Context, who contract.Principal, req contract.DiscordExportRequest) (contract.DiscordFolderResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordExport(context.Context, contract.Principal, contract.DiscordExportRequest) (contract.DiscordFolderResponse, *contract.Error)
		}); ok {
			return service.DiscordExport(ctx, who, req)
		}
		return contract.DiscordFolderResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(mux, contract.MethodDiscordPlan, c, func(ctx context.Context, who contract.Principal, req contract.DiscordPlanRequest) (contract.DiscordFolderResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordPlan(context.Context, contract.Principal, contract.DiscordPlanRequest) (contract.DiscordFolderResponse, *contract.Error)
		}); ok {
			return service.DiscordPlan(ctx, who, req)
		}
		return contract.DiscordFolderResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(mux, contract.MethodDiscordApply, c, func(ctx context.Context, who contract.Principal, req contract.DiscordApplyRequest) (contract.DiscordFolderResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordApply(context.Context, contract.Principal, contract.DiscordApplyRequest) (contract.DiscordFolderResponse, *contract.Error)
		}); ok {
			return service.DiscordApply(ctx, who, req)
		}
		return contract.DiscordFolderResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(mux, contract.MethodDiscordCheck, c, func(ctx context.Context, who contract.Principal, req contract.DiscordCheckRequest) (contract.DiscordCheckResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordCheck(context.Context, contract.Principal, contract.DiscordCheckRequest) (contract.DiscordCheckResponse, *contract.Error)
		}); ok {
			return service.DiscordCheck(ctx, who, req)
		}
		return contract.DiscordCheckResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(mux, contract.MethodDiscordPolicy, c, func(ctx context.Context, who contract.Principal, req contract.DiscordPolicyRequest) (contract.DiscordPolicyResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordPolicy(context.Context, contract.Principal, contract.DiscordPolicyRequest) (contract.DiscordPolicyResponse, *contract.Error)
		}); ok {
			return service.DiscordPolicy(ctx, who, req)
		}
		return contract.DiscordPolicyResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(mux, contract.MethodDiscordInstructions, c, func(ctx context.Context, who contract.Principal, req contract.DiscordInstructionsRequest) (contract.DiscordInstructionsResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordInstructions(context.Context, contract.Principal, contract.DiscordInstructionsRequest) (contract.DiscordInstructionsResponse, *contract.Error)
		}); ok {
			return service.DiscordInstructions(ctx, who, req)
		}
		return contract.DiscordInstructionsResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(mux, contract.MethodDiscordRead, c, func(ctx context.Context, who contract.Principal, req contract.DiscordReadRequest) (contract.DiscordReadResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordRead(context.Context, contract.Principal, contract.DiscordReadRequest) (contract.DiscordReadResponse, *contract.Error)
		}); ok {
			return service.DiscordRead(ctx, who, req)
		}
		return contract.DiscordReadResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(mux, contract.MethodDiscordSend, c, func(ctx context.Context, who contract.Principal, req contract.DiscordSendRequest) (contract.DiscordSendResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordSend(context.Context, contract.Principal, contract.DiscordSendRequest) (contract.DiscordSendResponse, *contract.Error)
		}); ok {
			return service.DiscordSend(ctx, who, req)
		}
		return contract.DiscordSendResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(mux, contract.MethodOwnerTimezone, c, a.service.OwnerTimezone)
	call(mux, contract.MethodOwnerAccountRoom, c, a.service.OwnerAccountRoom)
	call(mux, contract.MethodRoomSet, c, a.service.RoomSet)
	call(mux, contract.MethodRoomRepoAdd, c, a.service.RoomRepoAdd)
	call(mux, contract.MethodRoomRepoRemove, c, a.service.RoomRepoRemove)
	call(mux, contract.MethodRoomRepos, c, a.service.RoomRepos)
	call(mux, contract.MethodRepoCISet, c, a.service.RepoCISet)
	call(mux, contract.MethodSessionStart, c, a.service.SessionStart)
	call(mux, contract.MethodComposeList, c, a.service.ComposeList)
	call(mux, contract.MethodSessionMove, c, a.service.SessionMove)
	call(mux, contract.MethodSessionClose, c, a.service.SessionClose)
	call(mux, contract.MethodSessionSetProfile, c, a.service.SessionSetProfile)
	call(mux, contract.MethodSessionSetSize, c, a.service.SessionSetSize)
	call(mux, contract.MethodSessionAccount, c, a.service.SessionAccount)
	call(mux, contract.MethodSessionResponsibilities, c, a.service.SessionResponsibilities)
	call(mux, contract.MethodSessionSetAccount, c, a.service.SessionSetAccount)
	call(mux, contract.MethodSessionSetBranch, c, a.service.SessionSetBranch)
	call(mux, contract.MethodSessionClear, c, a.service.SessionClear)
	call(mux, contract.MethodSessionReplaceBox, c, a.service.SessionReplaceBox)
	call(mux, contract.MethodSessionRestart, c, a.service.SessionRestart)
	call(mux, contract.MethodSessionRefresh, c, a.service.SessionRefresh)
	call(mux, contract.MethodSessionSearch, c, a.service.SessionSearch)
	call(mux, contract.MethodPostSearch, c, a.service.PostSearch)
	call(mux, contract.MethodSearchPosts, c, a.service.SearchPosts)
	call(mux, contract.MethodSearchSessions, c, a.service.SearchSessions)
	call(mux, contract.MethodSearchRooms, c, a.service.SearchRooms)
	call(mux, contract.MethodHistoryRead, c, a.service.HistoryRead)
	call(mux, contract.MethodTranscriptDigest, c, a.service.TranscriptDigest)
	call(mux, contract.MethodPrList, c, a.service.PrList)
	call(mux, contract.MethodPrStatus, c, a.service.PrStatus)
	call(mux, contract.MethodPrTrack, c, a.service.PrTrack)
	call(mux, contract.MethodPrUntrack, c, a.service.PrUntrack)
	call(mux, contract.MethodIssueList, c, a.service.IssueList)
	call(mux, contract.MethodIssueStatus, c, a.service.IssueStatus)
	call(mux, contract.MethodIssueTrack, c, a.service.IssueTrack)
	call(mux, contract.MethodIssueUntrack, c, a.service.IssueUntrack)
	call(mux, contract.MethodPost, c, a.service.Post)
	call(mux, contract.MethodEventsList, c, a.service.EventsList)
	call(mux, contract.MethodShellOutput, c, a.service.ShellOutput)
	call(mux, contract.MethodBoxStats, c, a.service.BoxStats)
	call(mux, contract.MethodBoxStatsReport, c, a.service.BoxStatsReport)
	call(mux, contract.MethodComputeAnswer, c, a.service.ComputeAnswer)
	mux.HandleFunc("GET /v1/shell/watch", func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r.Context(), c)
		w.Header().Set("Cache-Control", "no-store")
		if !owner(c) || !hasScope(c, contract.ScopeTerminal) {
			writeError(w, forbidden())
			return
		}
		id := contract.SessionID(r.URL.Query().Get("session"))
		if id == "" {
			writeError(w, invalid())
			return
		}
		ch, problem := a.service.ShellWatch(r.Context(), id)
		if problem != nil {
			writeError(w, problem)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f, ok := w.(http.Flusher)
		if !ok {
			return
		}
		f.Flush()
		for job := range ch {
			data, err := json.Marshal(job)
			if err != nil {
				return
			}
			if _, err = fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			f.Flush()
		}
	})
	call(mux, contract.MethodComputerChanged, c, a.service.ComputerChanged)
	call(mux, contract.MethodComputerStart, c, func(ctx context.Context, p contract.Principal, req contract.ComputerStartRequest) (contract.ComputerStartResponse, *contract.Error) {
		if req.Session == "" {
			return contract.ComputerStartResponse{}, invalid()
		}
		return a.service.ComputerStart(ctx, p, req)
	})
	call(mux, contract.MethodBrowserCreate, c, a.service.BrowserCreate)
	call(mux, contract.MethodBrowserList, c, a.service.BrowserList)
	call(mux, contract.MethodBrowserRemove, c, a.service.BrowserRemove)
	call(mux, contract.MethodVoiceStatus, c, a.service.VoiceStatus)
	call(mux, contract.MethodVoiceStop, c, a.service.VoiceStop)
	mux.HandleFunc("GET /v1/voice", func(w http.ResponseWriter, r *http.Request) {
		caller := requestCaller(r.Context(), c)
		if !owner(caller) || !hasScope(caller, contract.ScopeOperate) {
			writeError(w, forbidden())
			return
		}
		room := contract.RoomID(r.URL.Query().Get("room"))
		if room == "" {
			writeError(w, invalid())
			return
		}
		run, problem := a.service.Voice(r.Context(), room)
		if problem != nil {
			writeError(w, problem)
			return
		}
		page, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer page.CloseNow()
		if err := run(page); err != nil {
			_ = page.Close(websocket.StatusInternalError, "voice call ended")
		}
	})
	mux.HandleFunc("GET /v1/terminal", func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r.Context(), c)
		if !owner(c) || !hasScope(c, contract.ScopeTerminal) {
			writeError(w, forbidden())
			return
		}
		q := r.URL.Query()
		session, host := contract.SessionID(q.Get("box")), contract.HostName(q.Get("host"))
		cols, e1 := strconv.Atoi(q.Get("cols"))
		rows, e2 := strconv.Atoi(q.Get("rows"))
		if (session == "") == (host == "") || e1 != nil || e2 != nil || cols < 1 || cols > 1000 || rows < 1 || rows > 1000 {
			writeError(w, invalid())
			return
		}
		argv, release, err := a.service.Terminal(r.Context(), session, host)
		if err != nil {
			writeError(w, err)
			return
		}
		defer release()
		terminal(w, r, argv, uint16(cols), uint16(rows))
	})
	mux.HandleFunc("GET /v1/computers/stream", func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r.Context(), c)
		if !owner(c) || !hasScope(c, contract.ScopeComputers) {
			writeError(w, forbidden())
			return
		}
		session := contract.SessionID(r.URL.Query().Get("session"))
		if session == "" {
			writeError(w, invalid())
			return
		}
		argv, release, err := a.service.ComputerStream(r.Context(), session)
		if err != nil {
			writeError(w, err)
			return
		}
		defer release()
		computerStream(w, r, argv)
	})
	call(mux, contract.MethodBoxHello, c, a.service.BoxHello)
	call(mux, contract.MethodBoxCompacted, c, a.service.BoxCompacted)
	call(mux, contract.MethodTurnOutput, c, a.service.TurnOutput)
	call(mux, contract.MethodTurnActivity, c, a.service.TurnActivity)
	call(mux, contract.MethodDeliveryDone, c, a.service.DeliveryDone)
	call(mux, contract.MethodDiffSaved, c, a.service.DiffSaved)
	call(mux, contract.MethodTranscriptAppend, c, a.service.TranscriptAppend)
	call(mux, contract.MethodTranscriptFetch, c, a.service.TranscriptFetch)
	call(mux, contract.MethodTranscriptRead, c, a.service.TranscriptRead)
	call(mux, contract.MethodSessionWork, c, a.service.SessionWork)
	call(mux, contract.MethodShellJobEnded, c, a.service.ShellJobEnded)
	call(mux, contract.MethodShellJobRunning, c, a.service.ShellJobRunning)
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r.Context(), c)
		if !user(c) || !hasScope(c, contract.ScopeRead) {
			writeError(w, forbidden())
			return
		}
		room := contract.RoomID(r.URL.Query().Get("room"))
		if c.Principal.Kind == contract.PrincipalSession && (room == "" || room != c.Room) {
			writeError(w, forbidden())
			return
		}
		combined := r.URL.Query().Has("roomAfter")
		if combined && c.Principal.Kind != contract.PrincipalOwner {
			writeError(w, forbidden())
			return
		}
		if combined && room == "" {
			writeError(w, invalid())
			return
		}
		var after int64
		s := r.URL.Query().Get("after")
		if !combined && r.Header.Get("Last-Event-ID") != "" {
			s = r.Header.Get("Last-Event-ID")
		}
		if s != "" {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil || n < 0 {
				writeError(w, invalid())
				return
			}
			after = n
		}
		var ch <-chan contract.Event
		var err *contract.Error
		if combined {
			roomAfter, parseErr := strconv.ParseInt(r.URL.Query().Get("roomAfter"), 10, 64)
			if parseErr != nil || roomAfter < 0 {
				writeError(w, invalid())
				return
			}
			if last := r.Header.Get("Last-Event-ID"); last != "" {
				n, parseErr := strconv.ParseInt(last, 10, 64)
				if parseErr != nil || n < 0 {
					writeError(w, invalid())
					return
				}
				after, roomAfter = max(after, n), max(roomAfter, n)
			}
			ch, err = a.service.CombinedEvents(r.Context(), c.Principal, room, after, roomAfter)
		} else {
			ch, err = a.service.Events(r.Context(), c.Principal, room, after)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f, ok := w.(http.Flusher)
		if !ok {
			return
		}
		data, marshalErr := json.Marshal(contract.StreamHello{Build: a.Build, HeartbeatMs: 15000, RoomUnion: c.Principal.Kind == contract.PrincipalOwner})
		if marshalErr != nil {
			return
		}
		if _, writeErr := fmt.Fprintf(w, "event: hello\ndata: %s\n\n", data); writeErr != nil {
			return
		}
		f.Flush()
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if _, err := fmt.Fprint(w, "event: heartbeat\ndata: {}\n\n"); err != nil {
					return
				}
				f.Flush()
			case <-r.Context().Done():
				return
			case event, ok := <-ch:
				if !ok {
					return
				}
				data, err := json.Marshal(event)
				if err != nil {
					return
				}
				if event.Seq != 0 {
					if _, err = fmt.Fprintf(w, "id: %d\n", event.Seq); err != nil {
						return
					}
				}
				if _, err = fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
					return
				}
				f.Flush()
			}
		}
	})
	mux.HandleFunc("GET /v1/box/channel", func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r.Context(), c)
		if !box(c) {
			writeError(w, forbidden())
			return
		}
		ch, err := a.service.BoxChannel(r.Context(), c.Principal, r.URL.Query().Get("binary"))
		if err != nil {
			writeError(w, err)
			return
		}
		// A box's channel resumes from the engine's durable state on the box's next connection.
		_ = streamBoxMessages(w, r, ch)
	})
	if user(c) && a.files != nil {
		files := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c := requestCaller(r.Context(), c)
			scope := contract.ScopeFiles
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				scope = contract.ScopeRead
			case http.MethodPost:
				scope = contract.ScopeOperate
			}
			if !hasScope(c, scope) {
				writeError(w, forbidden())
				return
			}
			a.files(c).ServeHTTP(w, r)
		})
		mux.Handle("/v1/files", files)
		mux.Handle("/v1/files/", files)
	}
	if a.shared != nil {
		shared := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			caller := requestCaller(r.Context(), c)
			if !owner(caller) || !hasScope(caller, contract.ScopeRead) {
				writeError(w, forbidden())
				return
			}
			a.shared(caller).ServeHTTP(w, r)
		})
		mux.Handle("GET /v1/rooms/{room}/shared/tree", shared)
		mux.Handle("GET /v1/rooms/{room}/shared/file", shared)
	}
	if box(c) && a.browser != nil {
		browserHandler := a.browser(c)
		mux.Handle("GET /v1/browser/sync", browserHandler)
		mux.Handle("POST /v1/browser/sync", browserHandler)
	}
	if box(c) && a.git != nil {
		mux.Handle("/git/", a.git(c))
	}
	if box(c) && a.model != nil {
		mux.HandleFunc("/model/", func(w http.ResponseWriter, r *http.Request) {
			if !allows(r.Context(), tools.LegacyHarnessAccess, c) {
				writeError(w, forbidden())
				return
			}
			a.model(c).ServeHTTP(w, r)
		})
	}
	if box(c) {
		for _, path := range []string{"/github/", contract.GitHubAgyPath, contract.GitHubReadPath} {
			mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) { a.githubTools(c, w, r, path == contract.GitHubReadPath) })
		}
		exit := agyexit.Handler((&net.Dialer{}).DialContext)
		mux.HandleFunc(contract.AgyExitPath, func(w http.ResponseWriter, r *http.Request) {
			if harness, err := c.boxHarness(r.Context(), c.Box); err != nil || harness != contract.HarnessAgy {
				w.Header().Set("X-Dyna-Exit", "this box does not serve agy, so it has no agy exit")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			// Once the Antigravity cutover began a legacy agy box opens no new exit; one already open runs to its end.
			if begun, err := a.service.AgyCutoverBegun(r.Context()); err != nil || begun {
				w.Header().Set("X-Dyna-Exit", "Antigravity moved out of boxes, so no new agy exit opens")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			exit.ServeHTTP(w, r)
		})
	}
	// Never on the web listener, which Connect carries off the host.
	if owner(c) && !c.Web && a.localModel != nil {
		mux.Handle("/model/", a.localModel)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, &contract.Error{Code: contract.ErrNotFound, Message: "route not found"})
	})
	return mux
}

func hasScope(c Caller, scope contract.Scope) bool {
	return !c.Web || slices.Contains(c.Scopes, scope)
}

func owner(c Caller) bool { return c.Principal.Kind == contract.PrincipalOwner }
func box(c Caller) bool {
	return c.Principal.Kind == contract.PrincipalSession && c.Box != "" && c.Principal.Session != ""
}
func user(c Caller) bool { return owner(c) || box(c) }

// allows checks a method's access rule from the registry table.
func allows(ctx context.Context, access tools.Access, c Caller) bool {
	switch access {
	case tools.OwnerAccess:
		return owner(c)
	case tools.UserAccess:
		return user(c)
	case tools.BoxAccess:
		return box(c)
	case tools.LegacyHarnessAccess:
		if !box(c) {
			return false
		}
		harness, err := c.boxHarness(ctx, c.Box)
		return err == nil && (harness == contract.HarnessPig || harness == contract.HarnessAgy)
	case tools.OwnerLocalAccess:
		return owner(c) && !c.Web
	}
	return false
}

// pinRoom holds a session to its own room: an omitted room or its own room name becomes the caller's, and any other is refused.
func pinRoom(room *contract.RoomID, c Caller) *contract.Error {
	if *room == "" || (c.RoomName != "" && *room == contract.RoomID(c.RoomName)) {
		*room = c.Room
	}
	if *room != c.Room {
		return contract.ForeignRoom(*room, c.Room)
	}
	return nil
}

// roomOf finds the room a request acts in, or nil. A refresh, a track and a subscription scoped to a session or the
// machine name their target another way, so an omitted room stays omitted: filling it would turn an empty refresh
// into one of the whole room, and the engine refuses a track or a machine subscription that names a room. With no room,
// a session subscription's session names are looked up in the caller's own room.
func roomOf(req any) *contract.RoomID {
	switch r := req.(type) {
	case *contract.SessionRefreshRequest, *contract.PrTrackRequest, *contract.IssueTrackRequest:
		return nil
	case *contract.SubscriptionAddRequest:
		if r.Scope != contract.ScopeRoom {
			return nil
		}
	}
	field := reflect.ValueOf(req).Elem().FieldByName("Room")
	if !field.IsValid() {
		return nil
	}
	room, _ := field.Addr().Interface().(*contract.RoomID)
	return room
}

// call registers one method route. The registry's method table is the one
// authorization source; op.submit and device.scopes name no scope because
// their handlers check it themselves, by operation kind or for any owner device.
func call[Req, Resp any](mux *http.ServeMux, m contract.Method, c Caller, fn func(context.Context, contract.Principal, Req) (Resp, *contract.Error)) {
	rule, ok := tools.MethodRule(m)
	if !ok {
		panic("no method table entry for " + string(m))
	}
	mux.HandleFunc("POST /v1/"+string(m), func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r.Context(), c)
		if rule.Access == tools.OwnerAccess && !owner(c) {
			writeError(w, &contract.Error{Code: contract.ErrForbidden, Message: string(m) + " is the owner's. The room's root can run it with the owner CLI on the engine host (skill dyna-admin); ask your parent."})
			return
		}
		if !allows(r.Context(), rule.Access, c) || rule.Scope != "" && !hasScope(c, rule.Scope) {
			writeError(w, forbidden())
			return
		}
		var limit int64 = 4 << 20
		switch m {
		case contract.MethodWorkflowStepEnd:
			// A failed worker's raw text is capped at 1 MiB before JSON can expand it to 6 MiB with escapes.
			limit = 8 << 20
		case contract.MethodComputeAnswer:
			// The files a prompt shows come to 52 MiB at most, which base64 makes 70.
			limit = 80 << 20
		}
		req, problem := decodeBody[Req](w, r, limit)
		if problem != nil {
			writeError(w, problem)
			return
		}
		if room := roomOf(req); room != nil && box(c) {
			if m == contract.MethodPost && *room != "" {
				// Post alone authorizes its narrow cross-room exception in the service and store.
			} else if problem := pinRoom(room, c); problem != nil {
				writeError(w, problem)
				return
			}
		}
		result, err := fn(r.Context(), c.Principal, *req)
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if m == contract.MethodConnectStatus || m == contract.MethodWorkflow2Script {
			w.Header().Set("Cache-Control", "no-store")
		}
		_ = json.NewEncoder(w).Encode(result)
	})
}

// decodeBody reads a request body as exactly one JSON value of Req: an unknown field, a null or anything after the value is refused.
func decodeBody[Req any](w http.ResponseWriter, r *http.Request, limit int64) (*Req, *contract.Error) {
	var req *Req
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, badBody(err)
	}
	if req == nil {
		return nil, invalid()
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, invalid()
	}
	return req, nil
}

// streamBoxMessages writes each message as one NDJSON line, flushed, until the channel closes, which returns nil, or the reader
// goes, by a disconnect, a reset or a failed write, which returns why.
func streamBoxMessages(w http.ResponseWriter, r *http.Request, ch <-chan contract.BoxMessage) error {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher := http.NewResponseController(w)
	if err := flusher.Flush(); err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	for {
		select {
		case <-r.Context().Done():
			return r.Context().Err()
		case message, ok := <-ch:
			if !ok {
				return nil
			}
			err := enc.Encode(message)
			if err == nil {
				err = flusher.Flush()
			}
			if err != nil {
				return err
			}
		}
	}
}

// badBody refuses a request body. The decode error, if any, names an unknown field the way the dyna tool does, so a
// client sees which field to drop; any other decode error stays a bare refusal.
func badBody(decode error) *contract.Error {
	if field, unknown := strings.CutPrefix(decode.Error(), "json: unknown field "); unknown {
		return &contract.Error{Code: contract.ErrInvalid, Message: "unknown field " + field}
	}
	return invalid()
}
func invalid() *contract.Error {
	return &contract.Error{Code: contract.ErrInvalid, Message: "invalid request"}
}
func forbidden() *contract.Error {
	return &contract.Error{Code: contract.ErrForbidden, Message: "forbidden"}
}
func writeError(w http.ResponseWriter, err *contract.Error) {
	status := http.StatusInternalServerError
	switch err.Code {
	case contract.ErrInvalid, contract.ErrCrossRoomAttachment, contract.ErrCommandTooLong:
		status = http.StatusBadRequest
	case contract.ErrForbidden, contract.ErrNoGrant:
		status = http.StatusForbidden
	case contract.ErrNotFound:
		status = http.StatusNotFound
	case contract.ErrConflict, contract.ErrRoomLimited, contract.ErrProfileExists, contract.ErrStale, contract.ErrVisualSuperseded, contract.ErrMoveBusy, contract.ErrHasChildren, contract.ErrParentClosing, contract.ErrSessionClosing, contract.ErrPortTaken, contract.ErrPortPrivileged:
		status = http.StatusConflict
	case contract.ErrTooLarge:
		status = http.StatusRequestEntityTooLarge
	case contract.ErrRateLimited:
		status = http.StatusTooManyRequests
		w.Header().Set("Retry-After", "60")
	case contract.ErrUnavailable, contract.ErrReconnectUnavailable:
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(err)
}

// feedHandler serves a feed service's per-service Unix socket. The socket listener fixes the service ID, room
// and name, so no token is needed and a service cannot spoof another service or room.
func (a *API) feedHandler(id contract.ServiceID, room contract.RoomID, name contract.ServiceName) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var req contract.FeedMessageRequest
		const bodyLimit = 128 << 10
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, bodyLimit))
		if err := dec.Decode(&req); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				writeError(w, &contract.Error{Code: contract.ErrTooLarge, Message: "request body too large"})
				return
			}
			writeError(w, invalid())
			return
		}
		var extra json.RawMessage
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			writeError(w, invalid())
			return
		}
		resp, problem := a.service.ServiceFeedMessage(r.Context(), id, room, name, req)
		if problem != nil {
			writeError(w, problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("GET /v1/outbox", func(w http.ResponseWriter, r *http.Request) {
		wait := 25 * time.Second
		if raw := r.URL.Query().Get("wait"); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil || d < 0 {
				writeError(w, &contract.Error{Code: contract.ErrInvalid, Message: "wait must be a non-negative duration"})
				return
			}
			wait = d
		}
		limit := 20
		if raw := r.URL.Query().Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 {
				writeError(w, &contract.Error{Code: contract.ErrInvalid, Message: "limit must be a positive integer"})
				return
			}
			limit = n
		}
		resp, problem := a.service.ServiceFeedOutbox(r.Context(), id, wait, limit)
		if problem != nil {
			if r.Context().Err() != nil {
				return
			}
			writeError(w, problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("POST /v1/outbox/{id}", func(w http.ResponseWriter, r *http.Request) {
		msgID := r.PathValue("id")
		if problem := a.service.ServiceFeedAck(r.Context(), id, msgID); problem != nil {
			writeError(w, problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})
	return mux
}
