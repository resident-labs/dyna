package runtime

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/images"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/box/skills"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/compose"
	enginegit "github.com/resident-labs/dyna/engine/git"
	engineimages "github.com/resident-labs/dyna/engine/images"
	"github.com/resident-labs/dyna/engine/store"
)

type aheadStore struct {
	boxStore
	hosts []box.Host
	rooms map[contract.RoomID][]contract.RepoName
}

func (s aheadStore) Hosts(context.Context) ([]box.Host, error) { return s.hosts, nil }
func (aheadStore) Services(context.Context, contract.RoomID) ([]store.ServiceRow, error) {
	return nil, nil
}
func (aheadStore) PinWorkflowImage(context.Context, contract.SessionID, string) (string, error) {
	return "", nil
}
func (s aheadStore) OpenRooms(context.Context) ([]contract.RoomID, error) {
	var rooms []contract.RoomID
	for room := range s.rooms {
		rooms = append(rooms, room)
	}
	slices.Sort(rooms)
	return rooms, nil
}
func (s aheadStore) RoomRepos(_ context.Context, room contract.RoomID) ([]contract.RoomRepo, error) {
	var repos []contract.RoomRepo
	for _, repo := range s.rooms[room] {
		repos = append(repos, contract.RoomRepo{Repo: repo})
	}
	return repos, nil
}
func (s aheadStore) Session(context.Context, contract.SessionID) (store.Session, error) {
	return store.Session{Room: "room_1", Repo: "owner/repo"}, nil
}

// aheadHost answers as a host where no image exists yet, and records each command in order.
type aheadHost struct {
	mu       sync.Mutex
	commands []string
	have     map[string]bool // images on the host, when the test tracks them; nil means none
	hold     chan struct{}   // when set, each podman build waits for a receive from it
}

func (r *aheadHost) Run(_ context.Context, _ []byte, args ...string) ([]byte, error) {
	if slices.Contains(args, "-O") || slices.Contains(args, "-M") {
		return nil, nil
	}
	command := args[len(args)-1]
	r.mu.Lock()
	r.commands = append(r.commands, command)
	r.mu.Unlock()
	body, status := "", 0
	switch {
	case strings.Contains(command, "'image' 'exists'"):
		status = 1
		r.mu.Lock()
		for tag := range r.have {
			if strings.HasSuffix(command, "'"+tag+"'") {
				status = 0
			}
		}
		r.mu.Unlock()
	case strings.Contains(command, "'podman' 'build'") && r.have != nil:
		if r.hold != nil {
			<-r.hold
		}
		_, rest, _ := strings.Cut(command, "'-t' '")
		tag, _, _ := strings.Cut(rest, "'")
		r.mu.Lock()
		r.have[tag] = true
		r.mu.Unlock()
	case strings.Contains(command, "'podman' 'images'"):
		body = "[]"
	}
	return []byte(fmt.Sprintf("%sDYNA-END %020d %03d\n", body, len(body), status)), nil
}

func (r *aheadHost) count(part string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, command := range r.commands {
		if strings.Contains(command, part) {
			n++
		}
	}
	return n
}

// aheadGit is a mirror where owner/missing has no mirror at all.
type aheadGit struct{}

func (aheadGit) Run(_ context.Context, _ []string, args ...string) ([]byte, error) {
	if strings.Contains(args[1], "missing") {
		return nil, errors.New("not a git repository")
	}
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "ls-tree -r -l"):
		return []byte("100644 blob ccc      33\tContainerfile\n"), nil
	case strings.Contains(joined, "ls-tree HEAD .dyna/images"):
		return []byte("040000 tree aaa\t.dyna/images\n"), nil
	case strings.Contains(joined, "ls-tree aaa"):
		return []byte("040000 tree bbb\tlegacy\n"), nil
	case strings.Contains(joined, "archive"):
		return aheadLegacyTar, nil
	}
	return nil, nil
}

type aheadEvents struct{}

func (aheadEvents) Record(context.Context, contract.RoomID, contract.EventBody) error { return nil }

func newAheadBoxes(t *testing.T, r *aheadHost, hosts []box.Host, rooms map[contract.RoomID][]contract.RepoName) *Boxes {
	t.Helper()
	b := &Boxes{Store: aheadStore{hosts: hosts, rooms: rooms}, Mirror: &enginegit.Mirror{Layout: box.Layout{Data: t.TempDir(), HostData: "/host"}, Runner: aheadGit{}}, Images: &engineimages.Builder{Recorder: aheadEvents{}, Now: time.Now}}
	b.RoomImages = &engineimages.Store{Layout: b.Mirror.Layout}
	archive := skills.NewArchive()
	if err := archive.Add("Containerfile", 0o600, []byte("ARG DYNA_BASE\nFROM ${DYNA_BASE}\n")); err != nil {
		t.Fatal(err)
	}
	packed, err := archive.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	for room := range rooms {
		if _, err := b.RoomImages.Save(room, "toolchain", packed); err != nil {
			t.Fatal(err)
		}
	}
	b.hosts = make(map[contract.HostName]*podman.Host)
	for _, host := range hosts {
		h, err := podman.New("user@host", t.TempDir(), string(host.Name), r, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		b.hosts[host.Name] = h
	}
	return b
}

func TestBuildAheadBuildsBaseAndEachRepositoryImageThenPrunes(t *testing.T) {
	r := &aheadHost{}
	b := newAheadBoxes(t, r, []box.Host{{Name: "one", State: box.HostReady}}, map[contract.RoomID][]contract.RepoName{"room_1": {"owner/repo"}, "room_2": {"owner/repo"}})
	b.BuildAhead(context.Background())
	if r.count("'-t' 'dyna-base:") == 0 || r.count("'-t' 'dyna-img-toolchain:") == 0 {
		t.Fatalf("commands %v", r.commands)
	}
	if r.count("'podman' 'images'") != 1 {
		t.Fatalf("no prune after the builds: %v", r.commands)
	}
	if last := r.commands[len(r.commands)-1]; !strings.Contains(last, "'podman' 'images'") {
		t.Fatalf("prune ran before the builds ended: %s", last)
	}
}

func TestBuildAheadCoversComposeImages(t *testing.T) {
	r := &aheadHost{}
	b := newAheadBoxes(t, r, []box.Host{{Name: "one", State: box.HostReady}}, map[contract.RoomID][]contract.RepoName{"room_1": {"owner/repo"}})
	path, err := b.Mirror.Layout.Git("owner/repo")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	b.Compose = &compose.Files{Layout: b.Mirror.Layout, Repo: b.Mirror, Images: b.RoomImages}
	dir := b.Compose.Layout.Compose("room_1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"good":   "services:\n  agent: {}\n  db:\n    image: postgres:16\n",
		"broken": "services:\n  agent: {}\n  db:\n    image: a\n    privileged: true\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	b.BuildAhead(context.Background())
	if r.count("podman pull") == 0 || r.count("podman create --replace") == 0 {
		t.Fatalf("the sidecar image was not pulled and warmed: %v", r.commands)
	}
	if last := r.commands[len(r.commands)-1]; !strings.Contains(last, "'podman' 'images'") {
		t.Fatalf("a broken file stopped the pass: %s", last)
	}
}

func TestBuildAheadSkipsHostsThatAreNotReady(t *testing.T) {
	r := &aheadHost{}
	b := newAheadBoxes(t, r, []box.Host{{Name: "down", State: box.HostUnreachable}}, nil)
	b.BuildAhead(context.Background())
	if len(r.commands) != 0 {
		t.Fatalf("commands %v", r.commands)
	}
}

func TestBuildAheadLeavesRoomsTheHostDoesNotServe(t *testing.T) {
	r := &aheadHost{}
	b := newAheadBoxes(t, r, []box.Host{{Name: "one", State: box.HostReady, Rooms: []contract.RoomID{"room_2"}}}, map[contract.RoomID][]contract.RepoName{"room_1": {"owner/repo"}})
	b.BuildAhead(context.Background())
	if r.count("dyna-img-") != 0 {
		t.Fatalf("built another room's image: %v", r.commands)
	}
	if r.count("'-t' 'dyna-base:") == 0 {
		t.Fatalf("no base build: %v", r.commands)
	}
}

func TestBuildAheadCarriesOnPastARepositoryWithoutAMirror(t *testing.T) {
	r := &aheadHost{}
	b := newAheadBoxes(t, r, []box.Host{{Name: "one", State: box.HostReady}}, map[contract.RoomID][]contract.RepoName{"room_1": {"owner/missing"}, "room_2": {"owner/repo"}})
	b.BuildAhead(context.Background())
	if r.count("'-t' 'dyna-img-toolchain:") == 0 || r.count("'podman' 'images'") != 1 {
		t.Fatalf("one bad repository stopped the pass: %v", r.commands)
	}
}

// A new box and a box swapped at wake both call CurrentImage, so it must agree with what was built ahead.
func TestBuildAheadMakesTheTagABoxWillAskFor(t *testing.T) {
	r := &aheadHost{}
	b := newAheadBoxes(t, r, []box.Host{{Name: "one", State: box.HostReady}}, map[contract.RoomID][]contract.RepoName{"room_1": {"owner/repo"}})
	b.BuildAhead(context.Background())
	image, err := b.CurrentImage(context.Background(), "ses_1", "one", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(image.Tag, "dyna-img-toolchain:") || r.count("'-t' '"+image.Tag+"'") == 0 {
		t.Fatalf("box asks for %s, which was not built ahead: %v", image.Tag, r.commands)
	}
	base, err := b.hosts["one"].BuildBase(context.Background(), images.BaseContainerfile)
	if err != nil || r.count("'-t' '"+base+"'") == 0 {
		t.Fatalf("base %s: %v", base, err)
	}
}

// A deploy that changes dyna-base, as resident-labs/dyna#2630 did, must not hold up the wake of a box that has an image: it starts
// on that image while the new one builds, and takes the new one at its next start. A new box, or one whose image is gone, waits.
func TestAWakeDoesNotWaitForANewImage(t *testing.T) {
	r := &aheadHost{have: map[string]bool{"dyna-img-toolchain:old": true}, hold: make(chan struct{})}
	b := newAheadBoxes(t, r, []box.Host{{Name: "one", State: box.HostReady}}, map[contract.RoomID][]contract.RepoName{"room_1": {"owner/repo"}})
	b.Context = context.Background()
	// The deploy restarted the engine: the room's image was saved before it, not since.
	b.RoomImages = &engineimages.Store{Layout: b.RoomImages.Layout}
	image, err := b.CurrentImage(context.Background(), "ses_1", "one", "dyna-img-toolchain:old")
	if err != nil || image.Tag != "dyna-img-toolchain:old" {
		t.Fatalf("waking box got %+v, %v; want its own image at once", image, err)
	}
	// The new images build in the background, base then the room's, and the wake did not wait for them.
	r.hold <- struct{}{}
	r.hold <- struct{}{}
	for building := true; building; {
		building = false
		b.building.Range(func(any, any) bool { building = true; return false })
		time.Sleep(time.Millisecond)
	}
	image, err = b.CurrentImage(context.Background(), "ses_1", "one", "dyna-img-toolchain:old")
	if err != nil || !strings.HasPrefix(image.Tag, "dyna-img-toolchain:") || image.Tag == "dyna-img-toolchain:old" {
		t.Fatalf("next start got %+v, %v; want the new image", image, err)
	}
	// A box whose image was pruned builds and waits, as a new box does, and so does a box in a room whose image was just saved.
	r.mu.Lock()
	r.have = map[string]bool{}
	r.mu.Unlock()
	got := make(chan box.Image)
	go func() {
		image, _ := b.CurrentImage(context.Background(), "ses_1", "one", "dyna-img-toolchain:gone")
		got <- image
	}()
	r.hold <- struct{}{}
	r.hold <- struct{}{}
	if image := <-got; image.Tag == "dyna-img-toolchain:gone" || image.Tag == "" {
		t.Fatalf("box with no image got %+v", image)
	}
	r.mu.Lock()
	r.have = map[string]bool{podman.BaseTag(images.BaseContainerfile): true, "dyna-img-toolchain:old": true}
	r.mu.Unlock()
	archive := skills.NewArchive()
	if err := archive.Add("Containerfile", 0o600, []byte("ARG DYNA_BASE\nFROM ${DYNA_BASE}\nRUN true\n")); err != nil {
		t.Fatal(err)
	}
	packed, err := archive.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.RoomImages.Save("room_1", "toolchain", packed); err != nil {
		t.Fatal(err)
	}
	go func() {
		image, _ := b.CurrentImage(context.Background(), "ses_1", "one", "dyna-img-toolchain:old")
		got <- image
	}()
	// It waits for however many builds the saved image takes.
	for {
		select {
		case r.hold <- struct{}{}:
			continue
		case image := <-got:
			if image.Tag == "dyna-img-toolchain:old" || image.Tag == "" {
				t.Fatalf("a refresh after an image save got %+v; want the saved image", image)
			}
		}
		break
	}
	// With the saved image on the host, a wake in that room gets it at once, even while another build holds the host.
	go b.hosts["one"].Build(context.Background(), "other:tag", "", nil)
	time.Sleep(100 * time.Millisecond)
	go func() {
		image, _ := b.CurrentImage(context.Background(), "ses_1", "one", "dyna-img-toolchain:old")
		got <- image
	}()
	select {
	case image := <-got:
		if image.Tag == "dyna-img-toolchain:old" {
			t.Fatalf("a wake after the save got the old image")
		}
	case <-time.After(5 * time.Second):
		t.Errorf("a wake in a room with a saved image waited behind another build, though its image was on the host")
		r.hold <- struct{}{}
		<-got
	}
	r.hold <- struct{}{}
}

// aheadLegacyTar is what git archive gives for a repository image folder holding just a Containerfile.
var aheadLegacyTar = func() []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := "ARG DYNA_BASE\nFROM ${DYNA_BASE}\n"
	if err := errors.Join(tw.WriteHeader(&tar.Header{Name: "Containerfile", Mode: 0o644, Size: int64(len(body))}), func() error { _, err := tw.Write([]byte(body)); return err }(), tw.Close()); err != nil {
		panic(err)
	}
	return buf.Bytes()
}()

// A repository whose mirror came after the migration at start is migrated at its first use, so its room does not lose its image.
func TestFirstUseMigratesARepositoryWhoseMirrorCameLate(t *testing.T) {
	r := &aheadHost{}
	b := newAheadBoxes(t, r, []box.Host{{Name: "one", State: box.HostReady}}, map[contract.RoomID][]contract.RepoName{"room_1": {"owner/repo"}})
	b.Layout = b.Mirror.Layout
	if err := os.RemoveAll(b.Layout.Images("room_1")); err != nil {
		t.Fatal(err)
	}
	path, err := b.Mirror.Layout.Git("owner/repo")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	b.Migrator = &engineimages.Migrator{Store: b.RoomImages, Rooms: aheadStore{rooms: map[contract.RoomID][]contract.RepoName{"room_1": {"owner/repo"}}}, Source: engineimages.Source{Cloned: b.Mirror.Cloned, Refresh: func(context.Context, contract.RepoName) error { return nil }, Dir: b.Mirror.Layout.Git, Runner: aheadGit{}}}
	b.BuildAhead(context.Background())
	if r.count("'-t' 'dyna-img-legacy:") == 0 {
		t.Fatalf("the repository's image was not brought over and built: %v", r.commands)
	}
}
