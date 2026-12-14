package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/skills"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

var skillDir = box.WorkspaceLayout{Home: "/box"}.Skills()

// A complete read matches the installed source exactly. This excludes range
// fragments, truncation notices, edits in compute and arbitrary SKILL.md files.
func (s *Service) rememberSkill(ctx context.Context, c private.Conversation, req contract.ToolRequest, result contract.ToolResult) error {
	if result.IsError || result.Error != "" || len(result.Content) != 1 || result.Content[0].Type != "text" {
		return nil
	}
	var args struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(req.Args, &args) != nil || !strings.HasSuffix(args.Path, "/"+skills.File) {
		return nil
	}
	name := filepath.Base(filepath.Dir(args.Path))
	if args.Path != filepath.Join(skillDir, name, skills.File) {
		return nil
	}
	session, err := s.store.Session(ctx, c.Session)
	if err != nil {
		return err
	}
	texts, err := s.addons.SkillTexts(session.Room, session.Root, []string{name})
	if err != nil {
		return err
	}
	if data := texts[name]; len(data) > 0 && string(data) == result.Content[0].Text {
		return s.store.RememberSkill(ctx, c, req.Turn, name)
	}
	return nil
}

// RestoreSkills is the runtime's compaction boundary, including idle compaction.
func (s *Service) RestoreSkills(ctx context.Context, c private.Conversation) ([]contract.ContextSection, *contract.Error) {
	if c.Agent != "" {
		return nil, forbidden()
	}
	return s.loadedSkills(ctx, c, true)
}

func (s *Service) loadedSkills(ctx context.Context, c private.Conversation, compact bool) ([]contract.ContextSection, *contract.Error) {
	names, err := s.store.LoadedSkills(ctx, c, compact)
	if err != nil {
		return nil, conversationProblem(err)
	}
	if len(names) == 0 {
		return nil, nil
	}
	session, err := s.store.Session(ctx, c.Session)
	if err != nil {
		return nil, failure(err)
	}
	texts, err := s.addons.SkillTexts(session.Room, session.Root, names)
	if err != nil {
		return nil, failure(err)
	}
	var parts []string
	for _, name := range names {
		if data := texts[name]; len(data) > 0 {
			parts = append(parts, fmt.Sprintf("<skill path=%q>\n%s\n</skill>", filepath.Join(skillDir, name, skills.File), data))
		}
	}
	if len(parts) == 0 {
		return nil, nil
	}
	return []contract.ContextSection{{Key: contract.ContextLoadedSkills, Text: strings.Join(parts, "\n\n")}}, nil
}
