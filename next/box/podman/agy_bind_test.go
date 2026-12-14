package podman

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

func TestStandaloneLegacyBindsStayInert(t *testing.T) {
	const main = `{"ID":"MAIN","Name":"box_1","Box":"box_1","Pod":"","Status":"exited","PID":0,"Restart":"no","Mounts":[{"Type":"volume","Name":"dyna-box-box_1","Source":"/v/dyna-box-box_1/_data","Destination":"/box"},{"Type":"bind","Source":"/d/agy/antigravity","Destination":"/opt/agy/antigravity","RW":false},{"Type":"bind","Source":"/d/agy/accounts/main","Destination":"/opt/agy/account","RW":false}]}`
	snapshot := "root /v\nvolume box_1 dyna-box-box_1 4 1:2\nid MAIN\n" + main + "\ncomplete held\n"
	snapshot = strings.ReplaceAll(snapshot, "MAIN", strings.Repeat("1", 64))
	t.Run("ownership changes during inspection", func(t *testing.T) {
		r := &runner{}
		h := newTestHost(t, r)
		r.body = strings.ReplaceAll(snapshot, "/d/agy/", h.dataDir+"/agy/")
		h.restored = true
		write(t, h.socket, "fixture", 0600)
		var reads int64
		h.SetAgyWorkspaces(func(context.Context) (box.AgyWorkspaces, error) {
			reads++
			return box.AgyWorkspaces{Owners: map[contract.BoxID]box.AgyWorkspace{"box_1": {Box: "box_1", Updated: reads, BindOnly: true}}}, nil
		})
		i, err := h.InspectAgy(t.Context(), h.destination, "held")
		if err != nil {
			t.Fatal(err)
		}
		defer i.Release()
		if len(i.Retained) != 1 {
			t.Fatal("used stale workspace evidence")
		}
	})
	for _, tt := range []struct {
		name, from, to     string
		eligible, rejected bool
	}{
		{"inert", "", "", true, false},
		{"closing after begin", "", "", true, false},
		{"reserved after begin", "", "", false, false},
		{"no matching workspace", "", "", false, false},
		{"state", "4 1:2", "4 1:2:1:3:10", false, false},
		{"stack volume", "id ", "volume box_1 dyna-box-box_1-cache 4 1:3\nid ", false, false},
		{"never started", "exited", "created", false, false},
		{"pid", `"PID":0`, `"PID":1`, false, true},
		{"running", "exited", "running", false, true},
		{"restart", `"no"`, `"always"`, false, true},
		{"writable", "false", "true", false, true},
		{"alias", "/d/agy/antigravity", "/v/dyna-box-box_1/_data", false, true},
		{"pod", `"Pod":""`, `"Pod":"unknown"`, false, true},
		{"sidecar", `"Box":"box_1"`, `"Stack":"box_1"`, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workspace := box.AgyWorkspaces{Owners: map[contract.BoxID]box.AgyWorkspace{"box_1": {BindOnly: true}}}
			switch tt.name {
			case "no matching workspace":
				workspace = box.AgyWorkspaces{}
			case "closing after begin":
				workspace = box.AgyWorkspaces{Begun: true}
			case "reserved after begin":
				workspace = box.AgyWorkspaces{Begun: true, Retained: map[contract.BoxID]bool{"box_1": true}}
			}
			out := strings.Replace(snapshot, tt.from, tt.to, 1)
			retained, err := retainedNamespaces([]byte(out), "/d", "held", workspace)
			if (err != nil) != tt.rejected || err == nil && (len(retained) == 0) != tt.eligible {
				t.Fatalf("retained %v, err %v", retained, err)
			}
		})
	}
}

func TestRecreatePreservesLegacyDefinitionBeforeCutover(t *testing.T) {
	root, h := namespaceFixture(t)
	tools := fakeTools(t, map[string]string{"podman": `case "$1 $2" in
 'container exists') exit 0;;
 'container inspect') echo /opt/agy/account;;
 *) touch "$NS_ROOT/mutated"; exit 1;;
esac`})
	t.Setenv("PATH", tools+":"+os.Getenv("PATH"))
	write(t, root+"/locks/box-box_1.epoch", "4\n", 0600)
	err := h.CreateBox(t.Context(), box.ContainerSpec{Box: "box_1", Image: "new"}, nil, true)
	if err == nil || !strings.Contains(err.Error(), "legacy agy mounts held") {
		t.Fatalf("recreate: %v", err)
	}
	for _, volumes := range []bool{false, true} {
		if err := h.RemoveBox(t.Context(), "box_1", 4, volumes, ""); err == nil || !strings.Contains(err.Error(), "legacy agy mounts held") {
			t.Fatalf("close (volumes=%t): %v", volumes, err)
		}
	}
	if _, err := os.Stat(root + "/mutated"); !os.IsNotExist(err) || string(readNamespaceFile(t, root+"/locks/box-box_1.epoch")) != "4\n" {
		t.Fatal("touched old definition or advanced epoch")
	}
}
