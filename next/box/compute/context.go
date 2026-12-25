package compute

import (
	"context"
	"fmt"
	"strings"

	"github.com/MichaelKinsy/PiG/coding"

	"github.com/resident-labs/dyna/contract"
)

var skillEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")

// promptContext reads the prompt sections a PiG session in dir would build from the box: the AGENTS.md files from dir up and
// in agentDir, the skills agentDir and its packages hold, and dir itself. Each section's text is PiG's, so a runtime's PiG
// that takes them as host sections shows what a session in the box shows. A section with nothing in it is empty.
func promptContext(ctx context.Context, agentDir, dir string) ([]contract.ContextSection, error) {
	empty := ""
	loader := coding.NewDefaultResourceLoader(coding.DefaultResourceLoaderOptions{CWD: dir, AgentDir: agentDir, NoExtensions: true, NoPromptTemplates: true, NoThemes: true, SystemPrompt: &empty, AppendSystemPrompt: []string{}})
	defer loader.Close()
	if err := loader.ReloadWith(ctx); err != nil {
		return nil, err
	}
	var project, skills string
	if files := loader.GetAgentsFiles().AgentsFiles; len(files) > 0 {
		parts := []string{"Project-specific instructions and guidelines:"}
		for _, f := range files {
			parts = append(parts, `<project_instructions path="`+f.Path+`">`+"\n"+f.Content+"\n</project_instructions>")
		}
		project = strings.Join(parts, "\n\n")
	}
	var listed []string
	for _, skill := range loader.GetSkills().Skills {
		if !skill.DisableModelInvocation {
			listed = append(listed, "  <skill>", "    <name>"+skillEscaper.Replace(skill.Name)+"</name>", "    <description>"+skillEscaper.Replace(skill.Description)+"</description>", "    <location>"+skillEscaper.Replace(skill.FilePath)+"</location>", "  </skill>")
		}
	}
	if len(listed) > 0 {
		skills = strings.Join(append([]string{"The following skills provide specialized instructions for specific tasks.", "Use the read tool to load a skill's file when the task matches its description.", "Resolve relative paths against the skill's directory (parent of SKILL.md). Use absolute paths in tool calls.", "", "<available_skills>"}, append(listed, "</available_skills>")...), "\n")
	}
	return []contract.ContextSection{{Key: contract.ContextProject, Text: project}, {Key: contract.ContextSkills, Text: skills}, {Key: contract.ContextCwd, Text: dir}}, nil
}

// roomToolsShown keeps the list to a few lines.
const roomToolsShown = 30

// roomToolsText is a section of its own, so a tool added later changes only it and never the start of the prompt.
func roomToolsText(tools []string) string {
	more := ""
	if n := len(tools) - roomToolsShown; n > 0 {
		tools, more = tools[:roomToolsShown], fmt.Sprintf(", and %d more", n)
	}
	return "Use `dyna mcp invoke --server SERVER --tool TOOL '{}'` for these SERVER/TOOL pairs: " + strings.Join(tools, ", ") + more + "."
}
