package box

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/resident-labs/dyna/contract"
)

// Layout names every path of Dyna's data on the control plane and on hosts, and no other code spells these paths.
//
// A room is one folder on each side, so deleting a room removes one folder per machine:
//
//	<Data>/rooms/<room>/AGENTS.md                   room instructions
//	<Data>/rooms/<room>/compose/<name>.yaml         room compose files
//	<Data>/rooms/<room>/addons.json                 the room's skills, Pi packages and MCP servers
//	<Data>/rooms/<room>/skills/<name>/              the room's skill folders
//	<Data>/rooms/<room>/files/<sha256>              attachments and large outputs
//	<Data>/rooms/<room>/transcripts/<session>/      transcript copies
//	<Data>/rooms/<room>/shared/                     /box/shared, the one copy, which the engine host's boxes bind directly
//	<HostData>/rooms/<room>/instructions/AGENTS.md  the room copy a box mounts
//	<HostData>/rooms/<room>/instructions/addons.tgz the room's add-ons, one file a box unpacks at its start
//
// Everything else belongs to no single room:
//
//	<Data>/AGENTS.md                                global instructions
//	<Data>/compose/<name>.yaml                      global compose files
//	<Data>/addons.json, <Data>/skills/<name>/       global add-ons
//	<Data>/store.db, <Data>/store.lock              the store and its lock
//	<Data>/connect/                                 Connect credentials
//	<Data>/pools/<name>/script                      a node pool's script, which runs here and no box can reach
//	<Data>/browsers/<name>/jar.json                 a shared browser profile's cookie jar (mode 0600)
//	<Data>/cliproxy/, <Data>/cliproxy/auth-v2/      the model proxy and its sign-in folder
//	<Data>/git/<owner>/<repo>.git                   repository mirrors, which rooms share
//	<HostData>/instructions/global/AGENTS.md        the global copy a box mounts
//	<HostData>/instructions/global/addons.tgz       the global add-ons, as the room's
//	<HostData>/git/<owner>/<repo>.git               repository caches, which rooms share
//	<HostData>/bin/<version>/dyna                   engine binaries, with a current link
//	<HostData>/cache/                               dependency caches, which boxes share
//	<HostData>/cache/build-cache/                   the compiler cache, which boxes and CI runners share through its server
//	<HostData>/ci-build/<slot>/                    one CI runner's writable build folder
//	<HostData>/ci-keep/<key>/                      a repository's writable cache shared by its runners
//	<HostData>/share/rooms/<room>/shared/           /box/shared on another host, through its one mount of <Data>/rooms
//	<HostData>/share/cache/                         that mount's local cache
//	<HostData>/sock/share.sock                      the forwarded socket that mount reads through
//	<HostData>/sock/build-cache/cache.sock          the compiler cache's server, which boxes and CI runners mount
//	<HostData>/sock/<box>/engine.sock               a box's forwarded socket, gone with the box
//	<HostData>/sock/<service>/feed.sock             a feed service's forwarded socket, gone with the service
//	<HostData>/runs/<run>/                          a subscription Run's files, gone with the Run
//
// Box volumes are Podman's, so they are not here. One path inside them is Dyna's:
//
//	/box/attachments/<seq>/<name>                   the files of post <seq>, stored when the post reaches the box
type Layout struct{ Data, HostData string }

// AttachmentFolder is where a box keeps the files of the posts it reads. It is a variable so that tests can run outside a box.
var AttachmentFolder = "/box/attachments"

// CargoHome is CARGO_HOME in every box and CI runner. sccache's keys hold it, and the paths under it, so one path lets each
// hit what the other compiled.
const CargoHome = "/box/cache/cargo"

const (
	instructionsFile = "AGENTS.md"
	composeFolder    = "compose"
	addonsFile       = "addons.json"
	skillsFolder     = "skills"
	imagesFolder     = "images"
	sharedFolder     = "shared"
	// AddonBundle is the name of the file a box unpacks its add-ons from, beside AGENTS.md in the folders it mounts.
	AddonBundle = "addons.tgz"
	// EngineSocket is the name of a box's socket in its host folder.
	EngineSocket = "engine.sock"
	// FeedSocket is the name of a feed service's socket in its host folder.
	FeedSocket = "feed.sock"
)

// WorkspaceLayout names paths inside the box, not on the host that supplies
// its mounts. Production uses /box and /run/dyna; startup fixtures use private roots.
type WorkspaceLayout struct{ Home, RunDir string }

func (l WorkspaceLayout) AgentDir() string     { return filepath.Join(l.Home, "pi") }
func (l WorkspaceLayout) Work() string         { return filepath.Join(l.Home, "work") }
func (l WorkspaceLayout) Skills() string       { return filepath.Join(l.AgentDir(), skillsFolder) }
func (l WorkspaceLayout) PackageCache() string { return filepath.Join(l.Home, "cache", "pi-packages") }
func (l WorkspaceLayout) Archives() string     { return filepath.Join(l.Home, sharedFolder, "archives") }

// InstructionLinks are the global and room instructions visible to the workspace.
func (l WorkspaceLayout) InstructionLinks() []struct{ Path, Target string } {
	return []struct{ Path, Target string }{
		{filepath.Join(l.AgentDir(), instructionsFile), filepath.Join(l.RunDir, "instructions", "global", instructionsFile)},
		{filepath.Join(l.Work(), instructionsFile), filepath.Join(l.RunDir, "instructions", "room", instructionsFile)},
	}
}

// AddonBundles lists mounts in precedence order. Only root boxes receive the root-only mounts.
func (l WorkspaceLayout) AddonBundles(root bool) []string {
	var paths []string
	for _, scope := range []string{"global", "room"} {
		paths = append(paths, filepath.Join(l.RunDir, "instructions", scope, AddonBundle))
		if root {
			paths = append(paths, filepath.Join(l.RunDir, "root-addons", scope, AddonBundle))
		}
	}
	return paths
}

func roomFolder(rooms string, room contract.RoomID) (string, error) {
	name := string(room)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("invalid room id %q", room)
	}
	if !filepath.IsAbs(rooms) {
		return "", fmt.Errorf("room data folder %q is not absolute", rooms)
	}
	return filepath.Join(rooms, name), nil
}

// repoParts splits a repository name into its owner and name, which each name one folder.
func repoParts(repo contract.RepoName) (string, string, error) {
	parts := strings.Split(string(repo), "/")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid repository name %q", repo)
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.Trim(part, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-") != "" {
			return "", "", fmt.Errorf("invalid repository name %q", repo)
		}
	}
	return parts[0], parts[1], nil
}

func repoFolder(git string, repo contract.RepoName) (string, error) {
	owner, name, err := repoParts(repo)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(git) {
		return "", fmt.Errorf("repository folder %q is not absolute", git)
	}
	return filepath.Join(git, owner, name+".git"), nil
}

// RepoFolder is a repository's checkout in a box. A CI runner of that repository builds into the target folder there, because
// sccache's keys hold the target folder's path, through OUT_DIR.
func RepoFolder(repo contract.RepoName) (string, error) {
	owner, name, err := repoParts(repo)
	return filepath.Join("/box/work", owner, name), err
}

// Store is the engine's database.
func (l Layout) Store() string { return filepath.Join(l.Data, "store.db") }

// StoreLock is the file that keeps a second engine off the data folder.
func (l Layout) StoreLock() string { return filepath.Join(l.Data, "store.lock") }

// V1Store is where a v1 engine kept its database. The engine only checks for it, to refuse the folder.
func (l Layout) V1Store() string { return filepath.Join(l.Data, "dyna.db") }

// Connect is the folder of Connect credentials.
func (l Layout) Connect() string { return filepath.Join(l.Data, "connect") }

// Pools is the folder of node pools.
func (l Layout) Pools() string { return filepath.Join(l.Data, "pools") }

// Pool is one pool's folder, where its script runs. The name is checked before it gets here.
func (l Layout) Pool(name string) string { return filepath.Join(l.Pools(), name) }

// PoolScript is a pool's script.
func (l Layout) PoolScript(name string) string { return filepath.Join(l.Pool(name), "script") }

// ValidBrowserName reports whether name is a valid shared browser profile name:
// 1 to 64 ASCII letters, digits, hyphens or underscores, starting with a letter or digit,
// and not the reserved word "none".
func ValidBrowserName(name string) bool {
	if len(name) == 0 || len(name) > 64 || strings.EqualFold(name, "none") {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		digit := c >= '0' && c <= '9'
		if i == 0 {
			if !letter && !digit {
				return false
			}
			continue
		}
		if !letter && !digit && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// Browsers is the folder of owner-level shared browser profiles on the engine host.
func (l Layout) Browsers() string { return filepath.Join(l.Data, "browsers") }

// Browser is one shared browser profile's folder on the engine host.
func (l Layout) Browser(name string) (string, error) {
	if !ValidBrowserName(name) {
		return "", fmt.Errorf("invalid browser profile name %q", name)
	}
	if !filepath.IsAbs(l.Data) {
		return "", fmt.Errorf("data folder %q is not absolute", l.Data)
	}
	return filepath.Join(l.Browsers(), name), nil
}

// BrowserJar is one shared browser profile's cookie jar file on the engine host.
func (l Layout) BrowserJar(name string) (string, error) {
	dir, err := l.Browser(name)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "jar.json"), nil
}

// BrowserPrev is the legacy v1 previous folder beside a shared browser profile, kept for migration cleanup.
func (l Layout) BrowserPrev(name string) (string, error) {
	dir, err := l.Browser(name)
	if err != nil {
		return "", err
	}
	return dir + ".prev", nil
}

// Proxy is the model proxy's folder.
func (l Layout) Proxy() string { return filepath.Join(l.Data, "cliproxy") }

// ProxyAuth is the model proxy's sign-in folder.
func (l Layout) ProxyAuth() string { return filepath.Join(l.Proxy(), "auth-v2") }

// Git is a repository's mirror on the control plane. It checks the name because a repository name comes from outside.
func (l Layout) Git(repo contract.RepoName) (string, error) {
	return repoFolder(filepath.Join(l.Data, "git"), repo)
}

// Rooms is the folder of every room on the control plane.
func (l Layout) Rooms() string { return filepath.Join(l.Data, "rooms") }

// Room is the room's whole folder on the control plane. It checks the ID and the root because callers remove this path: an empty ID would name every room, and an unset root would name a folder under the working directory.
func (l Layout) Room(room contract.RoomID) (string, error) { return roomFolder(l.Rooms(), room) }

func (l Layout) room(room contract.RoomID) string {
	return filepath.Join(l.Rooms(), string(room))
}

// Shared is a room's shared folder, the one copy that the boxes of every host see at /box/shared.
func (l Layout) Shared(room contract.RoomID) string {
	return filepath.Join(l.room(room), sharedFolder)
}

// Instructions is the instructions file of a room, or the global one for no room.
func (l Layout) Instructions(room contract.RoomID) string {
	if room == "" {
		return filepath.Join(l.Data, instructionsFile)
	}
	return filepath.Join(l.room(room), instructionsFile)
}

// Compose is the folder of a room's compose files, or the global one for no room.
func (l Layout) Compose(room contract.RoomID) string {
	if room == "" {
		return filepath.Join(l.Data, composeFolder)
	}
	return filepath.Join(l.room(room), composeFolder)
}

// Addons is the list of a room's add-ons, or the global one for no room.
func (l Layout) Addons(room contract.RoomID) string {
	if room == "" {
		return filepath.Join(l.Data, addonsFile)
	}
	return filepath.Join(l.room(room), addonsFile)
}

// Skills is the folder of a room's skills, or the global one for no room.
func (l Layout) Skills(room contract.RoomID) string {
	if room == "" {
		return filepath.Join(l.Data, skillsFolder)
	}
	return filepath.Join(l.room(room), skillsFolder)
}

// Images is the folder of a room's images, one folder each.
func (l Layout) Images(room contract.RoomID) string { return filepath.Join(l.room(room), imagesFolder) }

// Files is the folder of a room's blobs.
func (l Layout) Files(room contract.RoomID) string { return filepath.Join(l.room(room), "files") }

// File is one blob of a room. A room holds its own link to each blob it uses, so deleting another room cannot break it.
func (l Layout) File(room contract.RoomID, hash string) string {
	return filepath.Join(l.Files(room), hash)
}

// FindFile finds a blob in any room, so the owner can bring it to another room. The hash must be valid.
func (l Layout) FindFile(hash string) (string, bool) {
	rooms, err := os.ReadDir(l.Rooms())
	if err != nil {
		return "", false
	}
	for _, room := range rooms {
		path := l.File(contract.RoomID(room.Name()), hash)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path, true
		}
	}
	return "", false
}

// BoxAttachments names the files of post seq inside a box, in the post's order. The post's sequence keeps two posts that
// both attach image.png apart, and the same post always gets the same paths, so a replay finds what it stored.
func (Layout) BoxAttachments(seq int64, files []contract.Attachment) []string {
	paths := make([]string, len(files))
	used := make(map[string]bool, len(files))
	for i, file := range files {
		name := attachmentName(file.Name)
		stem, ext := splitExtension(name)
		for n := 2; used[name]; n++ {
			name = stem + "-" + strconv.Itoa(n) + ext
		}
		used[name] = true
		paths[i] = filepath.Join(AttachmentFolder, strconv.FormatInt(seq, 10), name)
	}
	return paths
}

// attachmentName turns a sender's file name into one path segment that needs no quoting in a frame.
func attachmentName(name string) string {
	safe := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, strings.ToValidUTF8(name, "_"))
	safe = strings.TrimLeft(safe, ".")
	if stem, ext := splitExtension(safe); len(safe) > 200 {
		safe = strings.ToValidUTF8(stem[:200-len(ext)], "") + ext
	}
	if safe == "" {
		return "file"
	}
	return safe
}

// splitExtension keeps a short extension whole. A long one is just the end of the name.
func splitExtension(name string) (string, string) {
	ext := filepath.Ext(name)
	if len(ext) > 16 {
		ext = ""
	}
	return strings.TrimSuffix(name, ext), ext
}

// Transcripts is the folder of one session's transcript copies.
func (l Layout) Transcripts(room contract.RoomID, session contract.SessionID) string {
	return filepath.Join(l.room(room), "transcripts", string(session))
}

// HostGitRoot is the folder of every repository cache on a host.
func (l Layout) HostGitRoot() string { return filepath.Join(l.HostData, "git") }

// HostGit is a repository's cache on a host, with the same check as Git.
func (l Layout) HostGit(repo contract.RepoName) (string, error) {
	return repoFolder(l.HostGitRoot(), repo)
}

// HostAgyAccount is the signed-in agy profile folder on the agy host, which a box of an agy session mounts read-only for its token. Dyna never reads it.
func (l Layout) HostAgyAccount() string { return filepath.Join(l.HostData, "agy", "accounts", "main") }

// HostAgyAccounts is the folder of agy account folders on the agy host: main, the one agents use, and any sign-in the owner left beside it.
func (l Layout) HostAgyAccounts() string { return filepath.Dir(l.HostAgyAccount()) }

// HostAgyBinary is the installed agy program on the agy host, which a box of an agy session mounts read-only.
func (l Layout) HostAgyBinary() string { return filepath.Join(l.HostData, "agy", "antigravity") }

// HostAgyTokens holds one stored copy of an agy sign-in token per added account, by the account's opaque id. Dyna never reads inside one.
func (l Layout) HostAgyTokens() string { return filepath.Join(l.HostData, "agy", "tokens") }

// HostAgyToken is the stored token copy of one added account.
func (l Layout) HostAgyToken(id string) string { return filepath.Join(l.HostAgyTokens(), id) }

// HostVibe is private to the engine host; no compute mount may include it.
func (l Layout) HostVibe() string { return filepath.Join(l.HostData, "vibe") }

// HostVibeRelease is the unmodified CLI distribution, including its runtime libraries.
func (l Layout) HostVibeRelease() string { return filepath.Join(l.HostVibe(), "3.2.0") }

// VibeDir holds the CLI and its libraries only in an isolated provider container.
const VibeDir = "/opt/vibe"
const VibeBinary = VibeDir + "/vibe-acp"

// HostVibeImports holds sign-in directories staged by the owner, outside all box mounts.
func (l Layout) HostVibeImports() string { return filepath.Join(l.HostVibe(), "imports") }

// HostVibeAccounts stores the engine host's private Vibe sign-ins.
func (l Layout) HostVibeAccounts() string { return filepath.Join(l.HostVibe(), "accounts") }

// HostVibeToken is the private directory holding one Vibe sign-in (.env and auth_mechanism.json).
func (l Layout) HostVibeToken(id string) string {
	return filepath.Join(l.HostVibeAccounts(), id)
}

// HostAgyCopyPattern finds the half-written token copies an engine crash left in the token folder.
func (l Layout) HostAgyCopyPattern() string { return filepath.Join(l.HostAgyTokens(), ".copy-*") }

// HostAgyLogin is the scratch profile folder of one running sign-in. It is deleted when the sign-in ends.
func (l Layout) HostAgyLogin(name string) string {
	return filepath.Join(l.HostData, "agy", "login-"+name)
}

// HostAgyLoginPattern finds every sign-in folder, to delete the ones an engine crash left.
func (l Layout) HostAgyLoginPattern() string { return l.HostAgyLogin("*") }

// HostAgyUsage is the private scratch HOME of one `agy usage` read. It is deleted when the read ends.
func (l Layout) HostAgyUsage(name string) string {
	return filepath.Join(l.HostData, "agy", "usage-"+name)
}

// HostAgyUsagePattern finds every usage scratch folder, to delete any an engine crash left.
func (l Layout) HostAgyUsagePattern() string { return l.HostAgyUsage("*") }

// AgyBinary is where the agy program sits in the box.
const AgyBinary = "/opt/agy/antigravity"

// HostBin is the folder of engine binaries on a host.
func (l Layout) HostBin() string { return filepath.Join(l.HostData, "bin") }

// HostBinary is the engine binary a host runs, which the current link names.
func (l Layout) HostBinary() string { return filepath.Join(l.HostBin(), "current", "dyna") }

// HostCache is the dependency cache folder of a host.
func (l Layout) HostCache() string { return filepath.Join(l.HostData, "cache") }

// HostCIBuild is the parent of the runner slots' private build folders.
func (l Layout) HostCIBuild() string { return filepath.Join(l.HostData, "ci-build") }

// HostCIKeep is the parent of the repositories' private runner caches.
func (l Layout) HostCIKeep() string { return filepath.Join(l.HostData, "ci-keep") }

// HostBuildCache is the store of a host's compiler cache, among its dependency caches.
func (l Layout) HostBuildCache() string { return filepath.Join(l.HostCache(), "build-cache") }

// HostBuildCacheSocketFolder is the folder of that store's socket, which the host's boxes and CI runners mount.
func (l Layout) HostBuildCacheSocketFolder() string {
	return filepath.Join(l.HostData, "sock", "build-cache")
}

// HostBuildCacheSocket is the socket that store is served on.
func (l Layout) HostBuildCacheSocket() string {
	return filepath.Join(l.HostBuildCacheSocketFolder(), "cache.sock")
}

// HostSocketFolder is the folder a box mounts for its socket.
func (l Layout) HostSocketFolder(id contract.BoxID) string {
	return filepath.Join(l.HostData, "sock", string(id))
}

// HostSocket is a box's forwarded socket on its host.
func (l Layout) HostSocket(id contract.BoxID) string {
	return filepath.Join(l.HostSocketFolder(id), EngineSocket)
}

// HostServiceSocketFolder is the folder a feed service mounts for its socket.
func (l Layout) HostServiceSocketFolder(id contract.ServiceID) string {
	return filepath.Join(l.HostData, "sock", string(id))
}

// HostServiceSocket is a feed service's forwarded socket on its host.
func (l Layout) HostServiceSocket(id contract.ServiceID) string {
	return filepath.Join(l.HostServiceSocketFolder(id), FeedSocket)
}

// HostRun is the folder of one subscription Run's files.
func (l Layout) HostRun(id contract.BoxID) string {
	return filepath.Join(l.HostData, "runs", string(id))
}

// HostProbeSocket is the socket that host admission forwards to test forwarding.
func (l Layout) HostProbeSocket(token string) string {
	return filepath.Join(l.HostData, "sock", "probe-"+token+".sock")
}

// HostRooms is the folder of every room on a host.
func (l Layout) HostRooms() string { return filepath.Join(l.HostData, "rooms") }

// HostRoom is the room's whole folder on a host, with the same check as Room.
func (l Layout) HostRoom(room contract.RoomID) (string, error) {
	return roomFolder(l.HostRooms(), room)
}

func (l Layout) hostRoom(room contract.RoomID) string {
	return filepath.Join(l.HostRooms(), string(room))
}

// HostInstructions is the instructions file a host keeps for a room, or the global one for no room. A box mounts its folder.
func (l Layout) HostInstructions(room contract.RoomID) string {
	if room == "" {
		return filepath.Join(l.HostData, "instructions", "global", instructionsFile)
	}
	return filepath.Join(l.hostRoom(room), "instructions", instructionsFile)
}

// HostAddons is the bundle a host keeps for a room, or the global one for no room, beside its instructions.
func (l Layout) HostAddons(room contract.RoomID) string {
	return filepath.Join(filepath.Dir(l.HostInstructions(room)), AddonBundle)
}

// HostRootAddons is the bundle of a room's root-only add-ons, or the global ones for no room. It lies outside the folders
// every box mounts, and only a root session's box mounts its folder.
func (l Layout) HostRootAddons(room contract.RoomID) string {
	if room == "" {
		return filepath.Join(l.HostData, "root-addons", "global", AddonBundle)
	}
	return filepath.Join(l.hostRoom(room), "root-addons", AddonBundle)
}

// HostShareMount is where a host other than the engine's mounts <Data>/rooms.
func (l Layout) HostShareMount() string { return filepath.Join(l.HostData, "share", "rooms") }

// HostShareCache is that mount's local cache.
func (l Layout) HostShareCache() string { return filepath.Join(l.HostData, "share", "cache") }

// HostShareSocket is the forwarded socket that mount reads through.
func (l Layout) HostShareSocket() string { return filepath.Join(l.HostData, "sock", "share.sock") }

// HostShared is a room's shared folder as a host other than the engine's sees it. A box binds this one folder at /box/shared.
func (l Layout) HostShared(room contract.RoomID) string {
	return filepath.Join(l.HostShareMount(), string(room), sharedFolder)
}

// HostMCPMount is where a compute host's dyna-mcpfs.service mounts every box's scoped read-only MCP tree.
func (l Layout) HostMCPMount() string { return filepath.Join(l.HostData, "mcp", "mount") }

// HostMCPControl is the host-only control Unix socket for dyna-mcpfs.service (never mounted into boxes).
func (l Layout) HostMCPControl() string { return filepath.Join(l.HostData, "mcp", "control.sock") }

// HostMCPSockets is the host directory holding one isolated socket folder per box.
func (l Layout) HostMCPSockets() string { return filepath.Join(l.HostData, "mcp", "sockets") }

// HostMCPSocketFolder is one box's isolated mcpfs folder, recursively bound read-only at /run/dyna/mcpfs
// in that box only (holding both mcpfs.sock and the isolated single-scope FUSE submount tree/).
func (l Layout) HostMCPSocketFolder(id contract.BoxID) string {
	return filepath.Join(l.HostMCPSockets(), string(id))
}

// HostMCPTreeMount is one box's isolated single-scope FUSE submount inside HostMCPSocketFolder,
// exposed at /run/dyna/mcpfs/tree and linked from /box/mcp inside that box (works without allow_other).
func (l Layout) HostMCPTreeMount(id contract.BoxID) string {
	return filepath.Join(l.HostMCPSocketFolder(id), "tree")
}

// HostMCPBoxMount is an alias for HostMCPTreeMount.
func (l Layout) HostMCPBoxMount(id contract.BoxID) string {
	return l.HostMCPTreeMount(id)
}

// ProviderBoot stores the immutable container and boot IDs first verified for
// this activation digest. A retired generation's receipt is never rebound.
func (l Layout) ProviderBoot(digest string) string {
	return filepath.Join(l.Data, "provider-boots", digest)
}
