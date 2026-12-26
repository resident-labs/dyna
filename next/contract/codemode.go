package contract

import (
	"cmp"
	"encoding/json"
	"strings"
)

// ExecTool is codemode's tool, which takes the place of bash and job for a profile with codemode on. A workflow agent has no job.
const ExecTool = "exec"

// ExecCommand gives an exec call of a shell command as the arguments of the bash call it runs as. A script gives none.
func ExecCommand(raw json.RawMessage) (json.RawMessage, bool) {
	var args struct {
		Command, Cmd, Title, Description, Host, Cwd string
		Timeout                                     int
	}
	if json.Unmarshal(raw, &args) != nil || strings.TrimSpace(args.Command+args.Cmd) == "" {
		return nil, false
	}
	bash, err := json.Marshal(struct {
		Command     string `json:"command"`
		Description string `json:"description,omitempty"`
		Host        string `json:"host,omitempty"`
		Cwd         string `json:"cwd,omitempty"`
		Timeout     int    `json:"timeout,omitempty"`
	}{cmp.Or(args.Command, args.Cmd), cmp.Or(args.Title, args.Description), args.Host, args.Cwd, args.Timeout})
	return bash, err == nil
}

const execTools = `Your main tools are read, write, edit, todo and exec. Give exec ` + "`command`" + ` for one shell command. Everything else is a function in its ` + "`code`" + `.

` + "```" + `
tools   bash  job  read  write  edit
dyna    session  post  question  pr  issue  search  workflow
        skill  mcp  image  subscription  transcript  visual  web
mcp     this room's MCP servers, as mcp.SERVER.TOOL
` + "```" + `

` + "`dyna.pr.open({...})` does what `dyna pr open` does. Where this prompt or a skill names a `dyna` command, call the function. `dyna.web({ query })` searches the web, and the command `gh -R owner/repo` reaches GitHub. To find more, filter `ALL_TOOLS` in a script."

// ExecPrompt is a session's prompt for an agent that has exec: the start of "Tools and files", which names the tools, is
// replaced. The program that serves the tools applies it, so the prompt changes when they do.
func ExecPrompt(prompt string) string {
	return replaceTools(prompt, execTools, "\n\nIf a skill seems relevant")
}

const execAgentTools = `Your main tools are read, write, edit and exec. Give exec ` + "`command`" + ` for one shell command. Everything else is a function in its ` + "`code`" + `.

` + "```" + `
tools   bash  read  write  edit  grep  find  ls
dyna    post, and what only reads, such as web  search  history  pr  issue
mcp     the room's shared MCP servers, as mcp.SERVER.TOOL
` + "```" + `

` + "`dyna.web({ query })` searches the web, and the command `gh -R owner/repo` reads GitHub. To find more, filter `ALL_TOOLS` in a script."

// ExecAgentPrompt is the same for a workflow agent.
func ExecAgentPrompt(prompt string) string {
	return replaceTools(prompt, execAgentTools, "\n\nExchange files with the room")
}

// replaceTools puts text in place of the start of "Tools and files", up to next.
func replaceTools(prompt, text, next string) string {
	head, rest, _ := strings.Cut(prompt, "# Tools and files\n\n")
	_, tail, found := strings.Cut(rest, next)
	if !found {
		return prompt
	}
	return head + "# Tools and files\n\n" + text + next + tail
}
