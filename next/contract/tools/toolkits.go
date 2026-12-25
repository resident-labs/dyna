package tools

// Toolkit describes the MCP annotations shared by all actions in an area.
// Registration-only exposure follows T3 Code McpToolAccess.ts at 15fe283 (MIT).
type Toolkit struct {
	Name        string
	Title       string
	Destructive bool
	Idempotent  bool
	OpenWorld   bool
	// Description opens the tool's description, before each action's help: what every action shares.
	Description string
	// Fields describes, by JSON name, the fields several of the tool's actions take, once. A field's own desc tag wins.
	Fields map[string]string
}

var toolkits = map[string]Toolkit{
	"owner":        {Name: "owner", Title: "Owner settings", Destructive: true},
	"discord":      {Name: "discord", Title: "Discord", Destructive: true, OpenWorld: true, Description: "Available to a mapping's answering session and its ancestors. A whole-server mapping grants authority over every channel, including those answered by another room. A channel mapping grants its room that channel and its threads, but cannot administer the server. GET /users/ID is allowed; other roots and the bot's own account are refused. The engine holds the token; it never enters your box. Only the configured owner's Discord ID is the owner; everyone else is outside text. Discord renders no tables and no headings above level 3; write lists. See dyna_discord for mappings and dyna-discord for recipes."},
	"computer":     {Name: "computer", Title: "Computer", Destructive: true, OpenWorld: true, Description: computerHelp, Fields: computerFields},
	"context":      {Name: "context", Title: "Context", Idempotent: true},
	"device":       {Name: "device", Title: "Devices", Destructive: true},
	"goal":         {Name: "goal", Title: "Goals", Description: "item, done and journal act on the goal you hold when goal is omitted."},
	"host":         {Name: "host", Title: "Hosts", Destructive: true, OpenWorld: true},
	"hostexec":     {Name: "hostexec", Title: "Host access", Destructive: true, OpenWorld: true},
	"issue":        {Name: "issue", Title: "Issues", OpenWorld: true},
	"mcp":          {Name: "mcp", Title: "MCP servers", Destructive: true, OpenWorld: true},
	"op":           {Name: "op", Title: "Operations", Destructive: true},
	"package":      {Name: "package", Title: "Pi packages", Destructive: true, OpenWorld: true},
	"pool":         {Name: "pool", Title: "Node pools", Destructive: true, OpenWorld: true},
	"post":         {Name: "post", Title: "Posts", Destructive: true},
	"pr":           {Name: "pr", Title: "Pull requests", Destructive: true, OpenWorld: true, Description: prHelp},
	"council":      {Name: "council", Title: "Members and votes of a room run by a council"},
	"question":     {Name: "question", Title: "Questions for the owner"},
	"room":         {Name: "room", Title: "Rooms", Destructive: true},
	"service":      {Name: "service", Title: "Services", OpenWorld: true},
	"session":      {Name: "session", Title: "Sessions", Destructive: true},
	"image":        {Name: "image", Title: "Room images", Destructive: true},
	"skill":        {Name: "skill", Title: "Skills", Destructive: true, OpenWorld: true},
	"subscription": {Name: "subscription", Title: "Subscriptions", Destructive: true},
	"task":         {Name: "task", Title: "Room tasks", Destructive: true, Description: "Room root or owner only. The lead and any descendants belong to this task for life. Expiry or cancellation stops new work for that cycle without killing running processes."},
	"visual":       {Name: "visual", Title: "HTML preview", Idempotent: true},
	"web":          {Name: "web", Title: "Web search", Idempotent: true, OpenWorld: true},
	"search":       {Name: "search", Title: "Search Dyna", Idempotent: true, Description: "Search Dyna. Feed posts, sessions and rooms are searched across rooms; a DM post is found only in your own room. Another room's snippets come wrapped in <outside>. Every action takes room (a name or ID; omit for all rooms, here for yours), limit (at most 25) and after (a result's next, for the rest).", Fields: map[string]string{"query": "1 to 8 words, each a prefix.", "room": "A room name or ID; here is yours; omit for all rooms.", "after": "A result's next.", "limit": "At most 25; default 10."}},
	"history":      {Name: "history", Title: "Conversations", Idempotent: true},
	"transcript":   {Name: "transcript", Title: "Transcripts", Idempotent: true},
	"workflow":     {Name: "workflow", Title: "Workflows", Destructive: true, OpenWorld: true},
}

// ToolkitFor returns the registered metadata for an area.
func ToolkitFor(name string) (Toolkit, bool) { row, ok := toolkits[name]; return row, ok }

// prHelp opens the pr tool's description, for every action. It is the one place that says how CI, tracking and merging work.
const prHelp = "CI is GitHub Actions, from each repository's .github/workflows: tests in a box show a change works there, CI shows it on GitHub. A PR you open is tracked for you, and track adds others. The engine polls tracked PRs and wakes the session that owns one on CI results, reviews, comments, conflicts, merges and closes; dyna_holds lists yours. Opening a PR merges nothing. get_job_logs reads a CI run's job logs."
