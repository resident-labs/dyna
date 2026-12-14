package addons

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/skills"
	"github.com/resident-labs/dyna/contract"
)

func archive(t *testing.T, name string) []byte {
	t.Helper()
	a := skills.NewArchive()
	if err := a.Add(skills.File, 0o600, []byte("---\nname: "+name+"\ndescription: d\n---\n")); err != nil {
		t.Fatal(err)
	}
	if err := a.Add("notes/more.txt", 0o600, []byte(name)); err != nil {
		t.Fatal(err)
	}
	data, err := a.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func bundleItems(t *testing.T, f *Files, room contract.RoomID) ([]string, string) {
	t.Helper()
	data, err := f.Bundle(room, false)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := skills.Extract(data, dir); err != nil {
		t.Fatal(err)
	}
	var names []string
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, dir
}

func TestAScopeKeepsItsItemsInItsOwnFolder(t *testing.T) {
	layout := box.Layout{Data: t.TempDir()}
	f := &Files{Layout: layout}
	for _, room := range []contract.RoomID{"", "room"} {
		if data, err := f.Bundle(room, false); err != nil || data != nil {
			t.Fatalf("a scope that never held anything bundled %d bytes: %v", len(data), err)
		}
	}
	item := contract.Addon{Kind: contract.AddonPackage, Name: "tools", Source: "npm:tools@1.0.0", By: "owner"}
	if err := f.Put("room", item); err != nil {
		t.Fatal(err)
	}
	item.Source = "npm:tools@2.0.0"
	if err := f.Put("room", item); err != nil {
		t.Fatal(err)
	}
	if err := f.SaveSkill("room", contract.Addon{Kind: contract.AddonSkill, Name: "pdf"}, archive(t, "pdf")); err != nil {
		t.Fatal(err)
	}
	if err := f.SaveSkill("", contract.Addon{Kind: contract.AddonSkill, Name: "pdf"}, archive(t, "pdf")); err != nil {
		t.Fatal(err)
	}
	items, err := f.List("room")
	if err != nil || len(items) != 2 || items[0].Room != "room" || items[0].Source != "npm:tools@2.0.0" {
		t.Fatalf("%+v %v", items, err)
	}
	for _, path := range []string{layout.Addons("room"), filepath.Join(layout.Skills("room"), "pdf", "notes", "more.txt"), layout.Addons(""), filepath.Join(layout.Skills(""), "pdf", skills.File)} {
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
	// Deleting the room's folder takes its add-ons and leaves the global ones.
	folder, err := layout.Room("room")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	if items, err := f.List("room"); err != nil || len(items) != 0 {
		t.Fatalf("%+v %v", items, err)
	}
	if found, err := f.Has("", contract.AddonSkill, "pdf"); err != nil || !found {
		t.Fatal(found, err)
	}
}

func TestABundleHoldsWhatIsEnabled(t *testing.T) {
	f := &Files{Layout: box.Layout{Data: t.TempDir()}}
	for _, name := range []string{"one", "two"} {
		if err := f.SaveSkill("", contract.Addon{Kind: contract.AddonSkill, Name: name}, archive(t, name)); err != nil {
			t.Fatal(err)
		}
	}
	first, err := f.Bundle("", false)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := f.Bundle("", false); err != nil || string(again) != string(first) {
		t.Fatal("the same scope bundled differently", err)
	}
	if err := f.SetEnabled("", contract.AddonSkill, "two", false); err != nil {
		t.Fatal(err)
	}
	if names, _ := bundleItems(t, f, ""); !slices.Equal(names, []string{"addons.json", "one"}) {
		t.Fatal(names)
	}
	if err := f.SetEnabled("", contract.AddonSkill, "two", true); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove("", contract.AddonSkill, "one"); err != nil {
		t.Fatal(err)
	}
	if names, _ := bundleItems(t, f, ""); !slices.Equal(names, []string{"addons.json", "two"}) {
		t.Fatal(names)
	}
	if _, err := os.Stat(filepath.Join(f.Layout.Skills(""), "one")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	// Emptied, a scope still bundles, so a host's old copy is replaced.
	if err := f.Remove("", contract.AddonSkill, "two"); err != nil {
		t.Fatal(err)
	}
	if names, _ := bundleItems(t, f, ""); !slices.Equal(names, []string{"addons.json"}) {
		t.Fatal(names)
	}
	if err := f.Remove("", contract.AddonSkill, "two"); !errors.Is(err, ErrMissing) {
		t.Fatal(err)
	}
	if err := f.SetEnabled("", contract.AddonMCP, "none", true); !errors.Is(err, ErrMissing) {
		t.Fatal(err)
	}
}

func TestRootOnlyItemsAreBundledApartFromTheOthers(t *testing.T) {
	f := &Files{Layout: box.Layout{Data: t.TempDir()}}
	for _, name := range []string{"open", "secret"} {
		if err := f.SaveSkill("", contract.Addon{Kind: contract.AddonSkill, Name: name, RootOnly: name == "secret"}, archive(t, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Put("", contract.Addon{Kind: contract.AddonMCP, Name: "private", Command: "server", RootOnly: true}); err != nil {
		t.Fatal(err)
	}
	if names, _ := bundleItems(t, f, ""); !slices.Equal(names, []string{"addons.json", "open"}) {
		t.Fatal("the bundle every box mounts holds", names)
	}
	data, err := f.Bundle("", true)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := skills.Extract(data, dir); err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile(filepath.Join(dir, skills.ListFile))
	if err != nil || strings.Contains(string(list), `"open"`) || !strings.Contains(string(list), `"secret"`) || !strings.Contains(string(list), `"private"`) {
		t.Fatalf("%s %v", list, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "secret", skills.File)); err != nil {
		t.Fatal(err)
	}
}

// A session's packages are the ones its box's bundles carry: global and its room's, enabled, and root-only ones for root.
func TestPackagesAreTheOnesASessionsBoxGets(t *testing.T) {
	f := Open(box.Layout{Data: t.TempDir()})
	for _, put := range []struct {
		room contract.RoomID
		item contract.Addon
	}{
		{"", contract.Addon{Kind: contract.AddonPackage, Name: "root-tools", RootOnly: true}},
		{"r", contract.Addon{Kind: contract.AddonPackage, Name: "lint"}},
		{"other", contract.Addon{Kind: contract.AddonPackage, Name: "off", Disabled: true}},
		{"other", contract.Addon{Kind: contract.AddonMCP, Name: "docs"}},
		{"other", contract.Addon{Kind: contract.AddonSkill, Name: "go"}},
	} {
		if err := f.Put(put.room, put.item); err != nil {
			t.Fatal(err)
		}
	}
	check := func(room contract.RoomID, root, want bool) {
		t.Helper()
		if got, err := f.HasPackages(room, root); err != nil || got != want {
			t.Fatalf("room %s root %t: got %t, %v; want %t", room, root, got, err, want)
		}
	}
	check("r", false, true)
	check("other", false, false)
	check("empty", true, true)
	// On restart, load the metadata even for a room with an unreadable skill. Admission needs no further disk reads.
	f = Open(f.Layout)
	if err := os.RemoveAll(f.Layout.Data); err != nil {
		t.Fatal(err)
	}
	check("r", false, true)
	check("other", false, false)
	check("empty", true, true)
}

func TestUnreadablePackageScopeDoesNotLookEmpty(t *testing.T) {
	layout := box.Layout{Data: t.TempDir()}
	if err := os.MkdirAll(layout.Addons("r"), 0700); err != nil {
		t.Fatal(err)
	}
	f := Open(layout)
	if _, err := f.HasPackages("r", false); err == nil {
		t.Fatal("accepted a room whose add-on list could not be read")
	}
	if has, err := f.HasPackages("other", true); err != nil || has {
		t.Fatal(has, err)
	}
}

func TestAReplacementKeepsTheRootOnlyMark(t *testing.T) {
	f := &Files{Layout: box.Layout{Data: t.TempDir()}}
	skill := contract.Addon{Kind: contract.AddonSkill, Name: "one", RootOnly: true}
	if err := f.SaveSkill("", skill, archive(t, "one")); err != nil {
		t.Fatal(err)
	}
	skill.RootOnly = false
	if err := f.SaveSkill("", skill, archive(t, "one")); err != nil {
		t.Fatal(err)
	}
	if err := f.Put("", contract.Addon{Kind: contract.AddonMCP, Name: "m", Command: "x", RootOnly: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.Put("", contract.Addon{Kind: contract.AddonMCP, Name: "m", Command: "y"}); err != nil {
		t.Fatal(err)
	}
	items, err := f.List("")
	if err != nil || len(items) != 2 || !items[0].RootOnly || !items[1].RootOnly {
		t.Fatalf("%+v %v", items, err)
	}
	// The owner's own toggle still takes it off.
	if err := f.SetRootOnly("", contract.AddonSkill, "one", false); err != nil {
		t.Fatal(err)
	}
	if items, _ := f.List(""); slices.ContainsFunc(items, func(i contract.Addon) bool { return i.Kind == contract.AddonSkill && i.RootOnly }) {
		t.Fatal("the owner could not clear it")
	}
}

// A skill stored with the old single "host" reads as run-on [host], and the next write keeps it in the new form.
func TestAStoredSingleHostReadsAsRunOnHosts(t *testing.T) {
	f := &Files{Layout: box.Layout{Data: t.TempDir()}}
	path := f.Layout.Addons("")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"items":[{"kind":"skill","name":"hypruse","host":"omarchy"},{"kind":"skill","name":"plain"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	items, err := f.List("")
	if err != nil || len(items) != 2 || !slices.Equal(items[0].Hosts, []contract.HostName{"omarchy"}) || len(items[1].Hosts) != 0 {
		t.Fatalf("%+v %v", items, err)
	}
	if err := f.SetEnabled("", contract.AddonSkill, "plain", false); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), `"host"`) || !strings.Contains(string(data), `"hosts"`) {
		t.Fatalf("%s", data)
	}
}
