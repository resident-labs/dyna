package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/box/visual"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
	"github.com/spf13/cobra"
)

func postCommand(getClient func() client) *cobra.Command {
	var postRoom, htmlPath, update, visualReply, replyTo, clientID, homeFlag, forward string
	var allowNet, endTurn, asJSON bool
	var mentions, paths []string
	postCmd := &cobra.Command{
		Use:     "post [TEXT]",
		Long:    "Post text, attach files or send a visual card. Pass TEXT as an argument, pass '-' to read stdin, or pipe stdin when TEXT is omitted. Pass --mention NAME to deliver to a session; writing @name in TEXT only links the name and does not notify a session.",
		Example: `  dyna post --room myroom --mention reviewer "Please review this branch"`,
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			text, _, err := readArgOrStdin(cmd, args, 0)
			if err != nil {
				return err
			}
			home, err := parseHomeFlag(homeFlag)
			if err != nil {
				return err
			}
			c := getClient()
			upload := func(ctx context.Context, path string) (contract.Attachment, error) {
				return c.Upload(ctx, contract.RoomID(postRoom), path)
			}
			request, checks, err := (post.Preparer{Upload: upload, Render: visual.Preview}).Prepare(cmd.Context(), tools.PostInput{
				Room:         contract.RoomID(postRoom),
				Text:         text,
				Mentions:     mentions,
				Home:         home,
				ReplyTo:      contract.EventID(replyTo),
				ClientID:     clientID,
				Paths:        paths,
				HTML:         htmlPath,
				AllowNet:     allowNet,
				VisualUpdate: contract.EventID(update),
				VisualReply:  contract.EventID(visualReply),
				Forward:      contract.EventID(forward),
				EndTurn:      endTurn,
			})
			if err != nil {
				return err
			}
			if !asJSON {
				printVisualChecks(cmd.ErrOrStderr(), checks)
			}
			request.EndTurn = endTurn
			request.ToolCallID = os.Getenv(contract.ToolCallIDEnv)
			r, err := c.Post(cmd.Context(), request)
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
					contract.PostResponse
					Checks []contract.VisualCheck `json:"checks,omitempty"`
				}{r, checks})
			}
			if _, err = fmt.Fprintln(cmd.OutOrStdout(), r.Event); err != nil {
				return err
			}
			if len(request.Mentions) == 0 && request.Room == "" && postScope(cmd) == scopeBox && looksLikeMention(request.Text) {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), postNoMentionNote)
			}
			return nil
		},
	}
	postCmd.Flags().StringVar(&htmlPath, "html", "", "Attach an HTML visual card")
	postCmd.Flags().StringVar(&update, "update", "", "Add a version to a visual post")
	postCmd.Flags().StringVar(&visualReply, "visual-reply", "", "Visual post version this post answers")
	postCmd.Flags().BoolVar(&allowNet, "allow-net", false, "Allow HTTPS resources in the visual")
	postCmd.Flags().StringArrayVar(&paths, "attach", nil, "Attach a file (repeatable)")
	postCmd.Flags().StringVar(&forward, "forward", "", "Forward a post by ID, with TEXT as your note (may be empty)")
	postCmd.Flags().StringVar(&postRoom, "room", "", "Room ID or name (default: yours)")
	postCmd.Flags().StringSliceVar(&mentions, "mention", nil, "Session recipients to notify (repeatable or comma-separated; @name in TEXT alone does not notify)")
	postCmd.Flags().StringVar(&homeFlag, "home", "", "Conversation target: feed, dm, dm:<session>, or JSON {\"kind\":\"dm\"}")
	postCmd.Flags().StringVar(&replyTo, "reply-to", "", "Post event ID this post replies to")
	postCmd.Flags().StringVar(&clientID, "client-id", "", "Retry key (at most 64 characters)")
	postCmd.Flags().BoolVar(&endTurn, "end-turn", false, "End the turn on this post; unavailable for cross-room posts")
	postCmd.Flags().BoolVar(&asJSON, "json", false, "Print the full response as JSON")
	return postCmd
}

const postNoMentionNote = `Note: --mention was omitted on this command. @name in text does not notify a session. Use dyna post --mention NAME "..." to address a session.`

func postScope(cmd *cobra.Command) cliScope {
	socket := defaultSocket()
	if f := cmd.Flags().Lookup("socket"); f != nil && f.Changed {
		socket = f.Value.String()
	}
	return detectCLIScope(socket)
}

// looksLikeMention reports whether text contains an unescaped @name outside backtick code spans,
// matching web/src/lib/mentions.ts token boundaries and skipping scoped package names like @scope/pkg.
func looksLikeMention(text string) bool {
	code := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '`' {
			end := i
			for end < len(text) && text[end] == '`' {
				end++
			}
			n := end - i
			switch code {
			case 0:
				code = n
			case n:
				code = 0
			}
			i = end - 1
			continue
		}
		if code != 0 {
			continue
		}
		if text[i] == '\\' && i+1 < len(text) && text[i+1] == '@' {
			i++
			continue
		}
		if text[i] != '@' {
			continue
		}
		if i > 0 {
			switch text[i-1] {
			case ' ', '\t', '\n', '\r', '(':
			default:
				continue
			}
		}
		if i+1 >= len(text) || !isMentionStart(text[i+1]) {
			continue
		}
		end := i + 1
		for end < len(text) && isMentionChar(text[end]) {
			end++
		}
		if end < len(text) && (text[end] == '/' || text[end] == '@') {
			continue
		}
		return true
	}
	return false
}

func isMentionStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isMentionChar(b byte) bool {
	return isMentionStart(b) || b == '.' || b == '_' || b == ':' || b == '-'
}
