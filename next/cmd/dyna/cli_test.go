package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

func (f *fakeClient) RoomSetLimits(_ context.Context, q contract.RoomSetLimitsRequest) (contract.RoomSetLimitsResponse, error) {
	f.limits = q
	return contract.RoomSetLimitsResponse{}, nil
}
func (f *fakeClient) RoomPause(context.Context, contract.RoomPauseRequest) (contract.RoomPauseResponse, error) {
	return contract.RoomPauseResponse{}, nil
}
func (f *fakeClient) SessionStop(context.Context, contract.SessionStopRequest) (contract.SessionStopResponse, error) {
	return contract.SessionStopResponse{}, nil
}

func (f *fakeClient) SessionList(context.Context, contract.SessionListRequest) (contract.SessionListResponse, error) {
	return contract.SessionListResponse{}, nil
}
func (f *fakeClient) SessionMove(context.Context, contract.SessionMoveRequest) (contract.SessionMoveResponse, error) {
	return contract.SessionMoveResponse{}, nil
}
func (f *fakeClient) OpWithdraw(context.Context, contract.OpWithdrawRequest) (contract.OpWithdrawResponse, error) {
	return contract.OpWithdrawResponse{}, nil
}

func (f *fakeClient) ContextSnapshot(context.Context, contract.ContextSnapshotRequest) (contract.ContextSnapshotResponse, error) {
	return contract.ContextSnapshotResponse{}, nil
}

func (f *fakeClient) GoalSet(_ context.Context, q contract.GoalSetRequest) (contract.GoalSetResponse, error) {
	f.goalSet = q
	return contract.GoalSetResponse{Goal: "g1"}, nil
}
func (f *fakeClient) GoalList(context.Context, contract.GoalListRequest) (contract.GoalListResponse, error) {
	return contract.GoalListResponse{}, nil
}
func (f *fakeClient) GoalItem(context.Context, contract.GoalItemRequest) (contract.GoalItemResponse, error) {
	return contract.GoalItemResponse{}, nil
}
func (f *fakeClient) GoalDone(_ context.Context, q contract.GoalDoneRequest) (contract.GoalDoneResponse, error) {
	f.goalDone = q
	return contract.GoalDoneResponse{}, nil
}
func (f *fakeClient) GoalJournal(context.Context, contract.GoalJournalRequest) (contract.GoalJournalResponse, error) {
	return contract.GoalJournalResponse{}, nil
}

type fakeClient struct {
	goalSet        contract.GoalSetRequest
	goalDone       contract.GoalDoneRequest
	host           contract.HostAddRequest
	hostLimit      *contract.HostSetLimitsRequest
	agySeed        *contract.HostAgySeedRequest
	agyUse         *contract.AgyUseRequest
	agyResumed     []contract.AgyResumedRoom
	agyInspect     contract.AgyInspectResponse
	agyStopHeld    *contract.AgyStopHeldRequest
	agyImport      *contract.AgyImportRequest
	hostSet        *contract.HostSetRequest
	profiles       []contract.ProfileEntry
	profileSet     *contract.ProfileSetRequest
	profileRm      *contract.ProfileRemoveRequest
	roomSet        *contract.RoomSetRequest
	hostNoSwap     bool
	room           contract.RoomCreateRequest
	limits         contract.RoomSetLimitsRequest
	repoAdd        contract.RoomRepoAddRequest
	repoRemove     contract.RoomRepoRemoveRequest
	repoCI         contract.RepoCISetRequest
	repoList       contract.RoomReposRequest
	start          contract.SessionStartRequest
	composeList    contract.ComposeListRequest
	close          contract.SessionCloseRequest
	closed         contract.SessionCloseResponse
	setProfile     contract.SessionSetProfileRequest
	setSize        contract.SessionSetSizeRequest
	setBranch      contract.SessionSetBranchRequest
	clear          contract.SessionClearRequest
	replaceBox     contract.SessionReplaceBoxRequest
	restart        contract.SessionRestartRequest
	refresh        contract.SessionRefreshRequest
	refreshed      contract.SessionRefreshResponse
	post           contract.PostRequest
	events         []contract.Event
	after          int64
	opList         contract.OpListRequest
	opDecide       contract.OpDecideRequest
	ops            []contract.Operation
	submit         contract.OpSubmitRequest
	submitResp     contract.OpSubmitResponse
	uploads        []string
	hostexecResp   contract.HostexecRunResponse
	hostexecReq    contract.HostexecRunRequest
	devicePair     contract.DevicePairRequest
	devices        []contract.Device
	deviceRevoke   contract.DeviceRevokeRequest
	deviceScopes   contract.DeviceSetScopesRequest
	deviceHost     contract.DeviceSetHostRequest
	prList         contract.PrListRequest
	prStatus       contract.PrStatusRequest
	prStatusResult *contract.PrSummary
	prTrack        contract.PrTrackRequest
	prUntrack      contract.PrUntrackRequest
	issueList      contract.IssueListRequest
	issueStatus    contract.IssueStatusRequest
	issueTrack     contract.IssueTrackRequest
	issueUntrack   contract.IssueUntrackRequest
	hosts          []contract.HostSummary
	hostRoomRules  []contract.RoomHostRule

	roomDelete    contract.RoomDeleteRequest
	roomDeleteErr error

	hostRemove    contract.HostRemoveRequest
	poolAdd       contract.PoolAddRequest
	poolRemove    contract.PoolRemoveRequest
	serviceSet    contract.ServiceSetRequest
	serviceSecret contract.ServiceSecretSetRequest
	serviceAction string
	roomHosts     contract.RoomHostsRequest
}

func (f *fakeClient) DevicePair(_ context.Context, q contract.DevicePairRequest) (contract.DevicePairResponse, error) {
	f.devicePair = q
	return contract.DevicePairResponse{Code: "ABCDEFGHJK", ExpiresAt: time.Date(2026, 10, 31, 8, 0, 0, 0, time.UTC)}, nil
}
func (f *fakeClient) DeviceList(context.Context, contract.DeviceListRequest) (contract.DeviceListResponse, error) {
	return contract.DeviceListResponse{Devices: f.devices}, nil
}
func (f *fakeClient) DeviceRevoke(_ context.Context, q contract.DeviceRevokeRequest) (contract.DeviceRevokeResponse, error) {
	f.deviceRevoke = q
	return contract.DeviceRevokeResponse{}, nil
}
func (f *fakeClient) PrList(_ context.Context, q contract.PrListRequest) (contract.PrListResponse, error) {
	f.prList = q
	return contract.PrListResponse{PRs: []contract.PrSummary{{Repo: "owner/repo", Number: 7, Stack: 50, Position: 1, StackSize: 2, State: contract.PrOpen, CI: contract.PrCIFailure, URL: "https://github.com/owner/repo/pull/7"}}}, nil
}
func (f *fakeClient) PrStatus(_ context.Context, q contract.PrStatusRequest) (contract.PrStatusResponse, error) {
	f.prStatus = q
	if f.prStatusResult != nil {
		return contract.PrStatusResponse{PR: *f.prStatusResult}, nil
	}
	return contract.PrStatusResponse{PR: contract.PrSummary{Repo: q.Repo, Number: q.Number, Stack: 50, Position: 2, StackSize: 2, State: contract.PrMerged}}, nil
}
func (f *fakeClient) PrTrack(_ context.Context, q contract.PrTrackRequest) (contract.PrTrackResponse, error) {
	f.prTrack = q
	return contract.PrTrackResponse{PR: contract.PrSummary{Repo: q.Repo, Number: q.Number}}, nil
}
func (f *fakeClient) PrUntrack(_ context.Context, q contract.PrUntrackRequest) (contract.PrUntrackResponse, error) {
	f.prUntrack = q
	return contract.PrUntrackResponse{}, nil
}
func (f *fakeClient) IssueList(_ context.Context, q contract.IssueListRequest) (contract.IssueListResponse, error) {
	f.issueList = q
	return contract.IssueListResponse{Issues: []contract.IssueSummary{{Repo: "owner/repo", Number: 7, State: contract.IssueOpen, Labels: []string{"bug"}, URL: "https://github.com/owner/repo/issues/7"}}}, nil
}
func (f *fakeClient) IssueStatus(_ context.Context, q contract.IssueStatusRequest) (contract.IssueStatusResponse, error) {
	f.issueStatus = q
	return contract.IssueStatusResponse{Issue: contract.IssueSummary{Repo: q.Repo, Number: q.Number, State: contract.IssueClosed}}, nil
}
func (f *fakeClient) IssueTrack(_ context.Context, q contract.IssueTrackRequest) (contract.IssueTrackResponse, error) {
	f.issueTrack = q
	return contract.IssueTrackResponse{Issue: contract.IssueSummary{Repo: q.Repo, Number: q.Number}}, nil
}
func (f *fakeClient) IssueUntrack(_ context.Context, q contract.IssueUntrackRequest) (contract.IssueUntrackResponse, error) {
	f.issueUntrack = q
	return contract.IssueUntrackResponse{}, nil
}
func (f *fakeClient) DeviceSetHost(_ context.Context, q contract.DeviceSetHostRequest) (contract.DeviceSetHostResponse, error) {
	f.deviceHost = q
	return contract.DeviceSetHostResponse{}, nil
}
func (f *fakeClient) DeviceSetScopes(_ context.Context, q contract.DeviceSetScopesRequest) (contract.DeviceSetScopesResponse, error) {
	f.deviceScopes = q
	return contract.DeviceSetScopesResponse{}, nil
}

func (f *fakeClient) HostexecRun(_ context.Context, q contract.HostexecRunRequest) (contract.HostexecRunResponse, error) {
	f.hostexecReq = q
	return f.hostexecResp, nil
}
func (f *fakeClient) HostexecStop(context.Context, contract.HostexecStopRequest) (contract.HostexecStopResponse, error) {
	return contract.HostexecStopResponse{}, nil
}
func (f *fakeClient) File(context.Context, string, io.Writer) error { return nil }
func (f *fakeClient) Upload(_ context.Context, _ contract.RoomID, path string) (contract.Attachment, error) {
	f.uploads = append(f.uploads, path)
	return contract.Attachment{Name: path}, nil
}
func (f *fakeClient) HostRemove(_ context.Context, q contract.HostRemoveRequest) (contract.HostRemoveResponse, error) {
	f.hostRemove = q
	return contract.HostRemoveResponse{}, nil
}
func (f *fakeClient) PoolAdd(_ context.Context, q contract.PoolAddRequest) (contract.PoolAddResponse, error) {
	f.poolAdd = q
	return contract.PoolAddResponse{}, nil
}
func (f *fakeClient) PoolList(context.Context, contract.PoolListRequest) (contract.PoolListResponse, error) {
	return contract.PoolListResponse{Pools: []contract.Pool{{Name: "boats", Max: 6, PerSession: true, Nodes: 2}}}, nil
}
func (f *fakeClient) PoolRemove(_ context.Context, q contract.PoolRemoveRequest) (contract.PoolRemoveResponse, error) {
	f.poolRemove = q
	return contract.PoolRemoveResponse{}, nil
}
func (f *fakeClient) RoomHosts(_ context.Context, q contract.RoomHostsRequest) (contract.RoomHostsResponse, error) {
	f.roomHosts = q
	return contract.RoomHostsResponse{}, nil
}
func (f *fakeClient) HostList(context.Context, contract.HostListRequest) (contract.HostListResponse, error) {
	return contract.HostListResponse{Hosts: f.hosts, RoomRules: f.hostRoomRules}, nil
}
func (f *fakeClient) HostAdd(_ context.Context, q contract.HostAddRequest) (contract.HostAddResponse, error) {
	f.host = q
	return contract.HostAddResponse{NoSwap: f.hostNoSwap}, nil
}
func (f *fakeClient) AgyStopHeld(_ context.Context, q contract.AgyStopHeldRequest) (contract.AgyStopHeldResponse, error) {
	f.agyStopHeld = &q
	return contract.AgyStopHeldResponse{Account: "agy_A", Generation: 17, Stopped: q.Confirm}, nil
}
func (f *fakeClient) AgyInspect(context.Context, contract.AgyInspectRequest) (contract.AgyInspectResponse, error) {
	return f.agyInspect, nil
}
func (f *fakeClient) AgyUse(_ context.Context, q contract.AgyUseRequest) (contract.AgyUseResponse, error) {
	f.agyUse = &q
	return contract.AgyUseResponse{Hosts: []contract.AgyUseHost{{Host: "hermeslab", Result: "ok"}}, Resumed: f.agyResumed}, nil
}
func (f *fakeClient) AgyImport(_ context.Context, q contract.AgyImportRequest) (contract.AgyImportResponse, error) {
	f.agyImport = &q
	return contract.AgyImportResponse{Account: "agy_x"}, nil
}
func (f *fakeClient) HostAgySeed(_ context.Context, q contract.HostAgySeedRequest) (contract.HostAgySeedResponse, error) {
	f.agySeed = &q
	return contract.HostAgySeedResponse{}, nil
}
func (f *fakeClient) HostSetLimits(_ context.Context, q contract.HostSetLimitsRequest) (contract.HostSetLimitsResponse, error) {
	f.hostLimit = &q
	return contract.HostSetLimitsResponse{}, nil
}
func (f *fakeClient) HostSet(_ context.Context, q contract.HostSetRequest) (contract.HostSetResponse, error) {
	f.hostSet = &q
	return contract.HostSetResponse{}, nil
}
func (f *fakeClient) RoomSet(_ context.Context, q contract.RoomSetRequest) (contract.RoomSetResponse, error) {
	f.roomSet = &q
	return contract.RoomSetResponse{}, nil
}
func (f *fakeClient) RoomCreate(_ context.Context, q contract.RoomCreateRequest) (contract.RoomCreateResponse, error) {
	f.room = q
	return contract.RoomCreateResponse{Room: "room_1"}, nil
}
func (f *fakeClient) RoomDelete(_ context.Context, q contract.RoomDeleteRequest) (contract.RoomDeleteResponse, error) {
	f.roomDelete = q
	return contract.RoomDeleteResponse{}, f.roomDeleteErr
}
func (f *fakeClient) RepoCISet(_ context.Context, q contract.RepoCISetRequest) (contract.RepoCISetResponse, error) {
	f.repoCI = q
	return contract.RepoCISetResponse{}, nil
}
func (f *fakeClient) RoomRepoAdd(_ context.Context, q contract.RoomRepoAddRequest) (contract.RoomRepoAddResponse, error) {
	f.repoAdd = q
	return contract.RoomRepoAddResponse{}, nil
}
func (f *fakeClient) RoomRepoRemove(_ context.Context, q contract.RoomRepoRemoveRequest) (contract.RoomRepoRemoveResponse, error) {
	f.repoRemove = q
	return contract.RoomRepoRemoveResponse{}, nil
}
func (f *fakeClient) RoomRepos(_ context.Context, q contract.RoomReposRequest) (contract.RoomReposResponse, error) {
	f.repoList = q
	return contract.RoomReposResponse{Repos: []contract.RoomRepo{{Repo: "owner/a", Default: true}, {Repo: "owner/b", StepBranchExpiry: true}}}, nil
}
func (f *fakeClient) ComposeList(_ context.Context, q contract.ComposeListRequest) (contract.ComposeListResponse, error) {
	f.composeList = q
	return contract.ComposeListResponse{Files: []contract.ComposeFile{{Name: "default", Level: contract.ComposeRepo}, {Name: "broken", Level: contract.ComposeRoom, Problem: "privileged is not allowed"}}}, nil
}
func (f *fakeClient) SessionStart(_ context.Context, q contract.SessionStartRequest) (contract.SessionStartResponse, error) {
	f.start = q
	return contract.SessionStartResponse{Session: "ses_1"}, nil
}
func (f *fakeClient) SessionSetBranch(_ context.Context, q contract.SessionSetBranchRequest) (contract.SessionSetBranchResponse, error) {
	f.setBranch = q
	return contract.SessionSetBranchResponse{}, nil
}
func (f *fakeClient) SessionClear(_ context.Context, q contract.SessionClearRequest) (contract.SessionClearResponse, error) {
	f.clear = q
	return contract.SessionClearResponse{}, nil
}
func (f *fakeClient) SessionSetProfile(_ context.Context, q contract.SessionSetProfileRequest) (contract.SessionSetProfileResponse, error) {
	f.setProfile = q
	return contract.SessionSetProfileResponse{}, nil
}
func (f *fakeClient) SessionSetSize(_ context.Context, q contract.SessionSetSizeRequest) (contract.SessionSetSizeResponse, error) {
	f.setSize = q
	return contract.SessionSetSizeResponse{}, nil
}
func (f *fakeClient) SessionClose(_ context.Context, q contract.SessionCloseRequest) (contract.SessionCloseResponse, error) {
	f.close = q
	return f.closed, nil
}
func (f *fakeClient) SessionResponsibilities(context.Context, contract.SessionResponsibilitiesRequest) (contract.SessionResponsibilitiesResponse, error) {
	return contract.SessionResponsibilitiesResponse{}, nil
}
func (f *fakeClient) SessionReplaceBox(_ context.Context, q contract.SessionReplaceBoxRequest) (contract.SessionReplaceBoxResponse, error) {
	f.replaceBox = q
	return contract.SessionReplaceBoxResponse{Box: "new_box"}, nil
}
func (f *fakeClient) SessionRestart(_ context.Context, q contract.SessionRestartRequest) (contract.SessionRestartResponse, error) {
	f.restart = q
	return contract.SessionRestartResponse{}, nil
}
func (f *fakeClient) SessionRefresh(_ context.Context, q contract.SessionRefreshRequest) (contract.SessionRefreshResponse, error) {
	f.refresh = q
	return f.refreshed, nil
}
func (f *fakeClient) Post(_ context.Context, q contract.PostRequest) (contract.PostResponse, error) {
	f.post = q
	return contract.PostResponse{Event: "ev_1"}, nil
}
func (f *fakeClient) EventsList(_ context.Context, q contract.EventsListRequest) (contract.EventsListResponse, error) {
	f.after = q.AfterSeq
	return contract.EventsListResponse{Events: f.events}, nil
}
func (f *fakeClient) Events(_ context.Context, _ contract.RoomID, after int64, emit func(contract.Event) error) error {
	f.after = after
	return emit(contract.Event{Seq: 3, Body: contract.PostCreated{Text: "third"}})
}
func (f *fakeClient) OpList(_ context.Context, q contract.OpListRequest) (contract.OpListResponse, error) {
	f.opList = q
	return contract.OpListResponse{Operations: f.ops}, nil
}
func (f *fakeClient) OpDecide(_ context.Context, q contract.OpDecideRequest) (contract.OpDecideResponse, error) {
	f.opDecide = q
	return contract.OpDecideResponse{}, nil
}
func (f *fakeClient) OpSubmit(_ context.Context, q contract.OpSubmitRequest) (contract.OpSubmitResponse, error) {
	f.submit = q
	return f.submitResp, nil
}
func runCLI(t *testing.T, f *fakeClient, args ...string) string {
	t.Helper()
	out, err := execCLI(f, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func execCLI(f *fakeClient, args ...string) (string, error) {
	root := &cobra.Command{Use: "dyna", SilenceUsage: true, SilenceErrors: true}
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	addCLI(root, func() client { return f })
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}
func TestAgyInspect(t *testing.T) {
	f := &fakeClient{}
	for _, args := range [][]string{{}, {"host"}, {"--confirm"}} {
		if _, err := execCLI(f, append([]string{"agy", "inspect"}, args...)...); err == nil {
			t.Fatalf("accepted empty batch or unexpected args %v", args)
		}
	}
	f.agyInspect.Hosts = []contract.AgyInspectHost{{Host: "engine", Registration: 4, ElapsedMS: 33, Inert: new(0)}}
	if got := runCLI(t, f, "agy", "inspect"); !strings.Contains(got, "engine (registration 4, 33 ms): workspaces with inert legacy state: 0") || !strings.Contains(got, "not checked") {
		t.Fatal(got)
	}
	f.agyInspect.Hosts = append(f.agyInspect.Hosts, contract.AgyInspectHost{Host: "shell", Registration: 7, ExecOnly: true})
	if got, err := execCLI(f, "agy", "inspect"); err == nil || !strings.Contains(got, "shell (registration 7, 0 ms): host commands only; Dyna compute/sign-in denied; physical inventory UNVERIFIED") || strings.Count(got, "workspaces with inert") != 1 || strings.Contains(got, "not observed:") {
		t.Fatal(got, err)
	}
	f.agyInspect.Hosts = append(f.agyInspect.Hosts, contract.AgyInspectHost{Host: "node", Registration: 5, Failure: "volume"})
	if got, err := execCLI(f, "agy", "inspect"); err == nil || !strings.Contains(got, "engine") || !strings.Contains(got, "node (registration 5, 0 ms): not observed: volume") {
		t.Fatal(got, err)
	}
}

func TestHostHelpUsesBaseChecksWithoutExclusivePrerequisites(t *testing.T) {
	for _, sub := range []string{"add", "set"} {
		t.Run(sub, func(t *testing.T) {
			out := runCLI(t, &fakeClient{}, "host", sub, "--help")
			if !strings.Contains(out, "base host checks") || strings.Contains(out, "just SSH and bash") || strings.Contains(out, "SSH and bash check alone") {
				t.Fatalf("host help misstates exec-only checks: %s", out)
			}
			if sub == "set" && (strings.Contains(out, "--owner-only-admin") || !strings.Contains(out, "cannot enable agents or CI on an exec-only host")) {
				t.Fatalf("host set help misstates exec-only restrictions: %s", out)
			}
		})
	}
}

func TestHostAddMapsFlags(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "host", "add", "h", "--ssh", "u@h", "--owner-only-admin")
	if f.host.Name != "h" || f.host.SSH != "u@h" || !f.host.OwnerOnlyAdmin {
		t.Fatalf("%+v", f.host)
	}
	if f.host.CI != nil {
		t.Fatalf("--ci left out must leave the choice to the engine: %v", *f.host.CI)
	}
	runCLI(t, f, "host", "add", "h", "--ssh", "u@h", "--ci", "off")
	if f.host.CI == nil || *f.host.CI {
		t.Fatalf("--ci off: %v", f.host.CI)
	}
}
func TestPoolCommandsMapFlags(t *testing.T) {
	f := &fakeClient{}
	script := filepath.Join(t.TempDir(), "pool.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	runCLI(t, f, "pool", "add", "boats", "--script", script, "--per-session", "--max", "6")
	if f.poolAdd.Name != "boats" || f.poolAdd.Script != "#!/bin/sh\n" || !f.poolAdd.PerSession || f.poolAdd.Max != 6 || f.poolAdd.Idle != 30*60*1000 {
		t.Fatalf("%+v", f.poolAdd)
	}
	if _, err := execCLI(&fakeClient{}, "pool", "add", "boats", "--script", script); err == nil {
		t.Fatal("--max is required")
	}
	if out := runCLI(t, f, "pool", "list"); !strings.Contains(out, "boats\t2 of 6 nodes\tper session") {
		t.Fatal(out)
	}
	runCLI(t, f, "pool", "remove", "boats")
	if f.poolRemove.Name != "boats" {
		t.Fatalf("%+v", f.poolRemove)
	}
	runCLI(t, f, "room", "hosts", "horizon", "--only", "boats,hermeslab")
	if f.roomHosts.Room != "horizon" || !slices.Equal(f.roomHosts.Only, []string{"boats", "hermeslab"}) {
		t.Fatalf("%+v", f.roomHosts)
	}
	runCLI(t, f, "room", "hosts", "horizon", "--clear")
	if f.roomHosts.Room != "horizon" || len(f.roomHosts.Only) != 0 || !f.roomHosts.Clear {
		t.Fatalf("%+v", f.roomHosts)
	}
	for _, args := range [][]string{{"room", "hosts", "horizon"}, {"room", "hosts", "horizon", "--clear", "--only", "boats"}} {
		if _, err := execCLI(&fakeClient{}, args...); err == nil {
			t.Fatalf("%v", args)
		}
	}
	runCLI(t, f, "host", "remove", "node")
	if f.hostRemove.Host != "node" {
		t.Fatalf("%+v", f.hostRemove)
	}
}

func TestHostLimitMapsFlags(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "host", "limit", "h", "--room", "room_a", "--room", "room_b")
	if f.hostLimit == nil || f.hostLimit.Host != "h" || !slices.Equal(f.hostLimit.Rooms, []contract.RoomID{"room_a", "room_b"}) {
		t.Fatalf("%+v", f.hostLimit)
	}
	runCLI(t, f, "host", "limit", "h", "--all")
	if len(f.hostLimit.Rooms) != 0 {
		t.Fatalf("%+v", f.hostLimit)
	}
}
func TestHostLimitAsksForAnExplicitChoice(t *testing.T) {
	for _, args := range [][]string{{"host", "limit", "h"}, {"host", "limit", "h", "--all", "--room", "room_a"}} {
		f := &fakeClient{}
		if _, err := execCLI(f, args...); err == nil || f.hostLimit != nil {
			t.Fatalf("%v: err=%v sent=%+v", args, err, f.hostLimit)
		}
	}
}
func TestHostAddWarnsWithoutSwap(t *testing.T) {
	out := runCLI(t, &fakeClient{hostNoSwap: true}, "host", "add", "h", "--ssh", "u@h", "--owner-only-admin")
	if !strings.Contains(out, "host has no swap") {
		t.Fatalf("warning: %q", out)
	}
}
func TestRoomCreateMapsName(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "room", "create", "work", "--root-profile", "p")
	if f.room.Name != "work" || f.room.RootProfile != "p" {
		t.Fatalf("%+v", f.room)
	}
}
func TestRoomDeleteNeedsDiscard(t *testing.T) {
	f := &fakeClient{}
	if _, err := execCLI(f, "room", "delete", "r"); err == nil || !strings.Contains(err.Error(), "--discard") || f.roomDelete.Room != "" {
		t.Fatalf("err=%v request=%+v", err, f.roomDelete)
	}
	runCLI(t, f, "room", "delete", "r", "--discard")
	if f.roomDelete.Room != "r" || !f.roomDelete.Discard {
		t.Fatalf("%+v", f.roomDelete)
	}
	f.roomDeleteErr = errors.New("room_limited: this is the only open room of account acct, host h; change those limits first")
	if _, err := execCLI(f, "room", "delete", "r", "--discard"); err == nil || !strings.Contains(err.Error(), "account acct, host h") {
		t.Fatalf("refusal: %v", err)
	}
}
func TestRoomRepos(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "room", "repo", "add", "r", "owner/a", "--default")
	if f.repoAdd.Room != "r" || f.repoAdd.Repo != "owner/a" || !f.repoAdd.Default || f.repoAdd.PREvents != nil || f.repoAdd.StepBranchExpiry != nil {
		t.Fatalf("%+v", f.repoAdd)
	}
	for _, mode := range []string{"on", "off"} {
		runCLI(t, f, "room", "repo", "add", "r", "owner/a", "--pr-events", mode)
		if f.repoAdd.PREvents == nil || *f.repoAdd.PREvents != (mode == "on") {
			t.Fatalf("--pr-events %s: %+v", mode, f.repoAdd)
		}
	}
	for _, mode := range []string{"on", "off"} {
		runCLI(t, f, "room", "repo", "add", "r", "owner/a", "--step-branch-expiry", mode)
		if f.repoAdd.StepBranchExpiry == nil || *f.repoAdd.StepBranchExpiry != (mode == "on") {
			t.Fatalf("--step-branch-expiry %s: %+v", mode, f.repoAdd)
		}
	}
	if _, err := execCLI(f, "room", "repo", "add", "r", "owner/a", "--pr-events", "yes"); err == nil || !strings.Contains(err.Error(), "on or off") {
		t.Fatalf("invalid PR events flag: %v", err)
	}
	runCLI(t, f, "room", "repo", "remove", "r", "owner/b")
	if f.repoRemove.Room != "r" || f.repoRemove.Repo != "owner/b" {
		t.Fatalf("%+v", f.repoRemove)
	}
	out := runCLI(t, f, "room", "repo", "list", "r")
	if f.repoList.Room != "r" || out != "owner/a (default)\nowner/b (step branch expiry on)\n" {
		t.Fatalf("%+v: %q", f.repoList, out)
	}
}
func TestGoalCommandsMapFlags(t *testing.T) {
	f := &fakeClient{}
	if out := runCLI(t, f, "goal", "set", "--room", "r", "--session", "s", "--text", "ship", "--done-when", "merged", "--client-id", "retry"); strings.TrimSpace(out) != "g1" {
		t.Fatalf("output %q", out)
	}
	if want := (contract.GoalSetRequest{ClientID: "retry", Room: "r", Session: "s", Text: "ship", DoneWhen: "merged"}); f.goalSet != want {
		t.Fatalf("request %+v", f.goalSet)
	}
	runCLI(t, f, "goal", "done", "g1", "moot", "--drop")
	if want := (contract.GoalDoneRequest{Goal: "g1", Summary: "moot", Drop: true}); f.goalDone != want {
		t.Fatalf("request %+v", f.goalDone)
	}
}

func TestSessionStartMapsFlags(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "session", "start", "--room", "r", "--name", "n", "--profile", "p", "--goal", "g", "--brief", "b", "--repo", "owner/name", "--parent", "s", "--size", "large")
	if f.start.Size != "large" || f.start.Room != "r" || f.start.Name != "n" || f.start.Profile != "p" || f.start.Goal != "g" || f.start.Brief != "b" || f.start.Repo != "owner/name" || f.start.Parent != "s" {
		t.Fatalf("%+v", f.start)
	}
}
func TestSessionStartPassesAComposeName(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "session", "start", "--room", "r", "--name", "n", "--profile", "p", "--compose", "ci")
	if f.start.Compose != "ci" {
		t.Fatalf("%+v", f.start)
	}
}
func TestSessionComposeListShowsLevelsAndProblems(t *testing.T) {
	f := &fakeClient{}
	out := runCLI(t, f, "session", "compose-list", "--room", "r", "--repo", "owner/name")
	if f.composeList.Room != "r" || f.composeList.Repo != "owner/name" || out != "default (repo)\nbroken (room): privileged is not allowed\n" {
		t.Fatalf("%+v: %q", f.composeList, out)
	}
}
func TestSessionSetProfileMapsArgs(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "session", "set-profile", "ses_1", "gpt")
	if f.setProfile.Session != "ses_1" || f.setProfile.Profile != "gpt" {
		t.Fatalf("%+v", f.setProfile)
	}
}
func TestSessionSetSizeMapsArgs(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "session", "set-size", "ses_1", "agent")
	if f.setSize.Session != "ses_1" || f.setSize.Size != contract.BoxSizeAgent {
		t.Fatalf("%+v", f.setSize)
	}
}
func TestSessionSetBranchMapsArgs(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "session", "set-branch", "ses_1", "portizon-wasm")
	if f.setBranch.Session != "ses_1" || f.setBranch.Branch != "portizon-wasm" {
		t.Fatalf("%+v", f.setBranch)
	}
}
func TestSessionClearMapsID(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "session", "clear", "ses_1")
	if f.clear.Session != "ses_1" {
		t.Fatalf("%+v", f.clear)
	}
	if _, err := execCLI(f, "session", "clear"); err == nil {
		t.Fatal("clear accepted a missing session")
	}
}
func TestSessionReplaceBox(t *testing.T) {
	f := &fakeClient{}
	for _, args := range [][]string{{"s", "--host", "other"}, {"s", "--box", "old"}, {"--box", "old", "--host", "other"}} {
		if _, err := execCLI(f, append([]string{"session", "replace-box"}, args...)...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if out := runCLI(t, f, "session", "replace-box", "s", "--box", "old", "--host", "other"); out != "new_box\n" || f.replaceBox != (contract.SessionReplaceBoxRequest{Session: "s", Box: "old", Host: "other"}) {
		t.Fatalf("request %+v, output %q", f.replaceBox, out)
	}
}

func TestSessionRestartMapsID(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "session", "restart", "s")
	if f.restart.Session != "s" {
		t.Fatalf("%+v", f.restart)
	}
	runCLI(t, f, "session", "restart", "s", "--host", "other")
	if f.restart.Host != "other" {
		t.Fatalf("%+v", f.restart)
	}
	if _, err := execCLI(f, "session", "restart"); err == nil {
		t.Fatal("restart accepted a missing session")
	}
	help := runCLI(t, f, "session", "restart", "--help")
	if !strings.Contains(help, "old volume and unpushed work are lost") || !strings.Contains(help, "box stays failed and the error names the host") || !strings.Contains(help, "run restart again once that host answers") || !strings.Contains(help, "Deletion may already be partial") || !strings.Contains(help, "every known current or prior host") {
		t.Fatalf("restart help does not explain data loss, cleanup failure and partial deletion: %q", help)
	}
}
func TestSessionRefreshMapsSessionOrRoom(t *testing.T) {
	f := &fakeClient{refreshed: contract.SessionRefreshResponse{Marked: []contract.SessionID{"s", "t"}}}
	if out := runCLI(t, f, "session", "refresh", "s"); out != "s\nt\n" {
		t.Fatalf("%q", out)
	}
	if f.refresh.Session != "s" || f.refresh.Room != "" {
		t.Fatalf("%+v", f.refresh)
	}
	f = &fakeClient{}
	if out := runCLI(t, f, "session", "refresh", "--room", "r"); !strings.Contains(out, "No running box") {
		t.Fatalf("%q", out)
	}
	if f.refresh.Room != "r" || f.refresh.Session != "" {
		t.Fatalf("%+v", f.refresh)
	}
	for _, args := range [][]string{{"session", "refresh"}, {"session", "refresh", "s", "--room", "r"}, {"session", "refresh", "s", "t"}} {
		if _, err := execCLI(f, args...); err == nil {
			t.Fatalf("%v: accepted", args)
		}
	}
	if help := runCLI(t, f, "session", "refresh", "--help"); !strings.Contains(help, "keeps its volume, unlike session restart, which discards it") {
		t.Fatalf("refresh help does not tell it from restart: %q", help)
	}
}
func TestSessionCloseSaysWhatItHandedOver(t *testing.T) {
	f := &fakeClient{closed: contract.SessionCloseResponse{To: "ses_lead", Handed: []contract.Responsibility{{Kind: contract.ResponsibilityGoal, ID: "g1"}, {Kind: contract.ResponsibilityPR, ID: "o/r#7"}}}}
	if out := runCLI(t, f, "session", "close", "s"); !strings.Contains(out, "Handed to ses_lead: goal g1, PR o/r#7") {
		t.Fatalf("%q", out)
	}
}

func TestSessionCloseMapsID(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "session", "close", "s")
	if f.close.Session != "s" {
		t.Fatalf("%+v", f.close)
	}
}
func TestPostMapsFlags(t *testing.T) {
	t.Setenv(contract.ToolCallIDEnv, "call-1")
	f := &fakeClient{}
	runCLI(t, f, "post", "hello", "--room", "r", "--mention", "bob")
	if f.post.Room != "r" || f.post.Text != "hello" || f.post.ToolCallID != "call-1" || len(f.post.Mentions) != 1 || f.post.Mentions[0] != "bob" {
		t.Fatalf("%+v", f.post)
	}
}
func TestPostAttachments(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "post", "hello", "--attach", "one.png", "--attach", "two.txt")
	if len(f.post.Attachments) != 2 || f.post.Attachments[0].Name != "one.png" || f.post.Attachments[1].Name != "two.txt" {
		t.Fatalf("attachments: %+v", f.post.Attachments)
	}
	args := []string{"post", "hello"}
	for i := 0; i < 17; i++ {
		args = append(args, "--attach", "file")
	}
	f.uploads = nil
	if _, err := execCLI(f, args...); err == nil || len(f.uploads) != 0 {
		t.Fatalf("too many attachments: err=%v uploads=%v", err, f.uploads)
	}
}
func TestHostexecPending(t *testing.T) {
	f := &fakeClient{hostexecResp: contract.HostexecRunResponse{Operation: contract.Operation{ID: "op_1", State: contract.OpPending}}}
	out := runCLI(t, f, "bash", "--host", "h", "true")
	if !strings.Contains(out, "waits for approval") || !strings.Contains(out, "op_1") || !strings.Contains(out, "op.ran") {
		t.Fatalf("pending output: %q", out)
	}
	if len(f.hostexecReq.ClientID) != 32 {
		t.Fatalf("a run has no client ID to stop it by: %+v", f.hostexecReq)
	}
}
func TestRoomLogFollowsInOrder(t *testing.T) {
	f := &fakeClient{events: []contract.Event{{Seq: 1, Body: contract.PostCreated{Text: "first"}}, {Seq: 2, Body: contract.PostCreated{Text: "second"}}}}
	out := runCLI(t, f, "room", "log", "r", "--follow")
	if f.after != 2 || !(strings.Index(out, "first") < strings.Index(out, "second") && strings.Index(out, "second") < strings.Index(out, "third")) {
		t.Fatalf("after=%d output=%s", f.after, out)
	}
}
func TestOpListPrintsOperationsAsJSON(t *testing.T) {
	f := &fakeClient{ops: []contract.Operation{{ID: "op_1", Room: "r", State: contract.OpState("pending")}}}
	out := runCLI(t, f, "op", "list", "r")
	var got []struct {
		ID    contract.OpID    `json:"id"`
		State contract.OpState `json:"state"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("output is not JSON: %v: %s", err, out)
	}
	if f.opList.Room != "r" || len(got) != 1 || got[0].ID != "op_1" || got[0].State != "pending" {
		t.Fatalf("%+v: %s", f.opList, out)
	}
}
func TestOpApproveMapsID(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "op", "approve", "op_1")
	if f.opDecide.ID != "op_1" || !f.opDecide.Approve {
		t.Fatalf("%+v", f.opDecide)
	}
}
func TestOpDenyMapsReason(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "op", "deny", "op_1", "--reason", "too broad")
	if f.opDecide.ID != "op_1" || f.opDecide.Approve || f.opDecide.Reason != "too broad" {
		t.Fatalf("%+v", f.opDecide)
	}
}
func TestPrOpenMapsFlagsAndBody(t *testing.T) {
	body := filepath.Join(t.TempDir(), "body.md")
	if err := os.WriteFile(body, []byte("## Summary\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &fakeClient{submitResp: contract.OpSubmitResponse{Operation: contract.Operation{Result: &contract.OpResult{Output: "https://example.test/pr/1"}}}}
	out := runCLI(t, f, "pr", "open", "--title", "Add thing", "--body-file", body, "--base", "dev", "--draft", "--repo", "owner/secondary")
	args, ok := f.submit.Operation.Args.(contract.PrOpenArgs)
	if !ok || f.submit.Operation.Kind != "pr.open" || args.Title != "Add thing" || args.Body != "## Summary\n" || args.Base != "dev" || !args.Draft || args.Repo != "owner/secondary" {
		t.Fatalf("%+v", f.submit)
	}
	if out != "https://example.test/pr/1\n" {
		t.Fatalf("output=%q", out)
	}
}
func TestPrOpenDefaultsBaseToMain(t *testing.T) {
	f := &fakeClient{submitResp: contract.OpSubmitResponse{Operation: contract.Operation{Result: &contract.OpResult{}}}}
	runCLI(t, f, "pr", "open", "--title", "t")
	args, ok := f.submit.Operation.Args.(contract.PrOpenArgs)
	if !ok || args.Base != "main" || args.Draft || args.Body != "" {
		t.Fatalf("%+v", f.submit)
	}
}
func TestPrOpenReportsFailedResult(t *testing.T) {
	f := &fakeClient{submitResp: contract.OpSubmitResponse{Operation: contract.Operation{ID: "op_1", State: contract.OpFailed, Result: &contract.OpResult{ExitCode: 1, Error: "gh: not logged in"}}}}
	_, err := execCLI(f, "pr", "open", "--title", "t")
	if err == nil || !strings.Contains(err.Error(), "gh: not logged in") {
		t.Fatalf("err=%v", err)
	}
}
func TestPrOpenReportsMissingResult(t *testing.T) {
	f := &fakeClient{submitResp: contract.OpSubmitResponse{Operation: contract.Operation{ID: "op_1", State: contract.OpPending}}}
	_, err := execCLI(f, "pr", "open", "--title", "t")
	if err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("err=%v", err)
	}
}

func TestDevicePairMapsRepeatableScopes(t *testing.T) {
	f := &fakeClient{}
	out := runCLI(t, f, "device", "pair", "--scope", "read", "--scope", "files")
	if len(f.devicePair.Scopes) != 2 || f.devicePair.Scopes[0] != contract.ScopeRead || f.devicePair.Scopes[1] != contract.ScopeFiles {
		t.Fatalf("%+v", f.devicePair)
	}
	if out != "ABCDEFGHJK expires 2026-10-31T08:00:00Z\n" {
		t.Fatalf("output=%q", out)
	}
}
func TestDeviceListPrintsDevices(t *testing.T) {
	f := &fakeClient{devices: []contract.Device{{
		ID: "dev_1", Name: "phone", Scopes: []contract.Scope{contract.ScopeRead, contract.ScopeOperate},
		LastSeenAt: time.Date(2026, 10, 31, 7, 0, 0, 0, time.UTC), ExpiresAt: time.Date(2026, 11, 30, 7, 0, 0, 0, time.UTC),
	}}}
	out := runCLI(t, f, "device", "list")
	if out != "dev_1\tphone\tread,operate\t2026-10-31T07:00:00Z\t2026-11-30T07:00:00Z\n" {
		t.Fatalf("output=%q", out)
	}
}
func TestHostListPrintsDiskState(t *testing.T) {
	f := &fakeClient{hosts: []contract.HostSummary{{Name: contract.ControlPlane, DiskBytes: 100 << 30, DiskUsed: 40 << 30, DiskFree: 60 << 30}, {Name: "worker", DiskBytes: 100 << 30, DiskUsed: 90 << 30, DiskFree: 10 << 30, DiskLow: true, Agents: true, CI: true, CIScale: 3, Runners: 2, EngineHost: true}}}
	out := runCLI(t, f, "host", "list")
	if out != "control-plane\t60 GiB\t100 GiB\tok\tengine machine: host exec and room folders only; same machine as worker\nworker\t10 GiB\t100 GiB\tlow\tagents on\tci on (scale 3, 2 runners now)\tengine host\n" {
		t.Fatalf("output=%q", out)
	}
}
func TestHostListPrintsEachGPU(t *testing.T) {
	f := &fakeClient{hosts: []contract.HostSummary{{Name: "gpu", GPUs: []contract.GPU{
		{Index: 0, Name: "RTX 3090", MemBytes: 24 << 30, FreeBytes: 10 << 30},
		{Index: 1, Name: "GTX 1050 Ti", MemBytes: 4 << 30},
	}}}}
	out := runCLI(t, f, "host", "list")
	for _, want := range []string{"GPU 0 RTX 3090: 24 GiB memory, 10 GiB free", "GPU 1 GTX 1050 Ti: 4.0 GiB memory, 0 B free"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output %q missing %q", out, want)
		}
	}
}
func TestHostListPrintsRoomRules(t *testing.T) {
	f := &fakeClient{
		hosts: []contract.HostSummary{{Name: "ovh-rise5", Agents: true}},
		hostRoomRules: []contract.RoomHostRule{
			{Room: "room_1", Name: "dyna", Only: []string{"ovh-rise5", "desktop"}},
		},
	}
	out := runCLI(t, f, "host", "list")
	if !strings.Contains(out, "room dyna (room_1)\tonly ovh-rise5,desktop\n") {
		t.Fatalf("output=%q", out)
	}
}
func TestDeviceRevokeMapsID(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "device", "revoke", "dev_1")
	if f.deviceRevoke.ID != "dev_1" {
		t.Fatalf("%+v", f.deviceRevoke)
	}
}
func TestDeviceSetScopesRequiresScope(t *testing.T) {
	f := &fakeClient{}
	if _, err := execCLI(f, "device", "set-scopes", "dev_1"); err == nil {
		t.Fatal("set-scopes accepted a missing --scope")
	}
	runCLI(t, f, "device", "set-scopes", "dev_1", "--scope", "read", "--scope", "computers")
	if f.deviceScopes.ID != "dev_1" || len(f.deviceScopes.Scopes) != 2 || f.deviceScopes.Scopes[1] != contract.ScopeComputers {
		t.Fatalf("%+v", f.deviceScopes)
	}
}

func TestHostexecGrantSubmitsOperation(t *testing.T) {
	f := &fakeClient{submitResp: contract.OpSubmitResponse{Operation: contract.Operation{ID: "op_1"}}}
	out := runCLI(t, f, "hostexec", "grant", "--host", "hermeslab", "--reason", "Inspect logs")
	args, ok := f.submit.Operation.Args.(contract.HostexecGrantArgs)
	if !ok || out != "op_1\n" || len(args.Hosts) != 1 || args.Hosts[0] != "hermeslab" || args.Reason != "Inspect logs" || args.To.Kind != "" {
		t.Fatalf("%+v: %q", f.submit, out)
	}
	if _, err := json.Marshal(f.submit); err != nil {
		t.Fatal(err)
	}

	runCLI(t, f, "hostexec", "grant", "--host", "h", "--reason", "x", "--room", "room_1", "--to", "ses_1")
	args = f.submit.Operation.Args.(contract.HostexecGrantArgs)
	if args.To.Session != "ses_1" || args.Room != "room_1" || f.submit.Operation.Room != "room_1" {
		t.Fatalf("%+v", f.submit)
	}
}

func TestRoomLimitCommand(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "room", "limit", "room_1", "--cpus", "2", "--mem", "8GiB")
	if f.limits != (contract.RoomSetLimitsRequest{Room: "room_1", CPUs: 2, MemBytes: 8 << 30}) {
		t.Fatal(f.limits)
	}
}

func TestRepoCICommand(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "room", "repo", "ci", "a/b", "--on", "--max", "4")
	if !reflect.DeepEqual(f.repoCI, contract.RepoCISetRequest{Repo: "a/b", On: true, Max: 4}) {
		t.Fatalf("%+v", f.repoCI)
	}
	runCLI(t, f, "room", "repo", "ci", "a/b", "--off")
	if !reflect.DeepEqual(f.repoCI, contract.RepoCISetRequest{Repo: "a/b"}) {
		t.Fatalf("%+v", f.repoCI)
	}
	runCLI(t, f, "room", "repo", "ci", "a/b", "--on", "--hosts", "ci,pool")
	if !reflect.DeepEqual(f.repoCI.Hosts, []string{"ci", "pool"}) {
		t.Fatal(f.repoCI)
	}
	runCLI(t, f, "room", "repo", "ci", "a/b", "--on", "--hosts", "")
	if f.repoCI.Hosts == nil || len(f.repoCI.Hosts) != 0 {
		t.Fatal(f.repoCI)
	}
	for _, args := range [][]string{{"a/b"}, {"a/b", "--on", "--off"}, {"a/b", "--off", "--max", "2"}} {
		f := &fakeClient{}
		if _, err := execCLI(f, append([]string{"room", "repo", "ci"}, args...)...); err == nil || f.repoCI.Repo != "" {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestIssueTrackingCommands(t *testing.T) {
	f := &fakeClient{}
	out := runCLI(t, f, "issue", "list", "--all", "--room", "room_a")
	if !f.issueList.All || f.issueList.Room != "room_a" || !strings.Contains(out, "owner/repo#7") || !strings.Contains(out, "labels=bug") {
		t.Fatalf("list %+v printed %q", f.issueList, out)
	}
	runCLI(t, f, "issue", "status", "12", "--repo", "owner/repo")
	if f.issueStatus.Repo != "owner/repo" || f.issueStatus.Number != 12 {
		t.Fatalf("status %+v", f.issueStatus)
	}
	runCLI(t, f, "issue", "track", "12", "--repo", "upstream/repo", "--session", "ses_a")
	if f.issueTrack.Repo != "upstream/repo" || f.issueTrack.Number != 12 || f.issueTrack.Session != "ses_a" {
		t.Fatalf("track %+v", f.issueTrack)
	}
	runCLI(t, f, "issue", "track", "12", "--repo", "upstream/repo", "--room", "room_a")
	if f.issueTrack.Room != "room_a" {
		t.Fatalf("track %+v", f.issueTrack)
	}
	runCLI(t, f, "issue", "untrack", "12", "--repo", "upstream/repo")
	if f.issueUntrack.Repo != "upstream/repo" || f.issueUntrack.Number != 12 {
		t.Fatalf("untrack %+v", f.issueUntrack)
	}
	if _, err := execCLI(f, "issue", "track", "twelve"); err == nil {
		t.Fatal("a number that is not one was accepted")
	}
}

func TestPrTrackingCommands(t *testing.T) {
	f := &fakeClient{}
	out := runCLI(t, f, "pr", "list", "--all", "--room", "room_a", "--repo", "owner/repo")
	if !f.prList.All || f.prList.Room != "room_a" || f.prList.Repo != "owner/repo" || !strings.Contains(out, "owner/repo#7") || !strings.Contains(out, "ci=failure") {
		t.Fatalf("list %+v printed %q", f.prList, out)
	}
	runCLI(t, f, "pr", "status", "12", "--repo", "owner/repo")
	if f.prStatus.Repo != "owner/repo" || f.prStatus.Number != 12 {
		t.Fatalf("status %+v", f.prStatus)
	}
	runCLI(t, f, "pr", "track", "12", "--repo", "upstream/repo", "--session", "ses_a")
	if f.prTrack.Repo != "upstream/repo" || f.prTrack.Number != 12 || f.prTrack.Session != "ses_a" {
		t.Fatalf("track %+v", f.prTrack)
	}
	runCLI(t, f, "pr", "untrack", "12", "--repo", "upstream/repo")
	if f.prUntrack.Repo != "upstream/repo" || f.prUntrack.Number != 12 {
		t.Fatalf("untrack %+v", f.prUntrack)
	}
	if _, err := execCLI(f, "pr", "track", "twelve"); err == nil {
		t.Fatal("a number that is not one was accepted")
	}
}

func TestWorkflowRunSendsTheFileItNames(t *testing.T) {
	dir, err := os.MkdirTemp("", "dyna-cli-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var got contract.Workflow2RunRequest
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/workflow.run" || json.NewDecoder(r.Body).Decode(&got) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(contract.Workflow2RunResponse{Run: "wf_1", Version: 2})
	})}
	go server.Serve(listener)
	defer server.Close()
	script := filepath.Join(dir, "sweep.js")
	if err := os.WriteFile(script, []byte("export const meta = {}"), 0600); err != nil {
		t.Fatal(err)
	}
	command := workflowCommand(func() *socketClient { return newClient(socket) })
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetArgs([]string{"run", script, "--args", `{"n":1}`, "--continue", "wf_0"})
	if err := command.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got.Script != "export const meta = {}" || got.Args != `{"n":1}` || got.Continue != "wf_0" || !strings.Contains(out.String(), "wf_1") {
		t.Fatalf("sent %+v, printed %s", got, out.String())
	}
}

func TestDeviceSetHostMapsFlag(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "device", "set", "dev_1", "--host", "omarchy")
	if f.deviceHost.ID != "dev_1" || f.deviceHost.Host != "omarchy" {
		t.Fatalf("%+v", f.deviceHost)
	}
	if _, err := execCLI(f, "device", "set", "dev_1"); err == nil {
		t.Fatal("device set accepted a missing --host")
	}
}

func TestSessionStartPassesGPUGiB(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "session", "start", "--room", "r", "--name", "n", "--profile", "p", "--gpu", "8")
	if f.start.GPU != 8 {
		t.Fatalf("%+v", f.start)
	}
}

func (f *fakeClient) ServiceSet(_ context.Context, q contract.ServiceSetRequest) (contract.ServiceSetResponse, error) {
	f.serviceSet = q
	return contract.ServiceSetResponse{}, nil
}
func (f *fakeClient) ServiceList(context.Context, contract.ServiceListRequest) (contract.ServiceListResponse, error) {
	return contract.ServiceListResponse{}, nil
}
func (f *fakeClient) ServiceShow(context.Context, contract.ServiceRef) (contract.ServiceShowResponse, error) {
	return contract.ServiceShowResponse{}, nil
}
func (f *fakeClient) ServiceLogs(context.Context, contract.ServiceLogsRequest) (contract.ServiceLogsResponse, error) {
	return contract.ServiceLogsResponse{}, nil
}
func (f *fakeClient) ServiceRestart(_ context.Context, q contract.ServiceRef) (contract.ServiceActionResponse, error) {
	f.serviceAction = "restart " + string(q.Name)
	return contract.ServiceActionResponse{}, nil
}
func (f *fakeClient) ServiceStop(context.Context, contract.ServiceRef) (contract.ServiceActionResponse, error) {
	return contract.ServiceActionResponse{}, nil
}
func (f *fakeClient) ServiceStart(context.Context, contract.ServiceRef) (contract.ServiceActionResponse, error) {
	return contract.ServiceActionResponse{}, nil
}
func (f *fakeClient) ServiceUpdate(context.Context, contract.ServiceRef) (contract.ServiceActionResponse, error) {
	return contract.ServiceActionResponse{}, nil
}
func (f *fakeClient) ServiceRollback(context.Context, contract.ServiceRef) (contract.ServiceActionResponse, error) {
	return contract.ServiceActionResponse{}, nil
}
func (f *fakeClient) ServiceRemove(context.Context, contract.ServiceRef) (contract.ServiceActionResponse, error) {
	return contract.ServiceActionResponse{}, nil
}
func (f *fakeClient) ServiceSecretSet(_ context.Context, q contract.ServiceSecretSetRequest) (contract.ServiceSecretSetResponse, error) {
	f.serviceSecret = q
	return contract.ServiceSecretSetResponse{}, nil
}
func (f *fakeClient) ServiceSend(_ context.Context, q contract.ServiceSendRequest) (contract.ServiceSendResponse, error) {
	return contract.ServiceSendResponse{ID: "out_1"}, nil
}

func TestPrStackListStatusRendering(t *testing.T) {
	for _, args := range [][]string{{"pr", "list"}, {"pr", "status", "12", "--repo", "owner/repo"}} {
		out := runCLI(t, &fakeClient{}, args...)
		position := "1/2"
		if args[1] == "status" {
			position = "2/2"
		}
		if !strings.Contains(out, "stack #50 "+position) {
			t.Fatalf("missing stack: %q", out)
		}
	}
}

func TestPrStackCommand(t *testing.T) {
	f := &fakeClient{submitResp: contract.OpSubmitResponse{Operation: contract.Operation{State: contract.OpDone, Result: &contract.OpResult{Output: "stack #50 created"}}}}
	out := runCLI(t, f, "pr", "stack", "1", "2")
	args, ok := f.submit.Operation.Args.(contract.PrStackArgs)
	if !ok || f.submit.Operation.Kind != "pr.stack" || fmt.Sprint(args.PRs) != "[1 2]" || !strings.Contains(out, "stack #50") {
		t.Fatalf("%+v %q", f.submit, out)
	}
	for _, args := range [][]string{{"pr", "stack", "1"}, {"pr", "stack", "one", "2"}} {
		if _, err := execCLI(&fakeClient{}, args...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestPrStatusCancelledNames(t *testing.T) {
	f := &fakeClient{prStatusResult: &contract.PrSummary{Repo: "o/r", Number: 1807, CI: contract.PrCICancelled, CancelledChecks: []string{"verify", "pool-watch"}}}
	out := runCLI(t, f, "pr", "status", "1807", "--repo", "o/r")
	if !strings.Contains(out, "CI cancelled: verify, pool-watch") || strings.Contains(out, "ci=success") {
		t.Fatal(out)
	}
}

func (f *fakeClient) OwnerTimezone(_ context.Context, q contract.OwnerTimezoneRequest) (contract.OwnerTimezoneResponse, error) {
	if q.Zone != nil {
		return contract.OwnerTimezoneResponse{Zone: *q.Zone}, nil
	}
	return contract.OwnerTimezoneResponse{}, nil
}

func (f *fakeClient) OwnerAccountRoom(_ context.Context, q contract.OwnerAccountRoomRequest) (contract.OwnerAccountRoomResponse, error) {
	if q.Room != nil {
		return contract.OwnerAccountRoomResponse{Room: *q.Room}, nil
	}
	return contract.OwnerAccountRoomResponse{}, nil
}

func TestOwnerAccountRoomCLI(t *testing.T) {
	f := &fakeClient{}
	if got := runCLI(t, f, "owner", "account-room", "room_1"); !strings.Contains(got, `"room":"room_1"`) {
		t.Fatal(got)
	}
}

func TestOwnerTimezoneCLI(t *testing.T) {
	f := &fakeClient{}
	if got := runCLI(t, f, "owner", "timezone", "America/Chicago"); !strings.Contains(got, "America/Chicago") {
		t.Fatal(got)
	}
}

func (f *fakeClient) BrowserCreate(_ context.Context, q contract.BrowserCreateRequest) (contract.BrowserCreateResponse, error) {
	return contract.BrowserCreateResponse{Name: q.Name}, nil
}

func (f *fakeClient) BrowserList(_ context.Context, _ contract.BrowserListRequest) (contract.BrowserListResponse, error) {
	return contract.BrowserListResponse{Browsers: []contract.BrowserSummary{{Name: "personal", Rooms: []string{"ops"}, Cookies: 12, Version: 2}}}, nil
}

func (f *fakeClient) BrowserRemove(_ context.Context, _ contract.BrowserRemoveRequest) (contract.BrowserRemoveResponse, error) {
	return contract.BrowserRemoveResponse{}, nil
}

func TestBrowserCLI(t *testing.T) {
	f := &fakeClient{}
	if got := runCLI(t, f, "browser", "create", "personal"); !strings.Contains(got, "personal") {
		t.Fatal(got)
	}
	if got := runCLI(t, f, "browser", "list"); !strings.Contains(got, "personal") || !strings.Contains(got, `"cookies":12`) {
		t.Fatal(got)
	}
	runCLI(t, f, "browser", "remove", "personal")
	runCLI(t, f, "room", "browser", "room_1", "personal")
	if f.roomSet == nil || f.roomSet.Browser == nil || *f.roomSet.Browser != "personal" {
		t.Fatalf("room browser set: %+v", f.roomSet)
	}
	runCLI(t, f, "room", "browser", "room_1", "none")
	if f.roomSet == nil || f.roomSet.Browser == nil || *f.roomSet.Browser != "" {
		t.Fatalf("room browser clear: %+v", f.roomSet)
	}
}

func TestServiceSendCLI(t *testing.T) {
	f := &fakeClient{}
	got := runCLI(t, f, "service", "send", "--room", "room_1", "agent-chat", "#general", "hello world")
	if strings.TrimSpace(got) != "out_1" {
		t.Fatalf("service send output = %q, want out_1", got)
	}
}

func TestAgySeedMapsHost(t *testing.T) {
	f := &fakeClient{}
	runCLI(t, f, "agy", "seed", "node")
	if f.agySeed == nil || f.agySeed.Host != "node" {
		t.Fatalf("%+v", f.agySeed)
	}
}

func TestAgyUseAndImportCLI(t *testing.T) {
	f := &fakeClient{}
	if got := runCLI(t, f, "agy", "use", "second"); strings.TrimSpace(got) != "hermeslab: ok" || f.agyUse == nil || f.agyUse.Account != "second" {
		t.Fatalf("use: %q %+v", got, f.agyUse)
	}
	f.agyResumed = []contract.AgyResumedRoom{{Room: "horizon", Count: 7}, {Room: "fl-rea", Count: 1}, {Room: "itasca", Count: 1}}
	if got := runCLI(t, f, "agy", "use", "second"); strings.TrimSpace(got) != "hermeslab: ok\nResumed 9 waiting neon sessions: horizon 7, fl-rea 1, itasca 1" {
		t.Fatalf("use with resumed sessions: %q", got)
	}
	if got := runCLI(t, f, "agy", "import", "First", "--file", "first.oauth-token.bak"); strings.TrimSpace(got) != "agy_x" || f.agyImport == nil || f.agyImport.Label != "First" || f.agyImport.File != "first.oauth-token.bak" {
		t.Fatalf("import: %q %+v", got, f.agyImport)
	}
	// --active is sent as given: it is the owner's word, and the engine does not check it.
	runCLI(t, f, "agy", "import", "Second", "--file", "second", "--active")
	if f.agyImport.File != "second" || !f.agyImport.Active {
		t.Fatalf("import --active: %+v", f.agyImport)
	}
	// --file is required: an import of main's own sign-in no longer exists, and nothing is sent.
	f.agyImport = nil
	if _, err := execCLI(f, "agy", "import", "Main"); err == nil || !strings.Contains(err.Error(), "file") || f.agyImport != nil {
		t.Fatalf("import with no file: %v %+v", err, f.agyImport)
	}
}

func TestAgyStopHeldCLI(t *testing.T) {
	f := &fakeClient{}
	if got := runCLI(t, f, "agy", "stop-held", "--help"); !strings.Contains(got, "owner socket") || !strings.Contains(got, "boot receipt") || !strings.Contains(got, "Podman user") {
		t.Fatal(got)
	}
	for _, args := range [][]string{{"agy_A", "17"}, {"--confirm"}, {"--confirm", "agy_A"}, {"--confirm", "agy_A", "0"}, {"--confirm", "agy_A", "9223372036854775808"}, {"--confirm", "agy_A", "17", "extra"}, {"--when-idle"}} {
		if _, err := execCLI(f, append([]string{"agy", "stop-held"}, args...)...); err == nil || f.agyStopHeld != nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if got := runCLI(t, f, "agy", "stop-held"); !strings.Contains(got, "dyna agy stop-held --confirm agy_A 17") || f.agyStopHeld == nil || *f.agyStopHeld != (contract.AgyStopHeldRequest{}) {
		t.Fatal(got, f.agyStopHeld)
	}
	if got := runCLI(t, f, "agy", "stop-held", "--confirm", "agy_A", "17"); !strings.Contains(got, "Antigravity stays held") || *f.agyStopHeld != (contract.AgyStopHeldRequest{Confirm: true, Account: "agy_A", Generation: 17}) {
		t.Fatal(got, f.agyStopHeld)
	}
}
