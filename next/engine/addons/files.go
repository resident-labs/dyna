// Package addons keeps a scope's skills, Pi packages and MCP servers in files beside its instructions, and packs each
// scope into the one file a host mirrors and a box unpacks. Room deletion removes a room's add-ons with its folder.
package addons

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/skills"
	"github.com/resident-labs/dyna/contract"
)

// ErrMissing says a scope has no such item.
var ErrMissing = errors.New("no such add-on")

// Files reads and writes every scope's add-ons.
type Files struct {
	Layout box.Layout
	mu     sync.RWMutex

	// Admission holds the profile registry's lock. Give it a memory-only view, independent of mu, which covers disk I/O.
	packagesMu sync.RWMutex
	packages   map[contract.RoomID]packageScope
	roomsErr   error
}

type packageScope struct {
	shared, rootOnly bool
	err              error
}

// Open indexes the add-on lists before admission starts, without opening any skill folders. Only Files writes the lists.
// A scope we could not read must not look empty to admission.
func Open(layout box.Layout) *Files {
	f := &Files{Layout: layout}
	entries, err := os.ReadDir(layout.Rooms())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		f.roomsErr = err
	}
	scopes := []contract.RoomID{""}
	for _, entry := range entries {
		if entry.IsDir() {
			scopes = append(scopes, contract.RoomID(entry.Name()))
		}
	}
	for _, scope := range scopes {
		items, _, err := f.read(scope)
		f.indexPackages(scope, items, err)
	}
	return f
}

func (f *Files) indexPackages(room contract.RoomID, items []contract.Addon, err error) {
	scope := packageScope{err: err}
	for _, item := range items {
		if item.Kind == contract.AddonPackage {
			scope.shared = scope.shared || bundled(item, false)
			scope.rootOnly = scope.rootOnly || bundled(item, true)
		}
	}
	f.packagesMu.Lock()
	defer f.packagesMu.Unlock()
	if f.packages == nil {
		f.packages = make(map[contract.RoomID]packageScope)
	}
	f.packages[room] = scope
}

func (f *Files) read(room contract.RoomID) ([]contract.Addon, bool, error) {
	data, err := os.ReadFile(f.Layout.Addons(room))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	// A skill stored with one "host" is run-on [host].
	var list struct {
		Items []struct {
			contract.Addon
			Host contract.HostName `json:"host"`
		} `json:"items"`
	}
	err = json.Unmarshal(data, &list)
	items := make([]contract.Addon, len(list.Items))
	for i, item := range list.Items {
		items[i] = item.Addon
		if item.Host != "" && len(item.Hosts) == 0 {
			items[i].Hosts = []contract.HostName{item.Host}
		}
		if items[i].Kind == contract.AddonMCP && items[i].Binding == "" {
			items[i].Binding = contract.MCPConfigHash(items[i].URL, items[i].Command, items[i].Args, items[i].RootOnly)
		}
	}
	return items, true, err
}

// write replaces the list atomically, as instructions are saved.
func (f *Files) write(room contract.RoomID, items []contract.Addon) error {
	slices.SortFunc(items, func(a, b contract.Addon) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	})
	data, err := json.MarshalIndent(skills.List{Items: items}, "", "  ")
	if err != nil {
		return err
	}
	path := f.Layout.Addons(room)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".addons-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	f.indexPackages(room, items, nil)
	return nil
}

func same(kind contract.AddonKind, name string) func(contract.Addon) bool {
	return func(item contract.Addon) bool { return item.Kind == kind && item.Name == name }
}

// List reads one scope.
func (f *Files) List(room contract.RoomID) ([]contract.Addon, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	items, _, err := f.read(room)
	for i := range items {
		items[i].Room = room
	}
	return items, err
}

// Has reports whether a scope holds an item.
func (f *Files) Has(room contract.RoomID, kind contract.AddonKind, name string) (bool, error) {
	items, err := f.List(room)
	return slices.ContainsFunc(items, same(kind, name)), err
}

func (f *Files) put(room contract.RoomID, item contract.Addon) error {
	items, _, err := f.read(room)
	if err != nil {
		return err
	}
	// A replacement keeps the mark: only SetRootOnly, the owner's, takes it off.
	if i := slices.IndexFunc(items, same(item.Kind, item.Name)); i >= 0 {
		item.RootOnly = item.RootOnly || items[i].RootOnly
		// A save with no hosts keeps the run-on hosts; only SetHosts clears them.
		if len(item.Hosts) == 0 {
			item.Hosts = items[i].Hosts
		}
	}
	if item.Kind == contract.AddonMCP {
		// Always mint a fresh durable incarnation ID on Put so coalesced remove->re-add
		// with identical URL/command/catalog always rotates the binding.
		prevBinding := ""
		if i := slices.IndexFunc(items, same(item.Kind, item.Name)); i >= 0 {
			prevBinding = items[i].Binding
		}
		if item.Binding == "" || item.Binding == prevBinding {
			item.Binding = rand.Text()
		}
	}
	return f.write(room, append(slices.DeleteFunc(items, same(item.Kind, item.Name)), item))
}

// Put adds an item, or replaces the one of that kind and name.
func (f *Files) Put(room contract.RoomID, item contract.Addon) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.put(room, item)
}

// SaveSkill puts a skill's archive in the scope's folder, in place of any skill of that name.
func (f *Files) SaveSkill(room contract.RoomID, item contract.Addon, archive []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := f.Layout.Skills(room)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	unpacked, err := os.MkdirTemp(dir, ".save-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(unpacked)
	if err := skills.Extract(archive, unpacked); err != nil {
		return err
	}
	target := filepath.Join(dir, item.Name)
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	if err := os.Rename(unpacked, target); err != nil {
		return err
	}
	return f.put(room, item)
}

// Remove takes an item out of a scope.
func (f *Files) Remove(room contract.RoomID, kind contract.AddonKind, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	items, _, err := f.read(room)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(items, same(kind, name)) {
		return ErrMissing
	}
	if kind == contract.AddonSkill {
		if err := os.RemoveAll(filepath.Join(f.Layout.Skills(room), name)); err != nil {
			return err
		}
	}
	return f.write(room, slices.DeleteFunc(items, same(kind, name)))
}

// SetRootOnly marks an item for root sessions' boxes only, or for every box again.
func (f *Files) SetRootOnly(room contract.RoomID, kind contract.AddonKind, name string, rootOnly bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	items, _, err := f.read(room)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(items, same(kind, name))
	if i < 0 {
		return ErrMissing
	}
	items[i].RootOnly = rootOnly
	if kind == contract.AddonMCP {
		items[i].Binding = rand.Text()
	}
	return f.write(room, items)
}

// SetHosts replaces a skill's run-on hosts.
func (f *Files) SetHosts(room contract.RoomID, name string, hosts []contract.HostName) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	items, _, err := f.read(room)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(items, same(contract.AddonSkill, name))
	if i < 0 {
		return ErrMissing
	}
	items[i].Hosts = hosts
	return f.write(room, items)
}

// SetEnabled turns an item on or off.
func (f *Files) SetEnabled(room contract.RoomID, kind contract.AddonKind, name string, enabled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	items, _, err := f.read(room)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(items, same(kind, name))
	if i < 0 {
		return ErrMissing
	}
	items[i].Disabled = !enabled
	if kind == contract.AddonMCP {
		items[i].Binding = rand.Text()
	}
	return f.write(room, items)
}

// EffectiveMCP resolves the enabled MCP servers for a box in room using the exact same
// global+room and audience-bundle precedence as Bundle and WorkspaceLayout.AddonBundles(boxRoot).
// Disabled items (and root-only items when !boxRoot) are excluded per scope before later scopes
// override earlier ones, so bundles, runtimeMCP, and live MCPAuthorize always agree.
func (f *Files) EffectiveMCP(room contract.RoomID, boxRoot bool) (map[string]contract.Addon, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	chosen := map[string]contract.Addon{}
	for _, scope := range []contract.RoomID{"", room} {
		items, _, err := f.read(scope)
		if err != nil {
			return nil, err
		}
		for _, rootOnly := range []bool{false, true} {
			if rootOnly && !boxRoot {
				continue
			}
			for _, item := range items {
				if item.Kind != contract.AddonMCP || !bundled(item, rootOnly) {
					continue
				}
				item.Room = scope
				if item.Binding == "" {
					item.Binding = contract.MCPConfigHash(item.URL, item.Command, item.Args, item.RootOnly)
				}
				chosen[item.Name] = item
			}
		}
	}
	return chosen, nil
}

// bundled says whether the scope's root-only bundle, or its other one, carries item.
func bundled(item contract.Addon, rootOnly bool) bool {
	return !item.Disabled && item.RootOnly == rootOnly
}

// HasPackages reports whether the global and room bundles for this session include any Pi package.
func (f *Files) HasPackages(room contract.RoomID, root bool) (bool, error) {
	f.packagesMu.RLock()
	defer f.packagesMu.RUnlock()
	global, local := f.packages[""], f.packages[room]
	return global.shared || local.shared || root && (global.rootOnly || local.rootOnly), errors.Join(f.roomsErr, global.err, local.err)
}

// Bundle packs what a box of this scope gets: the list of enabled items and their skill folders. Root-only items go in
// the root bundle and never in the other, which every box mounts. It is nil for a scope that has never held anything,
// so such a scope mirrors nothing, and a scope emptied later mirrors an empty list.
func (f *Files) Bundle(room contract.RoomID, rootOnly bool) ([]byte, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	items, found, err := f.read(room)
	if err != nil || !found {
		return nil, err
	}
	archive := skills.NewArchive()
	enabled := slices.DeleteFunc(items, func(item contract.Addon) bool { return !bundled(item, rootOnly) })
	list, err := json.Marshal(skills.List{Items: enabled})
	if err != nil {
		return nil, err
	}
	if err := archive.Add(skills.ListFile, 0o600, list); err != nil {
		return nil, err
	}
	for _, item := range enabled {
		if item.Kind == contract.AddonSkill {
			if err := archive.Folder(item.Name, filepath.Join(f.Layout.Skills(room), item.Name)); err != nil {
				return nil, err
			}
		}
	}
	return archive.Bytes()
}

// SkillTexts resolves only requested skills, with the same audience and room
// precedence as the installed bundles. Never consult the writable workspace.
func (f *Files) SkillTexts(room contract.RoomID, root bool, names []string) (map[string][]byte, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	texts := make(map[string][]byte, len(names))
	for _, name := range names {
		data, err := skills.BuiltInText(name, root)
		if err != nil {
			return nil, err
		}
		if data != nil {
			texts[name] = data
		}
	}
	for _, scope := range []contract.RoomID{room, ""} {
		if len(texts) == len(names) {
			break
		}
		items, _, err := f.read(scope)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item.Kind != contract.AddonSkill || item.Disabled || item.RootOnly && !root || texts[item.Name] != nil || !slices.Contains(names, item.Name) {
				continue
			}
			data, err := os.ReadFile(filepath.Join(f.Layout.Skills(scope), item.Name, skills.File))
			if err != nil {
				return nil, err
			}
			if len(item.Hosts) > 0 {
				data, err = skills.Annotate(data, item.Hosts)
				if err != nil {
					return nil, err
				}
			}
			texts[item.Name] = data
		}
	}
	return texts, nil
}
