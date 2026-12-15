package contract

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

var mcpName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidateMCPName checks a server name before it becomes part of a tool name or policy.
func ValidateMCPName(name string) error {
	if !mcpName.MatchString(name) {
		return errors.New("an MCP server name is 1 to 64 letters, digits, underscores or hyphens")
	}
	if strings.HasPrefix(name, "_") || strings.HasSuffix(name, "_") || strings.Contains(name, "__") {
		return errors.New("an MCP server name has no underscore at either end and no double underscore, since a tool is named mcp__<server>__<tool>")
	}
	return nil
}

const (
	MethodAddonList        Method = "addon.list"
	MethodAddonSetEnabled  Method = "addon.set_enabled"
	MethodAddonSetRootOnly Method = "addon.set_root_only"
	MethodAddonSetHosts    Method = "addon.set_hosts"
	MethodBoxNotice        Method = "box.notice"
	MethodMCPAdd           Method = "mcp.add"
	MethodMCPList          Method = "mcp.list"
	MethodMCPRemove        Method = "mcp.remove"
	MethodPackageAdd       Method = "package.add"
	MethodPackageList      Method = "package.list"
	MethodPackageRemove    Method = "package.remove"
	MethodSkillList        Method = "skill.list"
	MethodSkillRemove      Method = "skill.remove"
	MethodSkillSave        Method = "skill.save"
)

// AddonKind names what an add-on is. Not every skill is a Pi package, so the three stay apart.
type AddonKind string

const (
	AddonSkill   AddonKind = "skill"
	AddonPackage AddonKind = "package"
	AddonMCP     AddonKind = "mcp"
)

// Addon is one skill, Pi package or MCP server. Room is empty for a global one.
type Addon struct {
	Kind        AddonKind  `json:"kind"`
	Name        string     `json:"name"`
	Room        RoomID     `json:"room,omitempty"`
	BuiltIn     bool       `json:"builtIn,omitempty"` // ships in the binary, and every box has it
	Disabled    bool       `json:"disabled,omitempty"`
	RootOnly    bool       `json:"rootOnly,omitempty"` // only root sessions' boxes get it
	By          string     `json:"by,omitempty"`       // "owner" or the name of the session that added it
	At          *time.Time `json:"at,omitempty"`
	Description string     `json:"description,omitempty"` // a skill's
	Source      string     `json:"source,omitempty"`      // a package's pinned source, or the link a skill came from
	Hosts       []HostName `json:"hosts,omitempty"`       // a skill's run-on hosts: where its commands run
	URL         string     `json:"url,omitempty"`         // an HTTP MCP server's
	Command     string     `json:"command,omitempty"`     // a stdio MCP server's
	Args        []string   `json:"args,omitempty"`
}

// AddonListRequest asks for what a session in Room has: built-ins, global and that room. The owner's empty room means every room.
type AddonListRequest struct {
	Room RoomID `json:"room,omitempty"`
}

type AddonListResponse struct {
	Items []Addon `json:"items"`
}

// AddonChangeResponse holds the added item, or the operation that waits for the owner.
type AddonChangeResponse struct {
	Item      *Addon `json:"item,omitempty"`
	Operation OpID   `json:"operation,omitempty"`
}

type PackageAddRequest struct {
	Source   string `json:"source"`
	Room     RoomID `json:"room,omitempty"` // a session's own room when empty
	Global   bool   `json:"global,omitempty"`
	RootOnly bool   `json:"rootOnly,omitempty"`
}

// SkillSaveRequest carries a gzip tar of a skill's folder, a link for the engine to fetch, or a Host and Path the engine copies over SSH.
type SkillSaveRequest struct {
	Archive  []byte     `json:"archive,omitempty"`
	URL      string     `json:"url,omitempty"`
	Host     HostName   `json:"host,omitempty"`  // with Path: the engine copies the folder from this host over SSH, for the owner; it says nothing about where the skill runs
	Hosts    []HostName `json:"hosts,omitempty"` // the skill's run-on hosts, each a registered host; none keeps what a saved skill has
	Path     string     `json:"path,omitempty"`
	Room     RoomID     `json:"room,omitempty"`
	Global   bool       `json:"global,omitempty"`
	RootOnly bool       `json:"rootOnly,omitempty"`
}

// MCPAddRequest names a server by URL or by Command and Args, which are one executable and its arguments, not a shell line.
type MCPAddRequest struct {
	Name     string   `json:"name"`
	URL      string   `json:"url,omitempty"`
	Command  string   `json:"command,omitempty"`
	Args     []string `json:"args,omitempty"`
	Room     RoomID   `json:"room,omitempty"`
	Global   bool     `json:"global,omitempty"`
	RootOnly bool     `json:"rootOnly,omitempty"`
}

type AddonRemoveRequest struct {
	Name   string `json:"name"`
	Room   RoomID `json:"room,omitempty"`
	Global bool   `json:"global,omitempty"`
}

// Each kind's list, remove and add answer alike, and the method map wants one name per method.
type (
	MCPAddResponse        = AddonChangeResponse
	MCPListRequest        = AddonListRequest
	MCPListResponse       = AddonListResponse
	MCPRemoveRequest      = AddonRemoveRequest
	MCPRemoveResponse     = AddonChangeResponse
	PackageAddResponse    = AddonChangeResponse
	PackageListRequest    = AddonListRequest
	PackageListResponse   = AddonListResponse
	PackageRemoveRequest  = AddonRemoveRequest
	PackageRemoveResponse = AddonChangeResponse
	SkillListRequest      = AddonListRequest
	SkillListResponse     = AddonListResponse
	SkillRemoveRequest    = AddonRemoveRequest
	SkillRemoveResponse   = AddonChangeResponse
	SkillSaveResponse     = AddonChangeResponse
)

// AddonSetEnabledRequest turns one added item on or off. Room is empty for a global one.
type AddonSetEnabledRequest struct {
	Kind    AddonKind `json:"kind"`
	Name    string    `json:"name"`
	Room    RoomID    `json:"room,omitempty"`
	Enabled bool      `json:"enabled"`
}

type AddonSetEnabledResponse struct{}

// AddonSetRootOnlyRequest marks one added item for root sessions' boxes only, or for every box again. Room is empty for a global one.
type AddonSetRootOnlyRequest struct {
	Kind     AddonKind `json:"kind"`
	Name     string    `json:"name"`
	Room     RoomID    `json:"room,omitempty"`
	RootOnly bool      `json:"rootOnly"`
}

type AddonSetRootOnlyResponse struct{}

// AddonSetHostsRequest replaces a skill's run-on hosts without saving its files again; none clears them. Room is empty for a global one.
type AddonSetHostsRequest struct {
	Name  string     `json:"name"`
	Room  RoomID     `json:"room,omitempty"`
	Hosts []HostName `json:"hosts"`
}

type AddonSetHostsResponse struct{}

// BoxNoticeRequest is what a box could not set up, in plain words.
type BoxNoticeRequest struct {
	Text string `json:"text"`
}

type BoxNoticeResponse struct{}

// SessionNotice tells a session and the owner what its box could not set up, or what holds up its update. It waits for the
// session's next turn and wakes nobody.
type SessionNotice struct {
	Session  SessionID `json:"session"`
	Text     string    `json:"text"`
	ClientID string    `json:"clientId,omitempty"` // sends it once
}

func (SessionNotice) EventType() EventType { return "session.notice" }
func (SessionNotice) isEventBody()         {}

// AddonGlobalArgs is a session's global change, which waits for the owner. Bundle is the hash of a skill's archive among the
// room's files; the other fields are as in the requests.
type AddonGlobalArgs struct {
	Remove      bool       `json:"remove,omitempty"`
	Kind        AddonKind  `json:"addon"`
	Name        string     `json:"name"`
	Source      string     `json:"source,omitempty"`
	Hosts       []HostName `json:"hosts,omitempty"`
	Description string     `json:"description,omitempty"`
	Bundle      string     `json:"bundle,omitempty"`
	RootOnly    bool       `json:"rootOnly,omitempty"`
	URL         string     `json:"url,omitempty"`
	Command     string     `json:"command,omitempty"`
	Args        []string   `json:"args,omitempty"`
}

func (AddonGlobalArgs) OpKind() OpKind { return "addon.global" }
func (AddonGlobalArgs) isOpArgs()      {}

// MCPInvokePath is the box-local HTTP endpoint served by callsocket/runsocket for `dyna mcp invoke`.
// Room MCP servers always execute inside the box, never in the engine process.
const MCPInvokePath = "/v1/mcp.invoke"

// MCPInvokeRequest asks the box's local MCP gateway to call one tool on an authorized room MCP server.
type MCPInvokeRequest struct {
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// MCPInvokeResponse carries the JSON-encoded MCP CallToolResult and its error flag.
type MCPInvokeResponse struct {
	Result  json.RawMessage `json:"result"`
	IsError bool            `json:"isError,omitempty"`
}

// MCPRefresh tells a running box that its mounted add-on bundles changed and its local
// room MCP server set and /box/mcp catalog should refresh without restarting the box.
type MCPRefresh struct {
	Version uint64 `json:"version,omitempty"`
}

func (MCPRefresh) BoxMessageType() BoxMessageType { return "mcp.refresh" }
func (MCPRefresh) isBoxMessageBody()              {}
