package compute

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/inproc"

	"github.com/resident-labs/dyna/contract"
)

// The checkout's sections are the ones a PiG session in the box builds, word for word: its AGENTS.md chain, the box's skills
// and its folder.
func TestContextIsWhatAPiGSessionInTheBoxShows(t *testing.T) {
	s, a, _ := newServer(t)
	root := t.TempDir()
	s.AgentDir, s.Dir = filepath.Join(root, "pi"), filepath.Join(root, "work", "repo")
	files := map[string]string{
		"pi/AGENTS.md":                 "Owner rules.",
		"work/AGENTS.md":               "Room rules.",
		"work/repo/AGENTS.md":          "Repo rules.",
		"pi/skills/deploy/SKILL.md":    "---\nname: deploy\ndescription: Ship it <safely> & \"fast\"\n---\nSteps.",
		"pi/skills/hidden/SKILL.md":    "---\nname: hidden\ndescription: Not for the model\ndisable-model-invocation: true\n---\nSteps.",
		"work/repo/src/placeholder.go": "package src",
	}
	for name, text := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s.Handle(context.Background(), contract.ComputeCall{ID: "c1", Workspace: "w1", Turn: "turn_a", Context: true})
	answer := a.wait(t, "c1")
	if answer.Error != nil || len(answer.Context) != 3 {
		t.Fatalf("answer %+v", answer)
	}
	// PiG's own prompt for a session in the checkout, from its own loader.
	empty := ""
	loader := coding.NewDefaultResourceLoader(coding.DefaultResourceLoaderOptions{CWD: s.Dir, AgentDir: s.AgentDir, NoExtensions: true, SystemPrompt: &empty, AppendSystemPrompt: []string{}})
	defer loader.Close()
	if err := loader.Reload(); err != nil {
		t.Fatal(err)
	}
	options := extension.BuildSystemPromptOptions{SelectedTools: []string{"read", "bash"}, Cwd: s.Dir}
	for _, f := range loader.GetAgentsFiles().AgentsFiles {
		options.ContextFiles = append(options.ContextFiles, extension.SystemPromptContextFile{Path: f.Path, Content: f.Content})
	}
	for _, skill := range loader.GetSkills().Skills {
		options.Skills = append(options.Skills, extension.SystemPromptSkill{Name: skill.Name, Description: skill.Description, FilePath: skill.FilePath, BaseDir: skill.BaseDir, DisableModelInvocation: skill.DisableModelInvocation})
	}
	prompt, err := inproc.RenderSystemPrompt(options)
	if err != nil {
		t.Fatal(err)
	}
	for _, section := range answer.Context {
		wrapped := "<" + string(section.Key) + ">\n" + section.Text + "\n</" + string(section.Key) + ">"
		if section.Text == "" || !strings.Contains(prompt, wrapped) {
			t.Errorf("%s is not PiG's:\n%s\n--- PiG ---\n%s", section.Key, wrapped, prompt)
		}
	}
	project, skills := answer.Context[0].Text, answer.Context[1].Text
	if !strings.Contains(project, "Owner rules.") || !strings.Contains(project, "Room rules.") || !strings.Contains(project, "Repo rules.") || !strings.Contains(skills, "Ship it &lt;safely&gt;") || strings.Contains(skills, "hidden") || answer.Context[2].Text != s.Dir {
		t.Fatalf("sections %+v", answer.Context)
	}
}

func TestRoomToolsAreASectionOfTheirOwn(t *testing.T) {
	s, a, _ := newServer(t)
	s.AgentDir, s.Dir = t.TempDir(), t.TempDir()
	tools := make([]string, roomToolsShown+2)
	for i := range tools {
		tools[i] = fmt.Sprintf("tool%02d", i)
	}
	s.RoomTools = func() []string { return tools }
	s.Handle(context.Background(), contract.ComputeCall{ID: "c1", Workspace: "w1", Turn: "turn_a", Context: true})
	sections := a.wait(t, "c1").Context
	last := sections[len(sections)-1]
	if last.Key != contract.ContextRoomTools || !strings.Contains(last.Text, "dyna mcp invoke") || !strings.Contains(last.Text, "tool00") || strings.Contains(last.Text, tools[roomToolsShown]) || !strings.HasSuffix(last.Text, "and 2 more.") {
		t.Fatalf("%+v", last)
	}
}
