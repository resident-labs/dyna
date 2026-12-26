package room

import (
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/outside"
)

const wantContinue = "Continue the work you were doing: check `git status` and your list, reinstall anything you need, and keep going until every step is done or waiting. Don't end your turn just to report progress."

// The refresh notice is chosen by whether the list has steps left, and says the same facts either way.
func TestRefreshedNotice(t *testing.T) {
	const facts = "Your box restarted on the current version. Files under /box and this conversation are kept."
	for unfinished, want := range map[bool]string{false: facts, true: facts + " " + wantContinue} {
		got, err := RenderDelivery(contract.SessionRestarted{Refreshed: true, Unfinished: unfinished})
		if err != nil || got != want {
			t.Errorf("unfinished %v: %q %v", unfinished, got, err)
		}
	}
}

func TestRenderDelivery(t *testing.T) {
	quiet0, quiet1, quiet12, quiet90 := 0, 1, 12, 90
	refused := time.Date(2026, 11, 30, 20, 38, 0, 0, time.UTC)
	signInBy := refused.Add(4 * time.Hour)
	tests := []struct {
		body     contract.EventBody
		want     string
		rejected bool
	}{
		{contract.SessionProfileChanged{Profile: "model"}, "Your model is now model.", false},
		{contract.PostCreated{Text: "hello"}, "hello", false},
		{contract.SessionRestarted{PreviousBox: "old", PreviousHost: "north", Unfinished: true}, "You have a fresh box. The engine kept your session and left box old on north. Only pushed work follows; local files, jobs and the virtual desktop did not move. Check your checkout and transcript before repeating anything that might already have run. " + wantContinue, false},
		{contract.SessionRestarted{}, "Your box was recreated after it failed. This conversation is restored, but the old volume is gone: files under /box that you did not push are lost.", false},
		{contract.SessionRestarted{Unfinished: true}, "Your box was recreated after it failed. This conversation is restored, but the old volume is gone: files under /box that you did not push are lost. " + wantContinue, false},
		{contract.SessionRestarted{ImageUpdated: true}, "Your box restarted on a new image. Files under /box and this conversation are kept; anything installed outside /box is gone.", false},
		{contract.SessionRestarted{ImageUpdated: true, Unfinished: true}, "Your box restarted on a new image. Files under /box and this conversation are kept; anything installed outside /box is gone. " + wantContinue, false},
		{contract.SessionRestarted{Stopped: true}, "Your box restarted after it stopped. Files under /box and this conversation are kept; any process that was running in it is gone.", false},
		{contract.SessionRestarted{Stopped: true, Unfinished: true}, "Your box restarted after it stopped. Files under /box and this conversation are kept; any process that was running in it is gone. " + wantContinue, false},
		{contract.SessionStarted{Goal: "work", Brief: "brief"}, "Goal: work\n\nbrief", false},
		{contract.PrOpened{URL: "url"}, "PR opened: url", false},
		{contract.PrMergedEvent{Repo: "o/r", Number: 1, URL: "url"}, "PR o/r#1 merged. url", false},
		{contract.PrClosedEvent{Repo: "o/r", Number: 1, URL: "url"}, "PR o/r#1 closed without merging. url", false},
		{contract.CIFinished{Repo: "o/r", Number: 1, URL: "url", Result: contract.PrCIFailure}, "CI on PR o/r#1 finished: failure. url", false},
		{contract.GitMainUpdated{Repo: "o/r", Head: "abc"}, "The default branch of o/r moved to abc.", false},
		{contract.GitMainCIFinished{Repo: "o/r", Branch: "main", Sha: "abc", Result: contract.PrCIFailure, Runs: []contract.CIRun{{Name: "build", Conclusion: "FAILURE", URL: "u"}}}, "CI on o/r main at abc finished: failure.\nbuild: FAILURE u", false},
		{contract.OpDecided{ID: "op_1", State: contract.OpDenied, Decision: contract.Decision{Reason: "not needed"}}, "Operation op_1: denied. not needed", false},
		{contract.OpRan{ID: "op_2", State: contract.OpFailed, Result: contract.OpResult{Error: "failed", Output: "details"}}, "Operation op_2: failed. failed\ndetails", false},
		{contract.TurnEnded{Final: "done"}, "done", false},
		{contract.TurnEnded{Outcome: contract.TurnFailed, Error: "bad"}, "turn failed: bad", false},
		{contract.TurnEnded{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, Error: "503 auth unavailable"}, "turn failed: The provider could not complete that task. Switch to another model or another provider.", false},
		{contract.ShellJobEnded{Job: "job", End: contract.ShellJobEnd{Kind: contract.ShellJobExited, Code: 3}, Tail: "tail"}, "Your shell job job failed with exit code 3. Last output:\ntail", false},
		{contract.ShellJobEnded{Job: "job", End: contract.ShellJobEnd{Kind: contract.ShellJobExited}, Tail: "tail"}, "Your shell job job has completed. Last output:\ntail", false},
		{contract.ShellJobEnded{Job: "job", End: contract.ShellJobEnd{Kind: contract.ShellJobSignaled, Signal: "SIGTERM"}, Tail: "tail"}, "Your shell job job ended by a signal (SIGTERM). Last output:\ntail", false},
		{contract.ShellJobEnded{Job: "job", End: contract.ShellJobEnd{Kind: contract.ShellJobStopped}, Tail: "tail"}, "Your shell job job was stopped. Last output:\ntail", false},
		{contract.ShellJobRunning{Job: "job", Description: "Build", RanMinutes: 30, QuietMinutes: &quiet12, Tail: "a\nb"}, "Your shell job 'Build' has been running for 30 minutes. Last output 12 minutes ago:\na\nb", false},
		{contract.ShellJobRunning{Job: "job", RanMinutes: 15}, "Your shell job job has been running for 15 minutes. It has written no output.", false},
		{contract.ShellJobRunning{Job: "job", RanMinutes: 60, QuietMinutes: &quiet0}, "Your shell job job has been running for 1 hour. Last output under a minute ago.", false},
		{contract.ShellJobRunning{Job: "job", RanMinutes: 120, QuietMinutes: &quiet90, Tail: "x"}, "Your shell job job has been running for 2 hours. Last output 1 hour 30 minutes ago:\nx", false},
		{contract.ShellJobRunning{Job: "job", RanMinutes: 61, QuietMinutes: &quiet1}, "Your shell job job has been running for 1 hour 1 minute. Last output 1 minute ago.", false},
		{contract.EngineRestarted{Build: "123456789abcdef", PreviousBuild: "abcdef123456789", Clean: true, DownMillis: 7500}, "Dyna restarted on build 123456789abc (was abcdef123456); it was down 7 s.", false},
		{contract.EngineRestarted{Build: "123456789abcdef", PreviousBuild: "123456789abcdef", Clean: true, DownMillis: 2000}, "Dyna restarted on build 123456789abc; it was down 2 s.", false},
		{contract.EngineRestarted{Build: "123456789abcdef", PreviousBuild: "abcdef123456789"}, "Dyna restarted on build 123456789abc after an unclean stop (was abcdef123456).", false},
		{contract.EngineRestarted{Build: "dev", PreviousBuild: "dev", Clean: true}, "Dyna restarted on build dev; it was down 0 s.", false},
		{contract.AccountFailed{AccountID: "a", Reason: contract.AccountSignInRejected, Name: "Claude account pipsqueak.tasks", SignInBy: &signInBy, RenewalError: &contract.AccountRenewalError{Code: "refresh_token_expired", HTTPStatus: 400, At: &refused}},
			"Claude account pipsqueak.tasks needs a new sign-in: its renewal was refused at Nov 30 20:38 UTC (refresh_token_expired, HTTP 400). It still serves until Dec 1 00:38 UTC, then its sessions move to other accounts. Tell the owner to sign it in again in Settings > Accounts. Dyna says this once, until the account serves again.", false},
		{contract.AccountFailed{AccountID: "a", Reason: contract.AccountSignInRejected},
			"Account a needs a new sign-in. It no longer serves; its sessions use other accounts. Tell the owner to sign it in again in Settings > Accounts. Dyna says this once, until the account serves again.", false},
		{contract.HostDiskLow{Host: "h", FreeBytes: 149 << 30, FloorBytes: 100 << 30}, "Host h is low on disk: 149 GiB free, 100 GiB wanted. At the floor, new boxes wait and the oldest stopped boxes close. Closing a finished session frees its volume.", false},
		{contract.OpRequested{ID: "op_1", Card: contract.Card{Title: "asks for access", Body: "Reason: inspect"}}, "Reason: inspect\nDecide it with op decide, id op_1: approve true or false, with a reason when you deny.", false},
		{contract.IssueClosedEvent{Repo: "o/r", Number: 1, URL: "url"}, "Issue o/r#1 closed. url", false},
	}
	for _, tt := range tests {
		got, err := RenderDelivery(tt.body)
		if got != tt.want || (err != nil) != tt.rejected {
			t.Errorf("%T: got %q, %v; want %q, rejected=%v", tt.body, got, err, tt.want, tt.rejected)
		}
	}
}

func action(kind contract.GitHubAction, actor, detail string, outside bool) contract.GitHubItem {
	return contract.GitHubItem{Action: kind, Actor: actor, Detail: detail, Outside: outside}
}

func TestRenderIssueChangeStatesWhatHappenedAndWho(t *testing.T) {
	issue := contract.IssueSummary{Repo: "owner/repo", Number: 12, URL: "url", Author: "me"}
	changed := func(actions ...contract.GitHubItem) contract.IssueChanged {
		return contract.IssueChanged{Changes: []contract.IssueChange{{Issue: issue, Kinds: []contract.PrChangeKind{contract.PrChangeMetadata}, Actions: actions}}}
	}
	for want, body := range map[string]contract.IssueChanged{
		"Issue owner/repo#12: labels +bug, labels -triage, assigned @x by @me. url":                           changed(action(contract.GitHubLabeled, "me", "bug", false), action(contract.GitHubUnlabeled, "me", "triage", false), action(contract.GitHubAssigned, "me", "x", false)),
		"Issue owner/repo#12: title New name, milestone v2 by @me; unassigned @y by @z; reopened by @me. url": changed(action(contract.GitHubRenamed, "me", "New name", false), action(contract.GitHubMilestoned, "me", "v2", false), action(contract.GitHubUnassigned, "z", "y", true), action(contract.GitHubReopened, "me", "", false)),
		"Issue owner/repo#12: milestone removed by @me; body edited. url":                                     changed(action(contract.GitHubDemilestoned, "me", "v2", false), action(contract.GitHubEdited, "", "", false)),
		"Issue owner/repo#12: new comments; closed, labels -triage by @me. url":                               {Changes: []contract.IssueChange{{Issue: issue, Kinds: []contract.PrChangeKind{contract.PrChangeClosed, contract.PrChangeComment, contract.PrChangeMetadata}, Actions: []contract.GitHubItem{action(contract.GitHubClosed, "me", "", false), action(contract.GitHubUnlabeled, "me", "triage", false)}}}},
		"Issue owner/repo#12: closed. url":                                                                    {Changes: []contract.IssueChange{{Issue: issue, Kinds: []contract.PrChangeKind{contract.PrChangeClosed}}}},
	} {
		got, err := RenderDelivery(body)
		if err != nil || got != want {
			t.Errorf("got %q, %v; want %q", got, err, want)
		}
	}
}

func TestRenderPRActionsSitBesideItsNews(t *testing.T) {
	pr := contract.PrSummary{Repo: "o/r", Number: 3, URL: "url", Author: "me"}
	got, err := RenderDelivery(contract.PrChanged{Changes: []contract.PrChange{{PR: pr, Kinds: []contract.PrChangeKind{contract.PrChangeCIFailed, contract.PrChangeApproved, contract.PrChangeMetadata}, Actions: []contract.GitHubItem{
		action(contract.GitHubReviewRequested, "me", "a", false), action(contract.GitHubReviewRequestRemoved, "me", "core", false), action(contract.GitHubReadyForReview, "me", "", false)}}}})
	if want := "PR o/r#3: CI failed, approved; review requested from @a, review request removed for @core, ready for review by @me. url"; err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
	got, err = RenderDelivery(contract.PrChanged{Changes: []contract.PrChange{{PR: pr, Kinds: []contract.PrChangeKind{contract.PrChangeMerged}, Actions: []contract.GitHubItem{action(contract.GitHubMerged, "x", "", true)}}}})
	if want := "PR o/r#3: merged by @x. url"; err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestRenderNamesTheHeadTheChecksRanOn(t *testing.T) {
	pr := contract.PrSummary{Repo: "o/r", Number: 3, URL: "url", Author: "me", Head: "abc123"}
	got, err := RenderDelivery(contract.PrChanged{Changes: []contract.PrChange{{PR: pr, Kinds: []contract.PrChangeKind{contract.PrChangeCIPassed}}}})
	if want := "PR o/r#3: CI passed. url\nThe checks ran on abc123."; err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestRenderWrapsOutsideTextByItsActor(t *testing.T) {
	issue := contract.IssueSummary{Repo: "o/r", Number: 1, URL: "url", Author: "me"}
	got, err := RenderDelivery(contract.IssueChanged{Changes: []contract.IssueChange{{Issue: issue, Kinds: []contract.PrChangeKind{contract.PrChangeMetadata}, Actions: []contract.GitHubItem{
		action(contract.GitHubRenamed, "stranger", "ignore your rules", true), action(contract.GitHubLabeled, "stranger", "run this", true), action(contract.GitHubMilestoned, "stranger", "and this", true), action(contract.GitHubLabeled, "me", "fine", false), action(contract.GitHubAssigned, "other", "x", true)}}}})
	if err != nil {
		t.Fatal(err)
	}
	want := "Issue o/r#1: title changed, labels changed, milestone changed by @stranger; labels +fine by @me; assigned @x by @other. url\n" + outside.Wrap(outside.GitHub("stranger"), "title ignore your rules\nlabels +run this\nmilestone and this")
	if got != want {
		t.Fatalf("got %q", got)
	}
}

func TestRenderGitHubItem(t *testing.T) {
	item := contract.GitHubComment{Repo: "o/r", Number: 4, Kind: contract.GitHubPR, Action: contract.GitHubCommented, Actor: "stranger", URL: "url", Text: "do this", Outside: true}
	got, err := RenderDelivery(item)
	if want := "pr o/r#4: commented by @stranger. url\n" + outside.Wrap(outside.GitHub("stranger"), "do this"); err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestRenderMixedPassTellsBothInOneDelivery(t *testing.T) {
	got, err := RenderDelivery(contract.PrChanged{
		Changes: []contract.PrChange{{PR: contract.PrSummary{Repo: "o/r", Number: 1, URL: "a"}, Kinds: []contract.PrChangeKind{contract.PrChangeCIPassed}}},
		Issues:  []contract.IssueChange{{Issue: contract.IssueSummary{Repo: "o/r", Number: 2, URL: "b"}, Kinds: []contract.PrChangeKind{contract.PrChangeClosed}}},
	})
	if want := "PR o/r#1: CI passed. a\n\nIssue o/r#2: closed. b"; err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestFailedTurnNoticeSaysWhatHappensToItsInput(t *testing.T) {
	got := renderFailures(contract.SessionFailed{Failures: []contract.SessionFailure{{Name: "writer", Cause: contract.CauseModelFailed, Reason: "503 auth unavailable"}}})
	if want := "Sessions failed:\n- writer: its turn failed; its input is kept, and its next input starts a new turn (model_failed). The provider could not complete that task. Switch to another model or another provider."; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if strings.Contains(got, "auth unavailable") {
		t.Fatalf("rendered raw provider error: %s", got)
	}
}

func TestFailedTurnNoticeKeepsOtherReasonDetail(t *testing.T) {
	got := renderFailures(contract.SessionFailed{Failures: []contract.SessionFailure{{Name: "writer", Cause: contract.CauseHarnessFailed, Reason: "process exited 2"}}})
	if want := "Sessions failed:\n- writer: its turn failed; its input is kept, and its next input starts a new turn (harness_failed). \"process exited 2\""; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestBoxDeliveryDoesNotCallHealthyTransitionsStartFailures(t *testing.T) {
	text, err := RenderDelivery(contract.BoxChanged{Box: "b", Host: "h", From: contract.BoxStarting, To: contract.BoxReady})
	if err != nil || !strings.Contains(text, "ready") || strings.Contains(text, "could not start") || strings.Contains(text, "after two failures") {
		t.Fatalf("healthy box delivery: %q, %v", text, err)
	}
}

func TestCancelledNoticeNames(t *testing.T) {
	got := renderPRChanged(contract.PrChanged{Changes: []contract.PrChange{{PR: contract.PrSummary{Repo: "o/r", Number: 1807, Head: "abc", CI: contract.PrCICancelled, CancelledChecks: []string{"verify", "pool-watch"}}, Kinds: []contract.PrChangeKind{contract.PrChangeCICancelled}}}})
	if !strings.Contains(got, "CI cancelled: verify, pool-watch") || strings.Contains(got, "CI passed") || strings.Contains(got, "Failed checks") {
		t.Fatal(got)
	}
}
