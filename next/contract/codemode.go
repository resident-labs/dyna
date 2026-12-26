package contract

import "strings"

// ExecTool is codemode's tool, which takes the place of bash and job for a profile with codemode on. A workflow agent has no job.
const ExecTool = "exec"

const execTools = `Your main tools are read, write, edit, todo and exec. Everything else, shell commands included, is a function inside exec.

` + "```" + `
tools   bash  job  read  write  edit
dyna    session  post  question  pr  issue  search  workflow
        skill  mcp  image  subscription  transcript  visual  web
mcp     this room's MCP servers, as mcp.SERVER.TOOL
` + "```" + `

` + "`dyna.pr.open({...})` does what `dyna pr open` does. Where this prompt or a skill names a `dyna` command, call the function. `dyna.web({ query })` searches the web, and `gh -R owner/repo` in `tools.bash` reaches GitHub. To find more, filter `ALL_TOOLS` inside a script."

// ExecPrompt is a session's prompt for an agent that has exec: the start of "Tools and files", which names the tools, is
// replaced. The program that serves the tools applies it, so the prompt changes when they do.
func ExecPrompt(prompt string) string {
	return replaceTools(prompt, execTools, "\n\nIf a skill seems relevant")
}

const execAgentTools = `Your main tools are read, write, edit and exec. Shell commands and Dyna's own are functions inside exec.

` + "```" + `
tools   bash  read  write  edit  grep  find  ls
dyna    post, and what only reads, such as web  search  history  pr  issue
mcp     the room's shared MCP servers, as mcp.SERVER.TOOL
` + "```" + `

` + "`dyna.web({ query })` searches the web, and `gh -R owner/repo` in `tools.bash` reads GitHub. To find more, filter `ALL_TOOLS` inside a script."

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
