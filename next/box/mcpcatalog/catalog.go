package mcpcatalog

import "encoding/json"

// Server is one independently discovered catalog. Pass an empty server while
// it loads. Do not include transport settings, credentials or other scopes.
type Server struct {
	// Binding is an opaque, non-secret identity from the engine. It must change
	// on rebinding, even if the new server advertises the exact same catalog.
	Binding   string     `json:"binding,omitempty"`
	Name      string     `json:"name"`
	Tools     []Tool     `json:"tools,omitempty"`
	Resources []Resource `json:"resources,omitempty"`
}

type Tool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
}

// Resource represents one advertised URI, including each file in a skill.
// Skill also projects extension-declared files with non-skill URI schemes.
type Resource struct {
	URI              string `json:"uri"`
	Name             string `json:"name,omitempty"`
	Description      string `json:"description,omitempty"`
	Size             uint64 `json:"size,omitempty"`
	MIMEType         string `json:"mimeType,omitempty"`
	Skill            bool   `json:"skill,omitempty"`
	SkillName        string `json:"skillName,omitempty"`
	SkillDescription string `json:"skillDescription,omitempty"`
}
