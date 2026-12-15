// Package mcpfs projects already scoped MCP catalogs as read-only directories.
// Discovery and authorization stay with the engine. Neither listing files nor
// running help or search needs a live MCP connection.
//
// Unlike openai/mcpfs, this package doesn't expose MCP metadata as xattrs or
// expand local JSON Schema $refs to infer flag types. Use positional or stdin
// JSON for fields which cannot be represented as typed flags.
package mcpfs

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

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

// Reserve ':' for merged names and '~' for synthetic nodes. Preserve the
// remote spelling rather than normalizing paths or decoding URI escapes.
func component(name string) string {
	if name == "" {
		return "~empty"
	}
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.' && name != "." && name != ".." {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return bounded(b.String())
}

func bounded(name string) string {
	if len(name) > 255 {
		return fmt.Sprintf("~sha256-%x", sha256.Sum256([]byte(name)))
	}
	return name
}

func uriPath(uri string) []string {
	scheme, rest, ok := strings.Cut(uri, ":")
	if !ok {
		return []string{"~raw", component(uri)}
	}
	parts := []string{component(scheme)}
	rest, ok = strings.CutPrefix(rest, "//")
	if !ok {
		parts = append(parts, "~opaque")
	}
	suffix := ""
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest, suffix = rest[:i], "~suffix"+component(rest[i:])
	}
	length := len(strings.Join(parts, "/")) + 1
	for {
		next, tail, more := strings.Cut(rest, "/")
		part := component(next)
		if !more {
			part = bounded(part + suffix)
		}
		length += len(part) + 1
		if length > 3000 {
			return []string{parts[0], fmt.Sprintf("~uri-%x", sha256.Sum256([]byte(uri)))}
		}
		parts = append(parts, part)
		if !more {
			return parts
		}
		rest = tail
	}
}

// Except for observed metadata, an entry is immutable once published. Aliases share
// an inode with their originals. Directories always have a single parent.
type entry struct {
	ino                       uint64
	links                     uint32
	children                  map[string]*entry
	origins                   []uint64     // source directory inodes contributing to this merged directory
	observed                  *observation // resource metadata under FS.mu
	server, name, description string
	resource                  *Resource
	script                    []byte
	binding                   string
}

var lastIno atomic.Uint64

func newEntry() *entry { return &entry{ino: lastIno.Add(1) + 1} }
func directory() *entry {
	e := newEntry()
	e.children = make(map[string]*entry)
	return e
}

// Materialize a structural directory even when the resource at this path was
// listed first. A file that is also a parent keeps its bytes under ~value.
func (e *entry) dir(name string) *entry {
	child := e.children[name]
	if child == nil || child.children == nil {
		d := directory()
		if child != nil {
			d.children["~value"] = child
		}
		e.children[name] = d
		return d
	}
	return child
}

func (e *entry) insert(parts []string, file *entry) error {
	for _, part := range parts[:len(parts)-1] {
		e = e.dir(part)
	}
	name := parts[len(parts)-1]
	if file.resource != nil && file.resource.MIMEType == "inode/directory" {
		d := e.dir(name)
		if d.resource != nil {
			return errors.New("duplicate directory")
		}
		d.resource = file.resource
		d.server = file.server
		return nil
	}
	if d := e.children[name]; d != nil && d.children != nil {
		e = d
		name = "~value"
	}
	if e.children[name] != nil {
		return errors.New("duplicate file")
	}
	// Each path is also linked once in the merged namespace.
	file.links += 2
	e.children[name] = file
	return nil
}

func validName(name string) bool {
	return name != "" && len(name) <= scriptLimit && utf8.ValidString(name) && strings.IndexFunc(name, unicode.IsControl) < 0
}

func serverTree(driver string, s Server) (*entry, error) {
	if !validName(s.Name) {
		return nil, errors.New("invalid server name")
	}
	root := directory()
	// Limit work independently so one oversized catalog can't crowd out peers.
	nodes, remaining := 262144, 64<<20
	for _, t := range s.Tools {
		if !validName(t.Name) {
			return nil, errors.New("invalid tool name")
		}
		remaining -= len(t.Name) + len(t.Description) + len(t.InputSchema) + len(t.OutputSchema)
		if remaining < 0 {
			return nil, errors.New("tool catalog too large")
		}
		file := newEntry()
		file.server, file.binding, file.name, file.description = s.Name, s.Binding, t.Name, t.Description
		file.script = toolScript(driver, s.Name, s.Binding, t)
		nodes -= 2
		remaining -= len(file.script)
		if nodes < 0 || remaining < 0 {
			return nil, errors.New("tool catalog too large")
		}
		if err := root.dir("tools").insert([]string{component(t.Name)}, file); err != nil {
			return nil, err
		}
	}
	for _, r := range s.Resources {
		if r.URI == "" {
			return nil, errors.New("empty resource URI")
		}
		remaining -= len(r.URI) + len(r.Description) + len(r.Name) + len(r.SkillName) + len(r.SkillDescription) + len(r.MIMEType)
		if remaining < 0 {
			return nil, errors.New("resource catalog too large")
		}
		parts := uriPath(r.URI)
		nodes -= 2 * len(parts)
		if nodes < 0 {
			return nil, errors.New("resource catalog too large")
		}
		file := newEntry()
		file.server, file.binding, file.resource = s.Name, s.Binding, &r
		if err := root.dir("resources").insert(parts, file); err != nil {
			return nil, err
		}
		if strings.HasPrefix(r.URI, "skill://") {
			parts = parts[1:]
		} else if r.Skill {
			parts = append([]string{"~scheme"}, parts...)
		} else {
			continue
		}
		nodes -= 2 * len(parts)
		if nodes < 0 {
			return nil, errors.New("skill catalog too large")
		}
		if err := root.dir("skills").insert(parts, file); err != nil {
			return nil, err
		}
	}
	return root, nil
}

type origin struct {
	label string
	*entry
}

// Merge structural directories recursively. If any source owns the name as
// a file, advertised directory, or skill, qualify all sources at that level.
func merge(sources []origin, skills bool, previous *entry) *entry {
	out := directory()
	groups := make(map[string][]origin)
	for _, src := range sources {
		// Keep a cwd in a merged directory live as long as it has a continuing
		// source. The directory's contents can change without changing its inode.
		out.origins = append(out.origins, src.ino)
		if previous != nil && slices.Contains(previous.origins, src.ino) {
			out.ino = previous.ino
		}
		for name, child := range src.children {
			groups[name] = append(groups[name], origin{src.label, child})
		}
	}
	for name, group := range groups {
		conflict := false
		for _, src := range group {
			if src.children == nil || src.resource != nil || skills && src.children["SKILL.md"] != nil {
				conflict = true
				break
			}
		}
		if len(group) > 1 && !conflict {
			out.children[name] = merge(group, skills, previous.child(name))
			continue
		}
		for _, src := range group {
			key := name
			if len(group) > 1 {
				key = bounded(src.label + ":" + name)
			}
			child := src.entry
			if child.children != nil {
				prior := previous.child(key)
				// A collision can qualify (or unqualify) a previously unique skill.
				// Carry its cwd across the rename, but never split one shared inode
				// across multiple directories.
				if prior == nil {
					other := name
					if key == name {
						other = bounded(src.label + ":" + name)
					}
					if alt := previous.child(other); alt != nil && len(alt.origins) == 1 {
						prior = alt
					}
				}
				child = merge([]origin{src}, skills, prior)
				child.server, child.resource = src.server, src.resource
			}
			out.children[key] = child
		}
	}
	return out
}

func (e *entry) child(name string) *entry {
	if e == nil {
		return nil
	}
	return e.children[name]
}

type source struct {
	digest [sha256.Size]byte
	tree   *entry
}

type snapshot struct {
	root    *entry
	sources map[string]source
	byIno   map[uint64]*entry
}

var namespaces = []string{"tools", "resources", "skills"}

func catalog(driver string, servers []Server, previous *snapshot) (*snapshot, error) {
	if previous == nil {
		previous = &snapshot{}
	}
	root := directory()
	next := &snapshot{root: root, sources: make(map[string]source), byIno: make(map[uint64]*entry)}
	groups := make(map[string][]origin)
	var errs []error
	for _, s := range servers {
		if _, duplicate := next.sources[s.Name]; duplicate {
			errs = append(errs, fmt.Errorf("duplicate server %q", s.Name))
			continue
		}
		// Compare the binding AND advertised catalog. Keep the original tree, not
		// just its names, so an unrelated refresh cannot revoke in-flight opens.
		data, err := json.Marshal(s)
		if err != nil {
			errs = append(errs, fmt.Errorf("server %q: %w", s.Name, err))
			continue
		}
		digest := sha256.Sum256(data)
		src, ok := previous.sources[s.Name]
		if !ok || src.digest != digest {
			tree, err := serverTree(driver, s)
			if err != nil {
				errs = append(errs, fmt.Errorf("server %q: %w", s.Name, err))
				continue
			}
			src = source{digest, tree}
		}
		next.sources[s.Name] = src
		label := component(s.Name)
		name := label
		switch name {
		case "search", "tools", "resources", "skills":
			name = "~server-" + name
		}
		root.children[name] = src.tree
		for ns, dir := range src.tree.children {
			groups[ns] = append(groups[ns], origin{label, dir})
		}
	}
	if previous.root != nil && maps.Equal(previous.sources, next.sources) {
		return previous, errors.Join(errs...)
	}
	for ns, dirs := range groups {
		root.children[ns] = merge(dirs, ns == "skills", previous.root.child(ns))
	}
	search := newEntry()
	search.links = 1
	search.script = searchScript(driver, root)
	root.children["search"] = search
	var index func(*entry)
	index = func(e *entry) {
		next.byIno[e.ino] = e
		for _, child := range e.children {
			index(child)
		}
	}
	index(root)
	return next, errors.Join(errs...)
}
