package room

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/outside"
)

// modelFailureNotice tells a session why a model_failed turn failed without the provider's raw error.
const modelFailureNotice = "The provider could not complete that task. Switch to another model or another provider."

// RenderDelivery renders the event bodies that may be delivered to a session.
func RenderDelivery(body contract.EventBody) (string, error) {
	switch b := body.(type) {
	case contract.DiscordFilesRetrieved:
		var lines []string
		for _, file := range b.Attachments {
			lines = append(lines, fmt.Sprintf("%q (%d bytes): %s", file.Name, file.Size, file.Status))
		}
		return outside.Wrap(outside.DiscordAttachments(b.Author, b.AuthorID), strings.Join(lines, "\n")), nil
	case contract.DiscordMessage:
		words := b.Text + b.RichContent
		if b.History != "" {
			words = b.History + "\n\n" + b.Author + ": " + words
		}
		text := outside.Wrap(outside.DiscordChannel(b.ChannelName, b.Author), words)
		if b.Owner {
			text = outside.Wrap(outside.Trusted(), b.Text)
			if b.History+b.RichContent != "" {
				text = outside.Wrap(outside.DiscordChannel(b.ChannelName, ""), b.History+b.RichContent) + "\n\n" + text
			}
		}
		if len(b.Attachments) > 0 {
			var attachments []string
			for _, file := range b.Attachments {
				attachments = append(attachments, fmt.Sprintf("%q (%d bytes): %s", file.Name, file.Size, file.Status))
			}
			text += "\n" + outside.Wrap(outside.DiscordAttachments(b.Author, b.AuthorID), "Attachments: "+strings.Join(attachments, ", "))
		}
		return text, nil
	case contract.DiscordMemberJoined:
		return renderDiscordMember("joined", b), nil
	case contract.DiscordMemberLeft:
		return renderDiscordMember("left the server", contract.DiscordMemberJoined(b)), nil
	case contract.DiscordChannelCreated:
		return renderDiscordChannel("created", b), nil
	case contract.DiscordChannelDeleted:
		return renderDiscordChannel("deleted", contract.DiscordChannelCreated(b)), nil
	case contract.DiscordChannelUpdated:
		return renderDiscordChannel("changed ("+strings.Join(b.Changed, ", ")+")", contract.DiscordChannelCreated{Server: b.Server, Channel: b.Channel, Name: b.Name, Kind: b.Kind, Parent: b.Parent, ParentName: b.ParentName}), nil
	case contract.DiscordRoleCreated:
		return renderDiscordRole("created", b), nil
	case contract.DiscordRoleDeleted:
		return renderDiscordRole("deleted", contract.DiscordRoleCreated(b)), nil
	case contract.DiscordRoleUpdated:
		return renderDiscordRole("changed ("+strings.Join(b.Changed, ", ")+")", contract.DiscordRoleCreated{Server: b.Server, Role: b.Role, Name: b.Name}), nil
	case contract.SessionProfileChanged:
		return fmt.Sprintf("Your model is now %s.", b.Profile), nil
	case contract.CouncilChanged:
		if !b.Member {
			return "The owner took you off the council. You're in the crew now, and another member took over your jobs.", nil
		}
		return "You're a member of this room's council. Your perspective: " + b.Perspective, nil
	case contract.VoteAsked:
		perspective := ""
		if len(b.Members) == 1 && b.Members[0].Perspective != "" {
			perspective = " Your perspective: " + b.Members[0].Perspective + "\n\nThat's where you look first. Name any other serious problem you see too."
		}
		return fmt.Sprintf("A vote is being held. Give your answer and your reasons.%s\n\n%s\n\nTry things out where you can instead of only reading. Answer before %s with dyna council answer %s yes|fix|no --reason \"...\". fix means yes, but fix this. fix and no name what breaks. Nobody sees your answer until all are in.", perspective, b.Question, b.Closes.UTC().Format("15:04 UTC"), b.Vote), nil
	case contract.VoteClosed:
		words := map[contract.VoteAnswer]string{contract.VoteYes: "yes", contract.VoteFix: "yes, but fix this", contract.VoteNo: "no", "": "no answer in time"}
		var lines []string
		for _, a := range b.Answers {
			line := a.Name + ": " + words[a.Answer]
			if a.Reason != "" {
				line += ". " + a.Reason
			}
			lines = append(lines, line)
		}
		head := "The vote didn't pass, so nothing changes."
		switch {
		case b.Late:
			head = "A late answer to a closed vote. Treat a problem it names like any other you find while you work."
		case b.Passed:
			head = "The vote passed. For each problem named, fix it or write one line on why it stands. There is no second round."
		}
		return head + "\n\n" + b.Question + "\n\n" + strings.Join(lines, "\n"), nil
	case contract.SessionRenamed:
		var parts []string
		if b.Previous != "" {
			parts = append(parts, fmt.Sprintf("Your name is now %s. Mentions of %s still reach you.", b.Name, b.Previous))
		}
		if b.Goal != "" {
			parts = append(parts, "Your job is now: "+b.Goal)
		}
		return strings.Join(parts, "\n"), nil
	case contract.SessionSizeChanged:
		return fmt.Sprintf("Your box is now size %s. It keeps its current limits until it next stops and holds to the new size from its next start; start a child with a bigger size for a heavy build.", b.Size), nil
	case contract.OpRequested:
		return fmt.Sprintf("%s\nDecide it with op decide, id %s: approve true or false, with a reason when you deny.", b.Card.Body, b.ID), nil
	case contract.PostCreated:
		text := b.Text
		if b.Source != nil {
			text = outside.Wrap(outside.Room(cmp.Or(string(b.Source.RoomName), string(b.Source.Room)), b.Source.SessionName), text)
		} else if b.Hook != "" {
			text = outside.Wrap(outside.Subscription(string(b.Hook)), text)
		}
		if b.Council != "" {
			text = "Said in the feed before this, which you weren't part of:\n" + b.Council + "\n\nThe message to you:\n\n" + text
		}
		if b.Context != "" {
			if b.Spoken {
				return b.Context + "\n\n" + text, nil
			}
			return b.Context + "\n\nRoot's prompt:\n\n" + text, nil
		}
		return text, nil
	case contract.SessionRestarted:
		switch {
		case b.PreviousBox != "":
			return withContinue(fmt.Sprintf("You have a fresh box. The engine kept your session and left box %s on %s. Only pushed work follows; local files, jobs and the virtual desktop did not move. Check your checkout and transcript before repeating anything that might already have run.", b.PreviousBox, b.PreviousHost), b.OpenGoal), nil
		case b.ImageUpdated:
			return withContinue("Your box restarted on a new image. Files under /box and this conversation are kept; anything installed outside /box is gone.", b.OpenGoal), nil
		case b.Refreshed:
			return withContinue("Your box restarted on the current version. Files under /box and this conversation are kept.", b.OpenGoal), nil
		case b.Stopped:
			return withContinue("Your box restarted after it stopped. Files under /box and this conversation are kept; any process that was running in it is gone.", b.OpenGoal), nil
		}
		return withContinue("Your box was recreated after it failed. This conversation is restored, but the old volume is gone: files under /box that you did not push are lost.", b.OpenGoal), nil
	case contract.SessionStarted:
		var parts []string
		if b.Goal != "" {
			parts = append(parts, "Goal: "+b.Goal)
		}
		if b.DoneWhen != "" {
			parts = append(parts, "Done when: "+b.DoneWhen)
		}
		if b.Brief != "" {
			parts = append(parts, b.Brief)
		}
		return strings.Join(parts, "\n\n"), nil
	case contract.GoalSet:
		text := fmt.Sprintf("Goal %s is yours: %s", b.Goal, b.Text)
		if b.DoneWhen != "" {
			text += "\n\nDone when: " + b.DoneWhen
		}
		return text, nil
	case contract.CheckinDue:
		return renderCheckin(b), nil
	case contract.SessionFailed:
		return renderFailures(b), nil
	case contract.SessionClosed:
		var did []string
		if len(b.Handed) > 0 {
			did = append(did, "handed you "+ResponsibilityNames(b.Handed))
		}
		if len(b.Unheld) > 0 {
			did = append(did, "left goals with no holder, because you are root and root holds no goals: "+GoalNames(b.Unheld)+". goal list with your session shows them; goal done ends them and settles their open items")
		}
		for _, fold := range b.Folded {
			did = append(did, fmt.Sprintf("folded its goal %s into your goal %s as item %d, with its open items as subtasks; settle them, or drop item %d if the work is finished", fold.Goal, fold.Into, fold.Item, fold.Item))
		}
		return fmt.Sprintf("Session %s closed and %s.", b.Session, strings.Join(did, " and ")), nil
	case contract.EngineRestarted:
		build, previous := b.Build[:min(12, len(b.Build))], b.PreviousBuild[:min(12, len(b.PreviousBuild))]
		if !b.Clean {
			return fmt.Sprintf("Dyna restarted on build %s after an unclean stop (was %s).", build, previous), nil
		}
		if b.Build != b.PreviousBuild {
			return fmt.Sprintf("Dyna restarted on build %s (was %s); it was down %d s.", build, previous, b.DownMillis/1000), nil
		}
		return fmt.Sprintf("Dyna restarted on build %s; it was down %d s.", build, b.DownMillis/1000), nil
	case contract.AccountFailed:
		return renderAccountFailed(b), nil
	case contract.HostDiskLow:
		return fmt.Sprintf("Host %s is low on disk: %d GiB free, %d GiB wanted. At the floor, new boxes wait and the oldest stopped boxes close. Closing a finished session frees its volume.", b.Host, b.FreeBytes>>30, b.FloorBytes>>30), nil
	case contract.PrOpened:
		if b.Actor == "" {
			return fmt.Sprintf("PR opened: %s", b.URL), nil
		}
		return renderGitHubItem(b.Item()), nil
	case contract.QuestionAnswered:
		return fmt.Sprintf("Question: %s\n\nAnswer: %s", b.Question, b.Answer), nil
	case contract.PrChanged:
		return renderPRChanged(b), nil
	case contract.IssueChanged:
		return strings.Join(issueBlocks(b.Changes), "\n\n"), nil
	case contract.IssueClosedEvent:
		return fmt.Sprintf("Issue %s#%d closed%s. %s", b.Repo, b.Number, by(b.Actor), b.URL), nil
	case contract.PrMergedEvent:
		return fmt.Sprintf("PR %s#%d merged%s. %s", b.Repo, b.Number, by(b.Actor), b.URL), nil
	case contract.PrClosedEvent:
		return fmt.Sprintf("PR %s#%d closed without merging%s. %s", b.Repo, b.Number, by(b.Actor), b.URL), nil
	case contract.IssueOpenedEvent, contract.GitHubComment, contract.GitHubLabel, contract.GitHubMention:
		return renderGitHubItem(b.(interface{ Item() contract.GitHubItem }).Item()), nil
	case contract.CIFinished:
		return fmt.Sprintf("CI on PR %s#%d finished: %s. %s", b.Repo, b.Number, b.Result, b.URL), nil
	case contract.GitMainUpdated:
		return fmt.Sprintf("The default branch of %s moved to %s.", b.Repo, b.Head), nil
	case contract.GitMainCIFinished:
		text := fmt.Sprintf("CI on %s %s at %s finished: %s.", b.Repo, b.Branch, b.Sha, b.Result)
		for _, run := range b.Runs {
			text += fmt.Sprintf("\n%s: %s %s", run.Name, run.Conclusion, run.URL)
		}
		return text, nil
	case contract.NoticePosted:
		return b.Text, nil
	case contract.SessionNotice:
		return b.Text, nil
	case contract.BoxChanged:
		if b.Cause == contract.CauseStartFailed && b.To == contract.BoxStopped {
			return fmt.Sprintf("Your workspace could not start on %s after two failures. Dyna is still retrying. Start error: %s", b.Host, b.Reason), nil
		}
		text := fmt.Sprintf("Workspace %s on %s changed from %s to %s.", b.Box, b.Host, b.From, b.To)
		if b.Reason != "" {
			text += " Reason: " + b.Reason
		}
		return text, nil
	case contract.HookDue:
		return fmt.Sprintf("Subscription %s is due.", b.Subscription), nil
	case contract.HookDigest:
		text := fmt.Sprintf("Subscription %s gathered %d events since its last digest.", b.Subscription, len(b.Events)+b.More)
		for _, event := range b.Events {
			text += "\n\n" + event
		}
		if b.More > 0 {
			text += fmt.Sprintf("\n\n%d more are in the room logs (room log).", b.More)
		}
		return text, nil
	case contract.ToolFailed:
		text := fmt.Sprintf("Tool call %s failed in session %s", b.Tool, b.Session)
		if b.Model != "" {
			text += " (" + b.Model + ")"
		}
		text += "."
		if b.Args != "" {
			text += "\nArguments: " + outside.Wrap(outside.ToolCall(), b.Args)
		}
		return text + "\nError: " + outside.Wrap(outside.ToolResult(), b.Error), nil
	case contract.HookFinished:
		return fmt.Sprintf("Subscription %s finished: %s, exit code %d. Last output:\n%s", b.Subscription, b.Result, b.ExitCode, outside.Wrap(outside.Subscription(string(b.Subscription)), b.Output)), nil
	case contract.ServiceMessage:
		text := b.Text
		if len(b.Data) > 0 && string(b.Data) != "null" {
			if text != "" {
				text += "\n\n"
			}
			text += "data: " + string(b.Data)
		}
		return outside.Wrap(outside.Feed(string(b.Service), b.Author), text), nil
	case contract.ServiceFailure:
		text := fmt.Sprintf("Service %s failed", b.Name)
		if b.Host != "" {
			text += " on " + string(b.Host)
		}
		text += ": " + string(b.Reason)
		if b.Cause != "" {
			text += " (" + string(b.Cause) + ")"
		}
		text += "."
		if b.Detail != "" {
			text += "\n" + outside.Wrap(outside.Service(string(b.Name)), b.Detail)
		}
		return text, nil
	case contract.OpDecided:
		return fmt.Sprintf("Operation %s: %s. %s", b.ID, b.State, b.Decision.Reason), nil
	case contract.OpRan:
		return fmt.Sprintf("Operation %s: %s. %s\n%s", b.ID, b.State, b.Result.Error, b.Result.Output), nil
	case contract.TurnEnded:
		if b.Outcome == contract.TurnFailed {
			if b.Cause == contract.CauseModelFailed {
				return "turn failed: " + modelFailureNotice, nil
			}
			return "turn failed: " + b.Error, nil
		}
		return b.Final, nil
	case contract.ShellJobRunning:
		text := fmt.Sprintf("Your shell job %s has been running for %s.", jobName(b.Job, b.Description), jobTime(b.RanMinutes))
		if b.IdleMinutes != nil {
			text += fmt.Sprintf(" For %s it has written nothing and its processes have used no CPU and read or written nothing: it may be stuck.", jobTime(*b.IdleMinutes))
		}
		switch {
		case b.QuietMinutes == nil:
			text += " It has written no output."
		case b.Tail == "":
			text += fmt.Sprintf(" Last output %s ago.", jobTime(*b.QuietMinutes))
		default:
			text += fmt.Sprintf(" Last output %s ago:\n%s", jobTime(*b.QuietMinutes), b.Tail)
		}
		if b.Processes != "" {
			text += "\nIts processes:\n" + b.Processes
		}
		return text, nil
	case contract.ShellJobEnded:
		result := "has completed"
		if b.End.Code != 0 {
			result = fmt.Sprintf("failed with exit code %d", b.End.Code)
		}
		switch b.End.Kind {
		case contract.ShellJobSignaled:
			result = fmt.Sprintf("ended by a signal (%s)", b.End.Signal)
		case contract.ShellJobStopped:
			result = "was stopped"
		}
		return fmt.Sprintf("Your shell job %s %s. Last output:\n%s", jobName(b.Job, b.Description), result, b.Tail), nil
	default:
		return "", fmt.Errorf("event body %T cannot be delivered to a session", body)
	}
}

var prChangeWords = map[contract.PrChangeKind]string{
	contract.PrChangeCIFailed:         "CI failed",
	contract.PrChangeCICancelled:      "CI cancelled",
	contract.PrChangeCIPassed:         "CI passed",
	contract.PrChangeChangesRequested: "changes requested",
	contract.PrChangeApproved:         "approved",
	contract.PrChangeConflict:         "conflicts with its base",
	contract.PrChangeMerged:           "merged",
	contract.PrChangeClosed:           "closed without merging",
	contract.PrChangeComment:          "new comments",
	contract.PrChangePushed:           "pushed",
}

var issueChangeWords = map[contract.PrChangeKind]string{
	contract.PrChangeClosed:  "closed",
	contract.PrChangeComment: "new comments",
}

// renderAccountFailed asks the root to get the owner to sign an account in again, with what the proxy read and how long it serves.
func renderAccountFailed(b contract.AccountFailed) string {
	name := cmp.Or(b.Name, "Account "+string(b.AccountID))
	text := name + " needs a new sign-in"
	if failure := b.RenewalError; failure != nil {
		text += ": its renewal was refused"
		if failure.At != nil {
			text += " at " + failure.At.UTC().Format("Jan 2 15:04 UTC")
		}
		text += " (" + cmp.Or(failure.Code, "unknown error")
		if failure.HTTPStatus != 0 {
			text += fmt.Sprintf(", HTTP %d", failure.HTTPStatus)
		}
		text += ")"
	}
	if b.SignInBy != nil {
		text += ". It still serves until " + b.SignInBy.UTC().Format("Jan 2 15:04 UTC") + ", then its sessions move to other accounts."
	} else {
		text += ". It no longer serves; its sessions use other accounts."
	}
	return text + " Tell the owner to sign it in again in Settings > Accounts. Dyna says this once, until the account serves again."
}

func by(actor string) string {
	if actor == "" {
		return ""
	}
	return " by @" + actor
}

// renderGitHubItem shows one feed item to whoever subscribed to it, with what an outside actor wrote wrapped.
func renderGitHubItem(item contract.GitHubItem) string {
	said, wrapped := actionParts([]contract.GitHubItem{item}, nil)
	lines := []string{fmt.Sprintf("%s %s#%d: %s. %s", item.Kind, item.Repo, item.Number, strings.Join(said, "; "), item.URL)}
	lines = append(lines, wrapped...)
	if item.Text != "" {
		origin := outside.Trusted()
		if item.Outside {
			origin = outside.GitHub(item.Actor)
		}
		lines = append(lines, outside.Wrap(origin, item.Text))
	}
	return strings.Join(lines, "\n")
}

// actionWords states an action in a few words. text is the part of them an outside actor wrote, which the caller wraps.
func actionWords(item contract.GitHubItem) (said, text string) {
	switch item.Action {
	case contract.GitHubLabeled:
		return "labels +" + item.Detail, "labels +" + item.Detail
	case contract.GitHubUnlabeled:
		return "labels -" + item.Detail, "labels -" + item.Detail
	case contract.GitHubMilestoned:
		return "milestone " + item.Detail, "milestone " + item.Detail
	case contract.GitHubRenamed:
		return "title " + item.Detail, "title " + item.Detail
	case contract.GitHubDemilestoned:
		return "milestone removed", ""
	case contract.GitHubAssigned:
		return "assigned @" + item.Detail, ""
	case contract.GitHubUnassigned:
		return "unassigned @" + item.Detail, ""
	case contract.GitHubReviewRequested:
		return "review requested from @" + item.Detail, ""
	case contract.GitHubReviewRequestRemoved:
		return "review request removed for @" + item.Detail, ""
	case contract.GitHubEdited:
		return "body edited", ""
	case contract.GitHubReopened:
		return "reopened", ""
	case contract.GitHubConvertedToDraft:
		return "now a draft", ""
	case contract.GitHubReadyForReview:
		return "ready for review", ""
	}
	return string(item.Action), ""
}

// actionParts states actions in order, a run by one actor as one part, so each reads with who did it. Text by anyone but the
// owner's account goes in wrapped instead, and the part only names what moved.
func actionParts(actions []contract.GitHubItem, words map[contract.PrChangeKind]string) (said, wrapped []string) {
	for start := 0; start < len(actions); {
		actor := actions[start].Actor
		var parts, text []string
		end := start
		for ; end < len(actions) && actions[end].Actor == actor; end++ {
			item := actions[end]
			word, free := actionWords(item)
			if told, ok := words[contract.PrChangeKind(item.Action)]; ok {
				word = told
			}
			if free != "" && item.Outside {
				word = strings.SplitN(free, " ", 2)[0] + " changed"
				text = append(text, free)
			}
			if !slices.Contains(parts, word) {
				parts = append(parts, word)
			}
		}
		said = append(said, strings.Join(parts, ", ")+by(actor))
		if len(text) > 0 {
			wrapped = append(wrapped, outside.Wrap(outside.GitHub(actor), strings.Join(text, "\n")))
		}
		start = end
	}
	return said, wrapped
}

// changeHead states one item's changes in a line of facts, with any outside text wrapped beneath it. A merge or a close that
// has an action reads from that action, which knows who did it.
func changeHead(noun string, repo contract.RepoName, number int, url string, words map[contract.PrChangeKind]string, kinds []contract.PrChangeKind, actions []contract.GitHubItem) []string {
	said := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		acted := slices.ContainsFunc(actions, func(item contract.GitHubItem) bool { return string(item.Action) == string(kind) })
		if kind != contract.PrChangeMetadata && !acted {
			said = append(said, words[kind])
		}
	}
	parts := []string{}
	if len(said) > 0 {
		parts = append(parts, strings.Join(said, ", "))
	}
	acts, text := actionParts(actions, words)
	parts = append(parts, acts...)
	return append([]string{fmt.Sprintf("%s %s#%d: %s. %s", noun, repo, number, strings.Join(parts, "; "), url)}, text...)
}

// commentLines shows comments, wrapping those by anyone but the owner's account.
func commentLines(comments []contract.PrComment, more int) []string {
	var lines []string
	for _, comment := range comments {
		origin := outside.Trusted()
		if comment.Outside {
			origin = outside.GitHub(comment.Author)
		}
		lines = append(lines, fmt.Sprintf("Comment by @%s, %s:\n%s", comment.Author, comment.URL, outside.Wrap(origin, comment.Body)))
	}
	if more > 0 {
		lines = append(lines, fmt.Sprintf("%d more comments on GitHub.", more))
	}
	return lines
}

// renderPRChanged leaves out titles, which an outside author writes, unless one changed, and wraps what it must carry.
func renderPRChanged(b contract.PrChanged) string {
	var blocks []string
	for _, change := range b.Changes {
		if len(change.Kinds) == 0 {
			continue
		}
		lines := changeHead("PR", change.PR.Repo, change.PR.Number, change.PR.URL, prChangeWords, change.Kinds, change.Actions)
		if change.PR.Head != "" && slices.ContainsFunc(change.Kinds, func(kind contract.PrChangeKind) bool {
			return kind == contract.PrChangeCICancelled || kind == contract.PrChangeCIFailed || kind == contract.PrChangeCIPassed
		}) {
			lines = append(lines, "The checks ran on "+change.PR.Head+".")
		}
		checkOrigin := outside.Trusted()
		if change.Outside {
			checkOrigin = outside.GitHub(change.PR.Author)
		}
		if len(change.PR.CancelledChecks) > 0 {
			lines = append(lines, "CI cancelled: "+outside.Wrap(checkOrigin, strings.Join(change.PR.CancelledChecks, ", ")))
		}
		if len(change.FailedChecks) > 0 {
			lines = append(lines, "Failed checks: "+outside.Wrap(checkOrigin, strings.Join(change.FailedChecks, ", ")))
		}
		if push := change.Push; push != nil {
			lines = append(lines, fmt.Sprintf("Head moved %s -> %s.", push.Before, push.After))
		}
		lines = append(lines, commentLines(change.Comments, change.MoreComments)...)
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	return strings.Join(append(blocks, issueBlocks(b.Issues)...), "\n\n")
}

func issueBlocks(changes []contract.IssueChange) []string {
	var blocks []string
	for _, change := range changes {
		if len(change.Kinds) == 0 {
			continue
		}
		issue := change.Issue
		lines := changeHead("Issue", issue.Repo, issue.Number, issue.URL, issueChangeWords, change.Kinds, change.Actions)
		blocks = append(blocks, strings.Join(append(lines, commentLines(change.Comments, change.MoreComments)...), "\n"))
	}
	return blocks
}

// renderCheckin shows one line per session. Goal text is the sessions' own words, so it stays on one quoted line.
func renderCheckin(b contract.CheckinDue) string {
	lines := []string{"Check-in: these sessions hold open goals and nothing is moving them."}
	for i, child := range b.Children {
		if i == CheckinRows {
			lines = append(lines, fmt.Sprintf("%d more: session list", len(b.Children)-i))
			break
		}
		name := child.Name
		if child.Parent != "" {
			name += " (under " + child.Parent + ")"
		}
		line := fmt.Sprintf("- %s: %s for %s", name, child.State, roundMinutes(child.Idle))
		if child.Reason != "" {
			line += ", " + child.Reason
		}
		if child.Silent {
			line += ", last turn ended with no reply"
		}
		if child.Asking {
			line += ", has an open question for the owner"
		}
		line += fmt.Sprintf(". %s %q", child.Goal, clip(child.Text, 100))
		if child.Open > 0 {
			line += fmt.Sprintf(", %d open items", child.Open)
		}
		lines = append(lines, line)
	}
	lines = append(lines, "Quoted text is the sessions' own words. Progress on the goal clears the stall; a stall that stays goes up the tree.")
	return strings.Join(lines, "\n")
}

// renderFailures states what broke. A failed turn keeps its input, so the session needs a new start, not the same words.
func renderFailures(b contract.SessionFailed) string {
	lines := []string{"Sessions failed:"}
	boxes := false
	for _, failure := range b.Failures {
		name := failure.Name
		if failure.Parent != "" {
			name += " (under " + failure.Parent + ")"
		}
		line := "- " + name
		if failure.Box != "" {
			boxes = true
			line += " [" + string(failure.Session) + "]: box"
			if failure.BoxID != "" {
				line += " " + string(failure.BoxID)
			}
			if failure.Host != "" {
				line += " on " + string(failure.Host)
			}
			if failure.Box == contract.BoxLost {
				line += " is lost; the engine is trying to recover it"
			} else {
				line += " failed"
			}
		} else {
			line += ": its turn failed; its input is kept, and its next input starts a new turn"
		}
		if failure.Cause != "" {
			line += " (" + string(failure.Cause) + ")"
		}
		if failure.Box == "" && failure.Cause == contract.CauseModelFailed {
			line += ". " + modelFailureNotice
		} else if failure.Box == "" && failure.Reason != "" {
			line += fmt.Sprintf(". %q", clip(failure.Reason, 200))
		}
		lines = append(lines, line)
	}
	if boxes {
		lines = append(lines, "Room root: check session list and host list. Protect unpushed work; ask the owner for help if safe recovery needs access you lack. If the old box can be stopped safely, session replace_box starts a fresh checkout on another host. Local changes, jobs and the desktop do not move.")
	}
	return strings.Join(lines, "\n")
}

func roundMinutes(d contract.DurationMS) string {
	minutes := int64(d) / 60000
	if minutes < 120 {
		return fmt.Sprintf("%dm", minutes)
	}
	return fmt.Sprintf("%dh", minutes/60)
}

// clip folds text to one line of at most n characters.
func clip(text string, n int) string {
	runes := []rune(strings.Join(strings.Fields(text), " "))
	if len(runes) > n {
		return string(runes[:n-1]) + "…"
	}
	return string(runes)
}

// Deliverable says whether a session can be told about an event of this type. An unknown type, or one
// that is never stored or never rendered, is not deliverable.
func Deliverable(kind contract.EventType) bool {
	body, err := contract.DecodeEventBody(kind, []byte("{}"))
	if err != nil {
		return false
	}
	_, err = RenderDelivery(body)
	return err == nil
}

func jobName(job contract.ShellJobID, description string) string {
	if description != "" {
		return "'" + description + "'"
	}
	return string(job)
}

// jobTime words a whole number of minutes.
func jobTime(minutes int) string {
	unit := func(n int, name string) string {
		if n == 1 {
			return "1 " + name
		}
		return fmt.Sprintf("%d %ss", n, name)
	}
	switch hours, rest := minutes/60, minutes%60; {
	case minutes < 1:
		return "under a minute"
	case hours == 0:
		return unit(rest, "minute")
	case rest == 0:
		return unit(hours, "hour")
	default:
		return unit(hours, "hour") + " " + unit(rest, "minute")
	}
}

// Server events state their facts and IDs, and put every name, which a member or an admin chose, in outside text.

func renderDiscordMember(verb string, b contract.DiscordMemberJoined) string {
	who := "member"
	if b.Bot {
		who = "bot"
	}
	return fmt.Sprintf("Discord server %s: %s %s %s; the account was created %s.\n", b.Server, who, b.User, verb, b.Created.Format("2006-01-02")) +
		outside.Wrap(outside.DiscordServer(b.Server), "name: "+b.Name)
}

var discordChannelKinds = map[int]string{0: "text channel", 2: "voice channel", 4: "category", 5: "announcement channel", 13: "stage channel", 15: "forum channel", 16: "media channel"}

func renderDiscordChannel(verb string, b contract.DiscordChannelCreated) string {
	kind, known := discordChannelKinds[b.Kind]
	if !known {
		kind = fmt.Sprintf("channel of type %d", b.Kind)
	}
	text, names := fmt.Sprintf("Discord server %s: %s %s %s", b.Server, kind, b.Channel, verb), "name: "+b.Name
	if b.Parent != "" {
		text += ", in category " + b.Parent
		names += "\ncategory: " + b.ParentName
	}
	return text + ".\n" + outside.Wrap(outside.DiscordServer(b.Server), names)
}

func renderDiscordRole(verb string, b contract.DiscordRoleCreated) string {
	return fmt.Sprintf("Discord server %s: role %s %s.\n", b.Server, b.Role, verb) +
		outside.Wrap(outside.DiscordServer(b.Server), "name: "+b.Name)
}
