// dyna-webdev runs a local, fake-model engine for web development.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"hash/crc32"
	pngenc "image/png"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/agent"
	"github.com/resident-labs/dyna/box/computer"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/approve"
	"github.com/resident-labs/dyna/engine/lifecycle"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/websearch"
	"github.com/resident-labs/dyna/harness/fakeharness"
	"github.com/resident-labs/dyna/web"
)

// host is the dev engine's one host, named as an owner's build machine might be, since the page shows it.
const host = "build-server"

var (
	fixtureSession contract.SessionID
	fixtureChild   contract.SessionID
	fixtureRoom    contract.RoomID
)

type devService struct {
	*engine.Service
	*websearch.Search
	empty   bool
	renames *devRenames
} // api.Service needs HostAdd and HostAgySeed; engine/runtime adds the real one.

// devRenames keeps this run's new labels and lifted pauses over devAccounts' invented ones.
type devRenames struct {
	mu      sync.Mutex
	labels  map[contract.AccountID]string
	resumed map[contract.AccountID]bool
}

func (devService) HostAdd(context.Context, contract.Principal, contract.HostAddRequest) (contract.HostAddResponse, *contract.Error) {
	return contract.HostAddResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "webdev uses only " + host}
}

func (devService) AccountsRefresh(context.Context, contract.Principal, contract.AccountsRefreshRequest) (contract.AccountsRefreshResponse, *contract.Error) {
	return contract.AccountsRefreshResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "owner socket only"}
}

func (devService) AgyUse(context.Context, contract.Principal, contract.AgyUseRequest) (contract.AgyUseResponse, *contract.Error) {
	return contract.AgyUseResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "webdev switches no account"}
}
func (devService) AgyImport(context.Context, contract.Principal, contract.AgyImportRequest) (contract.AgyImportResponse, *contract.Error) {
	return contract.AgyImportResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "webdev imports no account"}
}
func (devService) VibeImport(context.Context, contract.Principal, contract.VibeImportRequest) (contract.VibeImportResponse, *contract.Error) {
	return contract.VibeImportResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "owner socket only"}
}
func (devService) HostAgySeed(context.Context, contract.Principal, contract.HostAgySeedRequest) (contract.HostAgySeedResponse, *contract.Error) {
	return contract.HostAgySeedResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "webdev seeds no host"}
}

// Connect is read-only in webdev. Its status uses invented values for layout checks.
type devConnect struct{ empty bool }

func (d devConnect) Status(context.Context) (contract.ConnectStatusResponse, error) {
	if d.empty {
		return contract.ConnectStatusResponse{Attempt: contract.ConnectAttempt{State: contract.ConnectAttemptIdle}}, nil
	}
	return contract.ConnectStatusResponse{
		Attempt: contract.ConnectAttempt{State: contract.ConnectAttemptLinked}, Linked: true,
		Relay: "https://connect.example.test", Fingerprint: "SHA256:invented-machine-key",
	}, nil
}

func (devConnect) Start(context.Context, contract.ConnectStartRequest) error {
	return fmt.Errorf("Connect actions are disabled in webdev")
}
func (devConnect) Cancel(context.Context) error {
	return fmt.Errorf("Connect actions are disabled in webdev")
}
func (devConnect) Unlink(context.Context) error {
	return fmt.Errorf("Connect actions are disabled in webdev")
}

// Account actions other than a rename are disabled in the fake-model development engine.
func (d devService) AccountsList(context.Context, contract.Principal, contract.AccountsListRequest) (contract.AccountsListResponse, *contract.Error) {
	accounts := []contract.Account{}
	if !d.empty {
		now := time.Now()
		refused := now.Add(-2 * time.Hour)
		for _, a := range d.accounts(now) {
			account := contract.Account{ID: a.usage.AccountID, Provider: a.provider, Label: a.usage.Label, State: contract.AccountConnected}
			switch {
			case a.usage.Cause == contract.UsageSignInExpired:
				account.State = contract.AccountSignInExpired
				account.RenewalError = &contract.AccountRenewalError{Code: "unauthorized", HTTPStatus: 401, At: &refused}
			case a.usage.AccountID == "single":
				// night.shift's renewal was refused, and its token still serves for two hours.
				end := now.Add(2 * time.Hour)
				account.State, account.SignInBy = contract.AccountSignInNeeded, &end
				account.RenewalError = &contract.AccountRenewalError{Code: "refresh_token_expired", HTTPStatus: 400, At: &refused}
			}
			accounts = append(accounts, account)
		}
		d.renames.mu.Lock()
		agyPersonalResumed := d.renames.resumed["agy-personal"]
		agyWorkResumed := d.renames.resumed["agy-work"]
		agyPersonalLabel := d.renames.labels["agy-personal"]
		agyWorkLabel := d.renames.labels["agy-work"]
		d.renames.mu.Unlock()
		if agyPersonalLabel == "" {
			agyPersonalLabel = "Antigravity Personal"
		}
		if agyWorkLabel == "" {
			agyWorkLabel = "Antigravity Work"
		}
		agyPersonal := contract.Account{ID: "agy-personal", Provider: contract.ProviderAgy, Label: agyPersonalLabel, State: contract.AccountConnected, Active: true}
		if !agyPersonalResumed {
			until := now.Add(100*time.Hour + 54*time.Minute).UTC()
			agyPersonal.LimitedUntil, agyPersonal.PauseReason = &until, "quota_reached"
		}
		agyWork := contract.Account{ID: "agy-work", Provider: contract.ProviderAgy, Label: agyWorkLabel, State: contract.AccountConnected}
		if !agyWorkResumed {
			agyWork.PauseReason = "unavailable"
		}
		accounts = append(accounts, agyPersonal, agyWork)
	}
	return contract.AccountsListResponse{Providers: append(model.AccountProviders(nil), contract.AccountProviderInfo{ID: contract.ProviderAgy, DisplayName: "Antigravity", ConnectMethod: contract.ConnectOAuth, ConnectFlow: contract.ConnectFlowCode}), Accounts: accounts}, nil
}

// An Antigravity sign-in shows its link and waits for a paste that never comes: the page's two steps, with an invented link.
func (devService) AccountsConnect(_ context.Context, _ contract.Principal, req contract.AccountsConnectRequest) (contract.AccountsConnectResponse, *contract.Error) {
	if req.Provider == contract.ProviderAgy {
		return contract.AccountsConnectResponse{Attempt: "dev-agy", Flow: contract.ConnectFlowCode, Link: "https://accounts.google.com/o/oauth2/auth?response_type=code&state=dev&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback", ExpiresAt: time.Now().Add(5 * time.Minute)}, nil
	}
	return contract.AccountsConnectResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable in webdev"}
}
func (devService) AccountsReconnect(context.Context, contract.Principal, contract.AccountsReconnectRequest) (contract.AccountsReconnectResponse, *contract.Error) {
	return contract.AccountsReconnectResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable in webdev"}
}
func (devService) AccountsConnectStatus(_ context.Context, _ contract.Principal, req contract.AccountsConnectStatusRequest) (contract.AccountsConnectStatusResponse, *contract.Error) {
	if req.Attempt == "dev-agy" {
		return contract.AccountsConnectStatusResponse{Status: contract.ConnectPending}, nil
	}
	return contract.AccountsConnectStatusResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable in webdev"}
}
func (devService) AccountsConnectCancel(context.Context, contract.Principal, contract.AccountsConnectCancelRequest) (contract.AccountsConnectCancelResponse, *contract.Error) {
	return contract.AccountsConnectCancelResponse{}, nil
}
func (devService) AccountsConnectCallback(context.Context, contract.Principal, contract.AccountsConnectCallbackRequest) (contract.AccountsConnectCallbackResponse, *contract.Error) {
	return contract.AccountsConnectCallbackResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable in webdev"}
}
func (devService) AccountsSetKey(context.Context, contract.Principal, contract.AccountsSetKeyRequest) (contract.AccountsSetKeyResponse, *contract.Error) {
	return contract.AccountsSetKeyResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable in webdev"}
}
func (devService) AccountsActivate(context.Context, contract.Principal, contract.AccountsActivateRequest) (contract.AccountsActivateResponse, *contract.Error) {
	return contract.AccountsActivateResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable in webdev"}
}
func (devService) AccountsSetLimits(context.Context, contract.Principal, contract.AccountsSetLimitsRequest) (contract.AccountsSetLimitsResponse, *contract.Error) {
	return contract.AccountsSetLimitsResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable in webdev"}
}
func (devService) AccountsRemove(context.Context, contract.Principal, contract.AccountsRemoveRequest) (contract.AccountsRemoveResponse, *contract.Error) {
	return contract.AccountsRemoveResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable in webdev"}
}

func (d devService) AccountsResume(_ context.Context, _ contract.Principal, req contract.AccountsResumeRequest) (contract.AccountsResumeResponse, *contract.Error) {
	if d.empty {
		return contract.AccountsResumeResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "account not found"}
	}
	if req.AccountID == "spare" {
		return contract.AccountsResumeResponse{}, &contract.Error{Code: contract.ErrConflict, Message: "account is signed out; sign in again"}
	}
	d.renames.mu.Lock()
	defer d.renames.mu.Unlock()
	if d.renames.resumed == nil {
		d.renames.resumed = map[contract.AccountID]bool{}
	}
	d.renames.resumed[req.AccountID] = true
	return contract.AccountsResumeResponse{}, nil
}

// AccountsRename checks a label as the engine does, so the page's refusal shows here too.
func (d devService) AccountsRename(_ context.Context, _ contract.Principal, req contract.AccountsRenameRequest) (contract.AccountsRenameResponse, *contract.Error) {
	label, ok := model.CleanAccountLabel(req.Label)
	if !ok {
		return contract.AccountsRenameResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "invalid account label"}
	}
	if d.empty || !slices.ContainsFunc(devAccounts(time.Now()), func(a devAccount) bool { return a.usage.AccountID == req.AccountID }) {
		return contract.AccountsRenameResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "account not found"}
	}
	d.renames.mu.Lock()
	defer d.renames.mu.Unlock()
	d.renames.labels[req.AccountID] = label
	return contract.AccountsRenameResponse{}, nil
}

// accounts is devAccounts with this run's renames.
func (d devService) accounts(now time.Time) []devAccount {
	accounts := devAccounts(now)
	d.renames.mu.Lock()
	defer d.renames.mu.Unlock()
	for i := range accounts {
		if label, ok := d.renames.labels[accounts[i].usage.AccountID]; ok {
			accounts[i].usage.Label = label
		}
		if d.renames.resumed[accounts[i].usage.AccountID] {
			accounts[i].usage.Cause = ""
			for j := range accounts[i].usage.Windows {
				if accounts[i].usage.Windows[j].UsedPercent >= 100 {
					accounts[i].usage.Windows[j].UsedPercent = 0
				}
			}
		}
	}
	return accounts
}

// devAccounts are invented, never a real sign-in. They show each look of Home's Usage and Needs you: a card of several
// windows, one of a single window, spent windows, a long label, a label that says its provider, an expired sign-in, and
// accounts Home leaves out: those that report nothing, rate limited or not. As in the engine, usage names its provider
// as the proxy does.
type devAccount struct {
	provider contract.AccountProvider
	usage    contract.AccountUsage
}

func devAccounts(now time.Time) []devAccount {
	window := func(kind contract.UsageWindowKind, used float64, reset time.Duration) contract.UsageWindow {
		w := contract.UsageWindow{Name: "seven_day", Kind: kind, UsedPercent: used, Seconds: 604800, ResetsAt: now.Add(reset)}
		if kind == contract.UsageWindowFiveHour {
			w.Name, w.Seconds = "five_hour", 18000
		}
		return w
	}
	model := func(name string, used float64) contract.UsageWindow {
		w := window(contract.UsageWindowWeekly, used, 76*time.Hour)
		w.Name, w.Model = name+" Weekly", name
		return w
	}
	account := func(provider contract.AccountProvider, proxy string, id contract.AccountID, label string, cause contract.UsageCause, windows ...contract.UsageWindow) devAccount {
		return devAccount{provider, contract.AccountUsage{AccountID: id, Provider: proxy, Label: label, Cause: cause, Windows: windows}}
	}
	return []devAccount{
		account(contract.ProviderKimi, "kimi", "kimi", "kimi", ""),
		account(contract.ProviderZAI, "openai-compatible-zai", "zai", "zai", ""),
		account(contract.ProviderMeta, "meta", "meta", "meta", "", window(contract.UsageWindowFiveHour, 12, 2*time.Hour), window(contract.UsageWindowWeekly, 5, 76*time.Hour)),
		account(contract.ProviderAntigravity, "antigravity", "antigravity", "Google AI Ultra", "",
			contract.UsageWindow{Name: "claude", Kind: contract.UsageWindowOther, Model: "Claude and GPT-OSS models", ResetsAt: now.Add(4*time.Hour + 58*time.Minute),
				Models: []string{"claude-opus-5-5-high", "claude-sonnet-5-5-high", "gpt-oss-120b-medium"}},
			contract.UsageWindow{Name: "gemini", Kind: contract.UsageWindowOther, Model: "Gemini models", UsedPercent: 0.94, ResetsAt: now.Add(4*time.Hour + 40*time.Minute),
				Models: []string{"gemini-3.8-flash-tiered", "gemini-3-flash", "gemini-3.1-flash-image", "gemini-3.1-flash-lite", "gemini-3.5-flash-lite"}}),
		{contract.ProviderDeepSeek, contract.AccountUsage{AccountID: "deepseek", Provider: "openai-compatible-deepseek", Label: "deepseek", Balances: []contract.UsageBalance{{Currency: "CNY", Amount: "110.00"}, {Currency: "USD", Amount: "3.50"}}}},
		account(contract.ProviderAnthropic, "claude", "unused", "unused.seat", "", model("Fable", 0)),
		account(contract.ProviderAnthropic, "claude", "calm", "review.bot", "", window(contract.UsageWindowFiveHour, 0, 0), window(contract.UsageWindowWeekly, 60, 24*time.Hour)),
		account(contract.ProviderAnthropic, "claude", "studio", "Claude · studio", "", window(contract.UsageWindowFiveHour, 62, 2*time.Hour+10*time.Minute), window(contract.UsageWindowWeekly, 91, 76*time.Hour), model("Fable", 0), model("Opus", 35)),
		account(contract.ProviderOpenAI, "codex", "team", "chatgpt", "", window(contract.UsageWindowWeekly, 35, 100*time.Hour)),
		account(contract.ProviderAnthropic, "claude", "single", "night.shift", "", window(contract.UsageWindowWeekly, 56, 5*time.Hour+34*time.Minute)),
		account(contract.ProviderAnthropic, "claude", "spent", "pipsqueak.demo", "", window(contract.UsageWindowFiveHour, 0, 0), window(contract.UsageWindowWeekly, 100, 38*time.Hour)),
		account(contract.ProviderAnthropic, "claude", "long", "a-rather-long-shared-team-account-label-for-the-nightly-builds", "", window(contract.UsageWindowFiveHour, 100, 3*time.Hour), window(contract.UsageWindowWeekly, 40, 96*time.Hour)),
		account(contract.ProviderAnthropic, "claude", "spare", "weekend.plan", contract.UsageSignInExpired),
		account(contract.ProviderOpenAI, "codex", "busy", "shared.pool", contract.UsageRateLimited),
		account(contract.ProviderAnthropic, "claude", "lost", "side.project", contract.UsageUnreachable),
		account(contract.ProviderDeepSeek, "openai-compatible-deepseek", "broke", "deepseek.empty", contract.UsageInsufficientBalance),
	}
}

// AccountsQuota answers with devAccounts.
func (d devService) AccountsQuota(context.Context, contract.Principal, contract.AccountsQuotaRequest) (contract.AccountsQuotaResponse, *contract.Error) {
	response := contract.AccountsQuotaResponse{Accounts: []contract.AccountUsage{}}
	if !d.empty {
		for _, a := range d.accounts(time.Now()) {
			// The account each provider's routing would pick next; the rest wait in Hidden.
			a.usage.Active = slices.Contains([]contract.AccountID{"single", "team", "meta", "deepseek", "antigravity"}, a.usage.AccountID)
			response.Accounts = append(response.Accounts, a.usage)
		}
	}
	return response, nil
}

// devPins holds the dev sessions' account choices for as long as the server runs.
var devPins sync.Map

// SessionAccount offers the invented accounts as they would be for a session.
func (d devService) SessionAccount(_ context.Context, _ contract.Principal, req contract.SessionAccountRequest) (contract.SessionAccountResponse, *contract.Error) {
	response := contract.SessionAccountResponse{Choices: []contract.SessionAccountChoice{}}
	for _, a := range d.accounts(time.Now()) {
		if a.usage.Provider != "claude" || a.usage.Cause != "" {
			continue
		}
		response.Choices = append(response.Choices, contract.SessionAccountChoice{ID: a.usage.AccountID, Label: a.usage.Label})
	}
	if pin, ok := devPins.Load(req.Session); ok {
		response.Account = pin.(contract.AccountID)
		for _, choice := range response.Choices {
			if choice.ID == response.Account {
				response.Label = choice.Label
			}
		}
		if response.Account == "spent" {
			response.Issue = contract.SessionAccountSpent
		}
	}
	return response, nil
}

// SessionSetBranch has no development data to change.
func (d devService) SessionSetBranch(context.Context, contract.Principal, contract.SessionSetBranchRequest) (contract.SessionSetBranchResponse, *contract.Error) {
	return contract.SessionSetBranchResponse{}, nil
}

// SessionClear delegates to the embedded Service in dev mode.
func (d devService) SessionClear(ctx context.Context, caller contract.Principal, req contract.SessionClearRequest) (contract.SessionClearResponse, *contract.Error) {
	return d.Service.SessionClear(ctx, caller, req)
}

// SessionSetAccount keeps a choice in memory.
func (d devService) SessionSetAccount(_ context.Context, _ contract.Principal, req contract.SessionSetAccountRequest) (contract.SessionSetAccountResponse, *contract.Error) {
	if req.Account == "" {
		devPins.Delete(req.Session)
	} else {
		devPins.Store(req.Session, req.Account)
	}
	return contract.SessionSetAccountResponse{}, nil
}

// HostList gives the dev host a busy beat (CPU near its limit, disk low) and adds a host that has stopped
// answering and an exec-only one, so Home shows each look; engine/runtime fills the real load.
func (d devService) HostList(ctx context.Context, p contract.Principal, req contract.HostListRequest) (contract.HostListResponse, *contract.Error) {
	list, problem := d.Service.HostList(ctx, p, req)
	for i, h := range list.Hosts {
		switch h.Name {
		case contract.ControlPlane: // the load engine/runtime reports for its own machine
			list.Hosts[i] = contract.HostSummary{Name: h.Name, Reachable: true, CPUs: 16, MemBytes: 31 * box.GiB, CPUUsed: 3.1, MemUsed: 10 * box.GiB, DiskBytes: 931 * box.GiB, DiskUsed: 519 * box.GiB}
		case host:
			list.Hosts[i].Reachable, list.Hosts[i].Boxes, list.Hosts[i].CPUUsed, list.Hosts[i].MemUsed = true, 2, 118.4, 96*box.GiB
			list.Hosts[i].DiskBytes, list.Hosts[i].DiskUsed, list.Hosts[i].DiskLow = 1024*box.GiB, 1020*box.GiB, true
		}
	}
	// gpu-box stopped answering 4 min ago, so Home shows its last figures dimmed.
	for _, fixture := range []contract.HostSummary{{Name: "gpu-box", CPUs: 32, MemBytes: 128 * box.GiB, CPUUsed: 6.5, MemUsed: 41 * box.GiB,
		DiskBytes: 2048 * box.GiB, DiskUsed: 700 * box.GiB, LastSeen: time.Now().Add(-4 * time.Minute)},
		// omarchy is exec only: it shows its whole-machine figures like the others, "Online" for a workspace count, never disk low.
		contract.HostSummary{Name: "omarchy", Reachable: true, ExecOnly: true, CPUs: 20, MemBytes: 32 * box.GiB, CPUUsed: 1.4, MemUsed: 7 * box.GiB,
			DiskBytes: 1862 * box.GiB, DiskUsed: 1326 * box.GiB, LastSeen: time.Now()}} {
		// A copied store can already have these hosts; keep its identities and figures.
		if !slices.ContainsFunc(list.Hosts, func(h contract.HostSummary) bool { return h.Name == fixture.Name }) {
			list.Hosts = append(list.Hosts, fixture)
		}
	}
	return list, problem
}

// A builder types [busy], [wait], [jobs], [fail] or [lost] in a post to script the fake turn. Seed posts read like owner messages,
// so each seed text acts as its marker instead.
var seeded = map[string]string{
	"Build the feed rows.":                          "[fail]",
	"Exercise the failed turn view":                 "[fail]",
	"Start the dev server and run the engine tests": "[jobs]",
	"Then tidy the room menu":                       "[wait]",
}

func marked(text, marker string) bool {
	for seed, m := range seeded {
		if m == marker && strings.Contains(text, seed) {
			return true
		}
	}
	return strings.Contains(text, marker)
}

// The fake box's jobs: the agent counts real jobs only, so after a turn whose final quotes a [jobs] post, each turn of
// that session reports two here, as a box whose jobs keep running would.
var withJobs sync.Map

func (d devService) TurnOutput(ctx context.Context, p contract.Principal, req contract.TurnOutputRequest) (contract.TurnOutputResponse, *contract.Error) {
	if _, ok := withJobs.Load(p.Session); ok || marked(req.Final, "[jobs]") {
		if _, seen := withJobs.LoadOrStore(p.Session, true); !seen {
			d.Service.ShellJobEnded(ctx, p, contract.ShellJobEndedRequest{Job: "j1", End: &contract.ShellJobEnd{Kind: contract.ShellJobExited, Code: 1}, Tail: "FAIL"})
		}
		req.ShellJobs = 1 // ShellWatch has one running job
	}
	return d.Service.TurnOutput(ctx, p, req)
}
func (devService) ShellWatch(ctx context.Context, _ contract.SessionID) (<-chan contract.ShellJobOutput, *contract.Error) {
	out, run := make(chan contract.ShellJobOutput, 4), "npm run dev -- --host 127.0.0.1 --port 5173" // a reset, then a line every 250 ms
	now := time.Now()
	out <- contract.ShellJobOutput{Job: "j0", Command: "npm run build", Text: "built in 1.35s\n", Reset: true,
		Started: now.Add(-2 * time.Hour), Ended: now.Add(-2*time.Hour + 12*time.Second)}
	out <- contract.ShellJobOutput{Job: "j3", Command: "go vet ./...", Text: "", Reset: true,
		Started: now.Add(-5 * time.Minute), Ended: now.Add(-5*time.Minute + 38*time.Second)}
	out <- contract.ShellJobOutput{Job: "j1", Command: "go test ./engine/...", End: &contract.ShellJobEnd{Kind: contract.ShellJobExited, Code: 1}, ExitCode: 1, Text: "--- FAIL: TestShellWatch (0.01s)\nFAIL\n", Reset: true,
		Started: now.Add(-3 * time.Minute), Ended: now.Add(-3*time.Minute + 38*time.Second)}
	out <- contract.ShellJobOutput{Job: "j2", Command: run, Running: true, Text: "VITE v7.1.3  ready in 312 ms\n", Reset: true, Started: now.Add(-2 * time.Minute)}
	go func() {
		defer close(out)
		for range time.Tick(250 * time.Millisecond) {
			select {
			case out <- contract.ShellJobOutput{Job: "j2", Command: run, Running: true, Text: "[vite] page reload src/App.svelte\n", Started: now.Add(-2 * time.Minute)}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// devSteps are invented, since the fake harness writes no transcript: failures, long output, and tools of every kind.
var devSteps = []struct {
	tool, target string
	ms           time.Duration
	failed       bool
	preview      string
}{
	{"read", "feed.ts", 42, false, "export function feedRows(events: Event[], home: Conversation) {\n  const rows: Row[] = [];\n  ..."},
	{"grep", "workSummary", 118, false, "src/lib/feed.ts:221\nsrc/lib/feed.test.ts:40\nsrc/lib/ui/WorkRow.svelte:13"},
	{"ls", "src/lib/ui", 21, false, ""},
	{"read", "docs/spec.md", 64, false, "## 5.13 Web design\nFold agent work into one muted line that expands in place."},
	{"web_fetch", "https://example.com/docs/virtual-list", 1840, false, "Virtual lists measure each row after it renders."},
	{"edit", "WorkRow.svelte", 310, false, "Replaced 4 lines with 9 lines."},
	{"bash", "node --test src/lib/feed.test.ts", 2360, true, "# Subtest: a work row names its turns\nnot ok 1 - a work row names its turns\n  expected: '2 turns'\n  actual:   '1 turn'\n# tests 41\n# pass 40\n# fail 1"},
	{"edit", "feed.ts", 280, false, "Replaced 2 lines with 3 lines."},
	{"bash", "node --test src/lib/feed.test.ts", 2110, false, "# tests 41\n# pass 41\n# fail 0"},
	{"grep", "shortPaths\\(", 96, false, "src/lib/feed.ts:208"},
	{"write", "src/lib/steps.ts", 190, false, "Wrote 38 lines."},
	{"read", "app.css", 38, false, ""},
	{"read", "/workspace/shots/mod-api-overview-dark.png", 52, false, "Read image file [image/png]"},
	{"read", "/workspace/shots/gone.png", 48, false, "Read image file [image/png]"},
	{"browser_snapshot", "http://127.0.0.1:5173/dm", 1250, false, "Saved a snapshot of the page."},
	{"bash", "npx svelte-check --threshold error --fail-on-warnings --tsconfig ./tsconfig.json", 96400, false, "svelte-check found 0 errors and 0 warnings"},
}

// TranscriptRead keeps the real checks, then answers with devSteps. Each turn picks a run of them from its ID, so turns
// differ in length, and the longest say that their record is cut.
func (d devService) TranscriptRead(ctx context.Context, p contract.Principal, req contract.TranscriptReadRequest) (contract.TranscriptReadResponse, *contract.Error) {
	if read, ok := fixtureAgent(req); ok {
		return read, nil
	}
	if req.Session == fixtureSession && fixtureSession != "" && req.Turn == "" && req.Before == "" && p.Kind == contract.PrincipalOwner {
		return contract.TranscriptReadResponse{Turns: fixtureTurns()}, nil
	}
	response, problem := d.Service.TranscriptRead(ctx, p, req)
	if problem != nil {
		return response, problem
	}
	sum := crc32.ChecksumIEEE([]byte(req.Turn))
	at := time.Now().Add(-3 * time.Minute)
	for _, step := range devSteps[sum%4*3:] {
		end := at.Add(step.ms * time.Millisecond)
		response.Steps = append(response.Steps, contract.TranscriptStep{Turn: req.Turn, Tool: step.tool, Label: step.tool + " " + step.target,
			Started: at, Ended: &end, Failed: step.failed, Preview: step.preview})
		if strings.HasSuffix(step.target, ".png") {
			response.Steps[len(response.Steps)-1].Image = &contract.TranscriptImage{Item: fmt.Sprintf("%s-%s", req.Turn, step.target), Media: "image/png", Bytes: 2048}
		}
		at = end.Add(4 * time.Second)
	}
	response.Truncated = sum%4 == 0
	return response, nil
}

func (d devService) SessionWork(ctx context.Context, p contract.Principal, req contract.SessionWorkRequest) (contract.SessionWorkResponse, *contract.Error) {
	response, problem := d.Service.SessionWork(ctx, p, req)
	if problem == nil && req.Session == fixtureSession && fixtureSession != "" {
		response.Total = len(fixtureTurns())
	}
	return response, problem
}

// SessionList shows builder-feed's computer as running, so the computer view can be opened, and the asleep session's box
// as stopped, since a fake box never goes dormant.
func (d devService) SessionList(ctx context.Context, p contract.Principal, req contract.SessionListRequest) (contract.SessionListResponse, *contract.Error) {
	list, problem := d.Service.SessionList(ctx, p, req)
	for i := range list.Sessions {
		if list.Sessions[i].Name == "builder-feed" {
			list.Sessions[i].Computer = contract.ComputerRunning
		}
		if list.Sessions[i].ID == fixtureAsleep {
			list.Sessions[i].BoxState = contract.BoxStopped
		}
	}
	return list, problem
}

// ComputerStart has no desktop to start in a fake box. The view's stream then shows DYNA_WEBDEV_VNC's desktop (see ExecArgv).
func (devService) ComputerStart(context.Context, contract.Principal, contract.ComputerStartRequest) (contract.ComputerStartResponse, *contract.Error) {
	return contract.ComputerStartResponse{}, nil
}

type profiles struct{ empty bool }

func (p profiles) TextOnlyModels() []contract.TextOnlyModel      { return nil }
func (p profiles) ModelProvider(string) contract.AccountProvider { return "" }

func (p profiles) List() []contract.Profile {
	// Invented models, so the session profile menu has choices. Model still runs every profile on the fake harness.
	list := []contract.Profile{{Name: "fake", Provider: contract.ModelProviderAnthropic, Model: "claude-sonnet-5-5", Thinking: contract.ThinkingMedium},
		{Name: "deep", Provider: contract.ModelProviderAnthropic, Model: "claude-opus-5-5", Thinking: contract.ThinkingXHigh},
		{Name: "fable", Provider: contract.ModelProviderAnthropic, Model: "claude-fable-5", Thinking: contract.ThinkingXHigh},
		{Name: "quick", Provider: contract.ModelProviderOpenAI, Model: "gpt-6.1-mini", Thinking: contract.ThinkingOff}}
	codemode := false
	for i := range list {
		list[i].Codemode = &codemode
	}
	if !p.empty {
		for i := range list {
			list[i].Taste = 8
			list[i].Diagnostics = 7
			list[i].Intelligence = 9
			list[i].Cost = 6
		}
	}
	return list
}

func (profiles) CompactionTokens(contract.ProfileName) int     { return 0 }
func (profiles) Harness(contract.ProfileName) contract.Harness { return contract.HarnessPig }
func (profiles) MaxConcurrent(contract.ProfileName) int        { return 0 }

func (profiles) Model(contract.ProfileName) (contract.ModelChoice, []string, error) {
	return contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "fake", Thinking: contract.ThinkingOff}, []string{"fake"}, nil
}

// devLabels are the last activity labels of [wait] turns.
var devLabels = []string{"edited App.svelte", "reading docs/spec.md", "running go test ./engine/...", "reviewing #1481",
	"searching for StatusPill", "editing store.go", "running npm run build", "reading the CI log"}

type scripted struct {
	fakeharness.Harness
	box  *agent.Client
	lose func() // ends the box as a host loss would, with no container left
}

func (h *scripted) Start(ctx context.Context, id contract.TurnID, inputs []contract.TurnInput, started func()) (contract.TurnEnded, error) {
	text := inputs[0].Text
	for _, in := range inputs { // a turn can batch inputs; one with a marker wins, so the marker works in any order
		if marked(in.Text, "[fail]") || marked(in.Text, "[jobs]") || marked(in.Text, "[wait]") || marked(in.Text, "[lost]") || marked(in.Text, "[busy]") {
			text = in.Text
		}
	}
	// The reply names the ask in a line, as a person would, never the engine's [Dyna] header or the whole input.
	ask := "that"
	asked := text
	for _, in := range inputs { // the owner's words, when a turn batched them with notices
		if strings.HasPrefix(in.Text, "[Dyna] From the owner") {
			asked = in.Text
		}
	}
	for _, line := range strings.Split(asked, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "[Dyna]") && !strings.HasPrefix(line, ">") {
			ask = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(line, "Done: "), "Goal: "), ".")
			break
		}
	}
	result := contract.TurnEnded{Outcome: contract.TurnCompleted, Final: "Done: " + ask + "."}
	if marked(text, "[fail]") {
		result = contract.TurnEnded{Outcome: contract.TurnFailed, Error: "Scripted development failure", Cause: contract.CauseModelFailed}
	}
	h.Turns = []fakeharness.Turn{{Result: result}}
	// A [wait] turn runs until it is stopped, so the working state and its activity labels can be seen. A [lost] turn
	// loses its box after those labels: the turn stays open, and the reconciler marks the box lost, then failed.
	if lost := marked(text, "[lost]"); lost || marked(text, "[wait]") {
		h.Turns[0].Release = make(chan struct{})
		begin := started
		started = func() {
			begin()
			go func() {
				// Each turn ends on its own label, picked from its ID, so a crowded Home shows varied work.
				last := devLabels[int(crc32.ChecksumIEEE([]byte(id))%uint32(len(devLabels)))]
				for _, label := range []string{"read feed.ts", "ran node --test", last} {
					_ = h.box.TurnActivity(ctx, contract.TurnActivityRequest{Turn: id, Label: label}) // A lost label only leaves the last one showing.
					time.Sleep(2 * time.Second)
				}
				if lost {
					h.lose()
				}
			}()
		}
	}
	// A [busy] turn writes a transcript as an agent does, so the feed's commentary can be watched arriving.
	if marked(text, "[busy]") {
		release := make(chan struct{})
		h.Turns[0].Release = release
		begin := started
		started = func() {
			begin()
			go func() {
				defer close(release)
				h.write(ctx, id, inputs, result.Final)
			}()
		}
	}
	return h.Harness.Start(ctx, id, inputs, started)
}

// write saves a turn's transcript line by line: its inputs, a few comments with a tool each, and its final answer.
func (h *scripted) write(ctx context.Context, id contract.TurnID, inputs []contract.TurnInput, final string) {
	var offset int64
	line := func(entry string, message map[string]any) {
		data := append(mustJSON(map[string]any{"type": "message", "id": entry, "message": message}), '\n')
		if _, err := h.box.TranscriptAppend(ctx, contract.TranscriptAppendRequest{Path: "sessions/" + string(id) + ".jsonl", Offset: offset, Bytes: data}); err != nil && ctx.Err() == nil {
			log.Printf("append transcript: %v", err)
		}
		offset += int64(len(data))
	}
	for i, in := range inputs {
		line(fmt.Sprintf("in%d", i), map[string]any{"role": "user", "deliveryId": fmt.Sprint(in.Delivery)})
	}
	for i, text := range []string{"I'll read the code first.", "The cache is skipped for large files.", "@user I found the cause: the cache is off.", "Turning it back on.", "Running the tests.", "Everything passes."} {
		time.Sleep(700 * time.Millisecond)
		line(fmt.Sprintf("say%d", i), map[string]any{"role": "assistant", "stopReason": "toolUse", "content": []map[string]any{
			{"type": "text", "text": text}, {"type": "toolCall", "id": fmt.Sprintf("call%d", i), "name": "bash", "arguments": map[string]any{"command": "true"}}}})
	}
	line("final", map[string]any{"role": "assistant", "stopReason": "stop", "content": []map[string]any{{"type": "text", "text": final}}})
}

type boxes struct {
	ctx     context.Context
	st      *store.Store
	svc     *engine.Service
	sockets *api.Sockets
	dir     string
	mu      sync.Mutex
	cancel  map[contract.BoxID]context.CancelFunc
}

// Every webdev terminal is a plain local shell, so the web app's terminal can be tried and checked.
func (b *boxes) TerminalArgv(context.Context, contract.HostName, contract.BoxID) ([]string, error) {
	return []string{"bash", "--norc", "--noprofile"}, nil
}

// Every webdev computer view streams the VNC socket DYNA_WEBDEV_VNC names, such as a local Xvnc's -rfbunixpath, through
// this binary's vnc-stream mode. Without one the view shows its failed state.
func (b *boxes) ExecArgv(context.Context, contract.HostName, contract.BoxID, ...string) ([]string, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return []string{self, "vnc-stream"}, nil
}

func (b *boxes) Create(ctx context.Context, spec lifecycle.BoxSpec) (string, error) {
	session, err := b.st.Session(ctx, spec.Session)
	if err != nil {
		return "", err
	}
	if err = b.sockets.AddBox(spec.Box, spec.Session, session.Room); err != nil {
		return "", err
	}
	return host, b.Start(ctx, spec.Box)
}
func (b *boxes) CurrentImage(context.Context, contract.SessionID, contract.HostName, string) (box.Image, error) {
	return box.Image{Tag: host}, nil
}
func (b *boxes) Inspect(_ context.Context, id contract.BoxID) (box.ContainerStatus, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cancel, present := b.cancel[id]
	return box.ContainerStatus{Box: id, Running: cancel != nil}, present, nil
}
func (b *boxes) Start(_ context.Context, id contract.BoxID) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cancel[id] != nil {
		return nil
	}
	boxCtx, cancel := context.WithCancel(b.ctx)
	b.cancel[id] = cancel
	go b.run(boxCtx, id)
	return nil
}
func (b *boxes) Stop(_ context.Context, id contract.BoxID) error {
	b.mu.Lock()
	if cancel := b.cancel[id]; cancel != nil {
		cancel()
		b.cancel[id] = nil
	}
	b.mu.Unlock()
	return nil
}
func (b *boxes) MaintainHost(context.Context, contract.HostName) error {
	return nil
}

func (b *boxes) Recreate(ctx context.Context, spec lifecycle.BoxSpec, _ string) error {
	return b.Start(ctx, spec.Box)
}
func (b *boxes) Remove(ctx context.Context, id contract.BoxID) error {
	_ = b.Stop(ctx, id) // Stop never fails.
	b.mu.Lock()
	delete(b.cancel, id)
	b.mu.Unlock()
	return b.sockets.RemoveBox(id)
}
func (b *boxes) run(ctx context.Context, id contract.BoxID) {
	c := agent.NewClient(filepath.Join(b.dir, "boxes", string(id)+".sock"))
	go c.Run(ctx)
	current, err := b.st.Box(ctx, id)
	if err != nil {
		log.Printf("box %s: %v", id, err)
		return
	}
	// Models run beside the engine now, and a real box only gives them a workspace. This box runs its scripted turns itself,
	// so it says hello and opens its channel in process, as the engine's tests do.
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: current.Session}
	refused := ""
	for ctx.Err() == nil { // Create returns before the box is starting.
		_, problem := b.svc.BoxHello(ctx, caller, contract.BoxHelloRequest{})
		if problem == nil {
			break
		}
		if problem.Message != refused {
			refused = problem.Message
			log.Printf("box %s waits: %s", id, refused)
		}
		time.Sleep(50 * time.Millisecond)
	}
	lose := func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if ctx.Err() == nil { // The box can be stopped or removed before its loss.
			b.cancel[id]()
			delete(b.cancel, id)
		}
	}
	// The fake harness reads no files, so a turn with an attachment has nothing to fetch.
	attach := func(_ context.Context, input contract.TurnInput) (contract.TurnInput, error) { return input, nil }
	runner := &agent.Runner{Harness: &scripted{box: c, lose: lose}, Sink: c, Attach: attach}
	for ctx.Err() == nil {
		link, unlink := context.WithCancel(contract.WithComputeCoreReady(ctx, true))
		channel, problem := b.svc.BoxChannel(link, caller, "")
		if problem != nil {
			unlink()
			if ctx.Err() == nil {
				log.Printf("box channel: %s", problem.Message)
			}
			return
		}
		// A message that meets a turn just as it ends is refused. A new channel brings it again, as for a real box.
		for m := range channel {
			if _, ok := m.Body.(contract.SaveDiff); ok { // A closing box has no checkout to save.
				if _, problem := b.svc.DiffSaved(ctx, caller, contract.DiffSavedRequest{}); problem != nil {
					log.Printf("save diff: %s", problem.Message)
				}
				continue
			}
			if err := runner.Handle(ctx, m); err != nil {
				if ctx.Err() == nil {
					log.Printf("box channel: %v", err)
				}
				break
			}
		}
		unlink()
		for range channel {
		}
		time.Sleep(50 * time.Millisecond)
	}
}
func fatal(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

type routeList []string

func (r *routeList) String() string { return strings.Join(*r, ",") }
func (r *routeList) Set(route string) error {
	*r = append(*r, route)
	return nil
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "vnc-stream" {
		if err := computer.Stream(context.Background(), os.Getenv("DYNA_WEBDEV_VNC"), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	listen := flag.String("web.listen", "127.0.0.1:7790", "web listen address")
	seed := flag.Bool("seed", false, "create example room")
	fixture := flag.String("fixture", "", "fixture: full or empty")
	posts := flag.Int("posts", 0, "with -seed, add this many posts across the sessions for long-list checks")
	agents := flag.Int("agents", 0, "with -seed, add this many sessions across six more rooms for crowded Home checks")
	replay := flag.String("replay", "", "copy a room log saved from `room log` (JSON with names and events) into a room named replay")
	var routes routeList
	flag.Var(&routes, "web.route", "public web origin to offer when pairing, repeatable")
	flag.Parse()
	if *fixture != "" && *fixture != "full" && *fixture != "empty" {
		fmt.Fprintln(os.Stderr, "fixture must be full or empty")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	data, err := os.MkdirTemp("", "dyna-webdev-")
	fatal(err)
	defer os.RemoveAll(data)
	st, err := store.Open(data)
	fatal(err)
	defer st.Close()
	runtime := filepath.Join(data, "runtime")
	b := &boxes{ctx: ctx, st: st, dir: runtime, cancel: map[contract.BoxID]context.CancelFunc{}}
	svc := engine.New(st, b, profiles{empty: *fixture == "empty"}, time.Now)
	fatal(svc.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"hostexec.grant": svc.HostexecGrant(), "addon.global": svc.AddonGlobal()}, time.Hour))
	b.svc = svc
	svc.RunTurnsWithoutAccounts()
	svc.SetLayout(box.Layout{Data: data})
	a := api.New(devService{
		Service: svc, Search: websearch.New(st, time.Now, nil, nil),
		empty: *fixture == "empty", renames: &devRenames{labels: map[contract.AccountID]string{}},
	}, nil)
	a.SetConnectOperations(devConnect{empty: *fixture == "empty"})
	a.SetFilesRoute(func(c api.Caller) http.Handler { return devFiles(svc.Files(c.Principal, c.Room)) })
	a.SetSharedRoute(func(c api.Caller) http.Handler { return svc.Shared(c.Principal) })
	app, err := fs.Sub(web.Dist, "dist")
	fatal(err)
	webServer, err := api.NewWeb(a, *listen, app, time.Now, st)
	fatal(err)
	fatal(webServer.SetRoutes(routes))
	listener, err := webServer.Listen()
	fatal(err)
	defer listener.Close()
	b.sockets = api.NewSockets(a, runtime, uint32(os.Getuid()), nil)
	fatal(b.sockets.OpenOwner())
	defer b.sockets.Close()
	// The engine's reconciler starts and stops boxes; each session's box waits as pending until a pass takes it.
	ticks := time.NewTicker(time.Second)
	defer ticks.Stop()
	reconciled := make(chan struct{})
	go func() {
		defer close(reconciled)
		svc.Reconciler().Run(ctx, ticks.C)
	}()
	defer func() {
		<-reconciled
		svc.Reconciler().Wait()
	}()
	fatal(st.AddHost(ctx, box.Host{Name: host, State: box.HostReady, CPUs: 128, MemBytes: 256 * box.GiB, DiskBytes: 1024 * box.GiB}))
	if *seed || *fixture == "full" {
		seedRoom(ctx, svc, st, *posts, *agents)
		seedDevices(ctx, st)
		seedAddons(svc)
	} else if *fixture == "empty" {
		_, problem := svc.RoomCreate(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.RoomCreateRequest{Name: "web-studio", RootProfile: "fake"})
		if problem != nil {
			fatal(fmt.Errorf("create empty fixture room: %s", problem.Message))
		}
	}
	if *replay != "" {
		seedReplay(ctx, svc, st, *replay)
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(runtime, "owner.sock"))
	}}
	resp, err := (&http.Client{Transport: transport}).Post("http://dyna/v1/web.login", "application/json", strings.NewReader("{}"))
	fatal(err)
	defer resp.Body.Close()
	var login contract.WebLoginResponse
	fatal(json.NewDecoder(resp.Body).Decode(&login))
	fmt.Println(login.URL)
	<-ctx.Done()
}

// seedDevices adds invented devices, so Settings shows a full list and an expiry warning.
func seedDevices(ctx context.Context, st *store.Store) {
	now := time.Now()
	for _, d := range []store.Device{
		{ID: "device_phone", Name: "iPhone", TokenHash: [32]byte{1}, PairedAt: now.Add(-9 * 24 * time.Hour), LastSeenAt: now.Add(-12 * time.Minute), ExpiresAt: now.Add(store.DeviceLife),
			Scopes: []contract.Scope{contract.ScopeRead, contract.ScopeOperate, contract.ScopeFiles, contract.ScopeTerminal}},
		{ID: "device_laptop", Name: "Work laptop", TokenHash: [32]byte{2}, PairedAt: now.Add(-40 * 24 * time.Hour), LastSeenAt: now.Add(-28 * 24 * time.Hour), ExpiresAt: now.Add(2 * 24 * time.Hour),
			Scopes: []contract.Scope{contract.ScopeRead, contract.ScopeOperate}},
	} {
		fatal(st.CreateDevice(ctx, d))
	}
}

// seedAddons adds invented items in two scopes, so Settings shows every kind and a disabled row.
func seedAddons(s *engine.Service) {
	at := time.Now().Add(-3 * time.Hour)
	for _, item := range []contract.Addon{
		{Kind: contract.AddonPackage, Name: "@example/pi-tools", Source: "npm:@example/pi-tools@1.4.2", By: "owner", At: &at},
		{Kind: contract.AddonMCP, Name: "docs", URL: "https://docs.example.test/mcp", By: "owner", At: &at, Disabled: true},
		{Kind: contract.AddonMCP, Name: "files", Room: fixtureRoom, Command: "npx", Args: []string{"-y", "@example/files-server", "/box/work"}, By: "lead-web", At: &at},
		{Kind: contract.AddonPackage, Name: "github.com/example/pi-review", Room: fixtureRoom, Source: "https://github.com/example/pi-review@4a080252f06caf63a525d7873c5d94d3c23887e0", By: "lead-web", At: &at},
	} {
		fatal(s.Addons().Put(item.Room, item))
	}
}

// seedAgents spreads n sessions with invented names over six more rooms: every third one works until stopped,
// every seventeenth fails, and the rest are idle, so Home's room activity has a crowd to sum.
func seedAgents(ctx context.Context, s *engine.Service, n int) {
	if n == 0 {
		return
	}
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	names := []string{"engine-core", "docs-site", "mobile-app", "data-pipeline", "billing", "design-system"}
	roles := []string{"builder", "reviewer", "tester", "writer", "scout"}
	rooms := make([]contract.RoomID, len(names))
	for i, name := range names {
		room, e := s.RoomCreate(ctx, owner, contract.RoomCreateRequest{Name: name, RootProfile: "fake"})
		if e != nil {
			log.Fatal(e.Message)
		}
		rooms[i] = room.Room
	}
	for i := range n {
		brief := ""
		switch {
		case i%17 == 5:
			brief = "[fail]"
		case i%17 == 11:
			brief = "[lost]"
		case i%3 == 0:
			brief = "[wait]"
		}
		// Rooms fill unevenly (the first takes a third), so the busiest-first order shows.
		room := rooms[[]int{0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 1, 1, 2, 2, 2, 3, 3, 3, 4, 4, 5}[i%21]]
		name := fmt.Sprintf("%s-%d", roles[i%len(roles)], i+1)
		if _, e := s.SessionStart(ctx, owner, contract.SessionStartRequest{Room: room, Name: name, Profile: "fake", Goal: "Help the room", Brief: brief}); e != nil {
			log.Fatal(e.Message)
		}
	}
}

func seedRoom(ctx context.Context, s *engine.Service, st *store.Store, posts, agents int) {
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	room, e1 := s.RoomCreate(ctx, owner, contract.RoomCreateRequest{Name: "web-studio", RootProfile: "fake"})
	lead, e2 := s.SessionStart(ctx, owner, contract.SessionStartRequest{Room: room.Room, Name: "lead-web", Profile: "fake", Goal: "Build the room view", Soul: "You look after how the room feels to use. You try things out before you judge them, you notice when a screen makes people think, and you say so plainly. Your job is the room view, from the feed to the sidebar."})
	child, e3 := s.SessionStart(ctx, owner, contract.SessionStartRequest{Room: room.Room, Name: "builder-feed", Parent: lead.Session, Profile: "fake", Goal: "Build the feed", Brief: "Build the feed rows."})
	for _, e := range []*contract.Error{e1, e2, e3} {
		if e != nil {
			log.Fatal(e.Message)
		}
	}
	fixture, e := s.SessionStart(ctx, owner, contract.SessionStartRequest{Room: room.Room, Name: "sync-review", Profile: "fake", Goal: "Add retry hints to the sync status"})
	if e != nil {
		log.Fatal(e.Message)
	}
	fixtureSession, fixtureChild, fixtureRoom = fixture.Session, child.Session, room.Room
	seedAbout(ctx, s, room.Room, lead.Session)
	tree, err := st.RoomTree(ctx, room.Room)
	fatal(err)
	// A root has the grant by itself; this one shows a question in Needs you, Requests and a DM.
	asker := contract.Principal{Kind: contract.PrincipalSession, Session: fixture.Session}
	fatal(st.CreateGrant(ctx, contract.Grant{ID: "grant_fixture", Kind: contract.GrantAskOwner, Room: room.Room, To: asker, By: owner, Created: time.Now()}))
	if _, e := s.QuestionAsk(ctx, asker, contract.QuestionAskRequest{Text: "Should the retry hint show when the next attempt runs, or only say that one is coming?", Meanwhile: "Writing the tests for the backoff, which hold either way."}); e != nil {
		log.Fatal(e.Message)
	}
	if _, e := s.TodoSet(ctx, asker, contract.TodoSetRequest{Steps: []contract.TodoStep{
		{Text: "Find out when a sync tries again", State: contract.TodoDone},
		{Text: "Test the wait between two tries", State: contract.TodoDoing},
		{Text: "Write the hint people see while they wait", State: contract.TodoWaiting, For: "@user"},
		{Text: "Show the hint in the sync status", State: contract.TodoOpen},
	}}); e != nil {
		log.Fatal(e.Message)
	}
	post := func(p contract.Principal, r contract.PostRequest) {
		r.Room = room.Room
		if _, e := s.Post(ctx, p, r); e != nil {
			log.Fatal(e.Message)
		}
	}
	if _, e := s.CouncilAdd(ctx, owner, contract.CouncilAddRequest{Room: room.Room, Soul: "You count what each change costs."}); e != nil {
		log.Fatal(e.Message)
	}
	post(owner, contract.PostRequest{Text: "@council please pick one, and @council-all say hello.", Mentions: []string{"council-all"}})
	post(owner, contract.PostRequest{Text: "Welcome to the web studio. Please build a clear room view."})
	post(contract.Principal{Kind: contract.PrincipalSession, Session: lead.Session}, contract.PostRequest{Text: "The **feed** and session tree are ready for review.\n\n- Check the layout\n- Review `inline code` and [the guide](https://example.com/guide)\n\n```typescript\nconst example = 'A long line that should stay inside its code block without making the whole page scroll sideways';\n```\n\n| Item | Description | Owner | Status |\n| --- | --- | --- | --- |\n| Responsive layout | A deliberately long description for a wide table with several columns | Web team | Ready for review |"})
	post(contract.Principal{Kind: contract.PrincipalSession, Session: child.Session}, contract.PostRequest{Text: "I am checking the attachment previews."})
	// A markdown-heavy post, so the markdown look shows in the feed and the thread.
	post(contract.Principal{Kind: contract.PrincipalSession, Session: lead.Session}, contract.PostRequest{Text: "## A heading\n\n### A smaller heading\n\nStatus for **review** with `inline code`:\n\n> A quoted note for the team.\n\n1. First step\n2. Second step\n\nhttps://example.com/a-very-long-bare-url-without-spaces-that-demonstrates-wrapping-in-a-narrow-session-thread\n\n- The thread renders markdown.\n- Links open in a new tab: [docs](https://example.com/docs)\n\n| Area | State | Note |\n| --- | --- | --- |\n| Thread | Done | Cells wrap inside the table when the text is long for a narrow screen |\n| Feed | Done | Rows keep the same look |\n\n\x60\x60\x60\nnpm run check -- --a-very-long-flag-name-that-keeps-going-without-any-spaces-at-all-to-test-wrapping\n\x60\x60\x60\n\nSanitizer check: ![chart](https://example.com/chart.png) <script>window.dynaSanitizerRan = true</script> <a href=\"https://example.com/sanitizer\">sanitizer link</a>"})
	post(owner, contract.PostRequest{Text: "What is the next step?", Home: contract.Conversation{Kind: contract.ConversationDM, Session: lead.Session}})
	post(owner, contract.PostRequest{Text: "Exercise the failed turn view", Mentions: []string{"builder-feed"}})
	post(owner, contract.PostRequest{Text: "Start the dev server and run the engine tests", Mentions: []string{"lead-web"}})
	post(owner, contract.PostRequest{Text: "Then tidy the room menu", Mentions: []string{"builder-feed"}})
	// A session may attach only files uploaded in its room, so each file is uploaded by the principal that posts it.
	upload := func(by contract.Principal, name, media, body string) (a contract.Attachment) {
		req := httptest.NewRequest(http.MethodPost, "/v1/files?name="+name, strings.NewReader(body))
		req.Header.Set("Content-Type", media)
		rec := httptest.NewRecorder()
		s.Files(by, room.Room).ServeHTTP(rec, req)
		fatal(json.Unmarshal(rec.Body.Bytes(), &a))
		return a
	}
	var png bytes.Buffer
	fatal(pngenc.Encode(&png, fixtureShot()))
	visualAuthor := contract.Principal{Kind: contract.PrincipalSession, Session: lead.Session}
	html := `<!doctype html><html><head><meta name="viewport" content="width=device-width"><title>Weekly Report</title><style>
body{font:15px system-ui;margin:0;padding:24px;color:#e8e9eb;background:#0d0f13}h1{font-size:24px;margin:0 0 4px}p{color:#a3a8b4}.tiles{display:grid;grid-template-columns:repeat(auto-fit,minmax(160px,1fr));gap:12px}.tile,.chart{background:#151820;border:1px solid #272b34;border-radius:8px;padding:16px}.tile strong{display:block;font-size:24px}.chart{margin-top:12px}.bars{display:flex;align-items:end;gap:12px;height:150px}.bars span{flex:1;background:#91a2ee;min-width:12px}
</style></head><body><h1>Weekly Report</h1><p>Oct 25 – Oct 31, 2026 · sample data</p><div class="tiles"><div class="tile">Tasks done<strong>42</strong>12% increase</div><div class="tile">Open PRs<strong>7</strong>3 awaiting review</div><div class="tile">Failed runs<strong>2</strong>1 vs last week</div></div><div class="chart">Daily throughput<div class="bars"><span style="height:35%"></span><span style="height:50%"></span><span style="height:42%"></span><span style="height:78%"></span><span style="height:66%"></span><span style="height:25%"></span><span style="height:85%"></span></div></div></body></html>`
	file := upload(visualAuthor, "weekly-report.html", "text/html", html)
	post(visualAuthor, contract.PostRequest{Text: "Weekly report mockup.", Attachments: []contract.Attachment{file}})
	post(owner, contract.PostRequest{Text: "Review these examples.", Attachments: []contract.Attachment{
		upload(owner, "preview.png", "image/png", png.String()),
		upload(owner, "card.html", "text/html", "<!doctype html><title>Review</title><h1>Feed review</h1><p>Ready to inspect.</p>"),
	}})
	post(contract.Principal{Kind: contract.PrincipalSession, Session: child.Session}, contract.PostRequest{Text: "My notes from the review.",
		Attachments: []contract.Attachment{upload(contract.Principal{Kind: contract.PrincipalSession, Session: child.Session}, "notes.txt", "text/plain", "The feed rows render.\nThe previews load.\n")}})
	by := contract.Principal{Kind: contract.PrincipalSession, Session: child.Session}
	var files []contract.Attachment
	for _, file := range fixtureFiles() {
		files = append(files, upload(by, file.name, file.media, file.body))
	}
	post(by, contract.PostRequest{Text: "One of each kind of file.", Attachments: files})
	for _, reason := range []string{"Run Go tests on the host", "Inspect the host service logs"} {
		args := contract.HostexecGrantArgs{Room: room.Room, To: by, Hosts: []contract.HostName{host}, Reason: reason}
		if _, e := s.OpSubmit(ctx, by, contract.OpSubmitRequest{Operation: contract.Operation{Room: room.Room, Args: args}}); e != nil {
			log.Fatal(e.Message)
		}
	}
	// Two addressed posts make the first and follow-up mention treatments easy to inspect.
	for i, text := range []string{"The feed is ready for review.", "The spacing now matches the design."} {
		_, err := st.Post(ctx, contract.Event{ID: contract.EventID(fmt.Sprintf("seed-mention-%d", i)), Room: room.Room, Time: time.Now(), From: by,
			Body: contract.PostCreated{Text: text, Home: contract.Conversation{Kind: contract.ConversationFeed}, Mentions: []contract.Principal{owner}}}, nil)
		fatal(err)
	}
	seedRuns(ctx, room.Room, tree.Root(), lead.Session, fixture.Session)
	seedAgents(ctx, s, agents)
	if paused, e := s.RoomCreate(ctx, owner, contract.RoomCreateRequest{Name: "archive-v1", RootProfile: "fake"}); e != nil {
		log.Fatal(e.Message)
	} else if _, e := s.RoomPause(ctx, owner, contract.RoomPauseRequest{Room: paused.Room, Paused: true}); e != nil {
		log.Fatal(e.Message)
	}
	for i := range posts {
		text := fmt.Sprintf("Long-list post %d of %d.", i+1, posts)
		if i%5 == 0 { // every fifth post is taller, so rows have different heights
			text += "\n\n- The feed measures each row.\n- The window keeps 1,000 events."
		}
		post(contract.Principal{Kind: contract.PrincipalSession, Session: []contract.SessionID{lead.Session, child.Session}[i%2]}, contract.PostRequest{Text: text}) // session posts wake no turns
	}
}

func (devService) AccountsImportOAuth(context.Context, contract.Principal, contract.AccountsImportOAuthRequest) (contract.AccountsImportOAuthResponse, *contract.Error) {
	return contract.AccountsImportOAuthResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable in webdev"}
}
