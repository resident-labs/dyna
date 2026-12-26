package contract

import "strings"

// ExecTool is codemode's tool, which takes the place of bash and job for a profile with codemode on.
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
	head, rest, _ := strings.Cut(prompt, "# Tools and files\n\n")
	_, tail, found := strings.Cut(rest, "\n\nIf a skill seems relevant")
	if !found {
		return prompt
	}
	return head + "# Tools and files\n\n" + execTools + "\n\nIf a skill seems relevant" + tail
}
