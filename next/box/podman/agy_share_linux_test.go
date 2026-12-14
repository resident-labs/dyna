package podman

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"golang.org/x/sys/unix"
)

// Exercise the real inspection, SSH frame and forward gates. Replace only
// Podman, the manager and their proc metadata. The O_PATH, fdinfo and statx
// checks run on a real local directory with no mounted children.
type shareProofRunner struct {
	runner
	offers, proofs int
}

func (r *shareProofRunner) Run(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	if slices.Contains(args, "forward") {
		r.offers++
	}
	if strings.Contains(args[len(args)-1], "dyna-agy-retained") {
		r.proofs++
		out, err := (nativeShellRunner{}).Run(ctx, input, args...)
		if strings.Contains(string(out), "dyna-share-v1") || strings.Contains(string(out), "PRIVATE") {
			return nil, fmt.Errorf("leaked share evidence")
		}
		return out, err
	}
	return r.runner.Run(ctx, input, args...)
}

func TestColdShareProof(t *testing.T) {
	root := t.TempDir() + "/data root"
	mount := (box.Layout{HostData: root}).HostShareMount()
	write(t, root+"/volumes/.keep", "", 0600)
	if err := os.MkdirAll(mount, 0700); err != nil {
		t.Fatal(err)
	}
	var local, unique unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, mount, 0, unix.STATX_MNT_ID_UNIQUE, &unique); err != nil || unique.Mask&unix.STATX_MNT_ID_UNIQUE == 0 {
		t.Skip("kernel lacks non-recycling mount IDs")
	}
	if err := unix.Statx(unix.AT_FDCWD, mount, 0, unix.STATX_MNT_ID, &local); err != nil {
		t.Fatal(err)
	}
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FIXTURE_PERL", perl)
	t.Setenv("ROOT", root)
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	t.Setenv("TEST_PROC", root+"/host")
	write(t, root+"/perl", `#!/bin/bash
set -eu
if [[ $1 == -e ]]; then
 script=${2/'my $proc = "/proc";'/'my $proc = $ENV{TEST_PROC};'}
 shift 2
 exec "$FIXTURE_PERL" -e "$script" "$@"
fi
exec "$FIXTURE_PERL" "$@"`, 0700)
	write(t, root+"/pgrep", "#!/bin/bash\nexit 1", 0700)
	write(t, root+"/realpath", `#!/bin/bash
if [[ $3 == "$ROOT/share/rooms/"* ]]; then
 echo lookup >> "$ROOT/lookups"
 [[ $MODE == local ]] || exit 99
fi
exec /usr/bin/realpath "$@"`, 0700)
	write(t, root+"/systemctl", `#!/bin/bash
set -eu
[[ $* == '--user show --all --no-pager --property=Id,ActiveState,SubState,NotifyAccess,MainPID,ControlGroup,InvocationID,StatusText dyna-share.service' ]]
if [[ $MODE == revoke && -e $ROOT/notified ]]; then rm -f "$RECEIPT"; fi
if [[ $MODE == drift && -e $ROOT/notified ]]; then sed 's/1111/2222/g' "$ROOT/service"; else cat "$ROOT/service"; fi
touch "$ROOT/notified"
[[ $MODE != unavailable ]]`, 0700)
	write(t, root+"/podman", `#!/bin/bash
set -eu
case "$1 $2" in
 'ps -aq') printf '%064d\n' 5;;
 'pod ps') ;;
 'volume ls') if [[ $6 != label=dyna.stack && -d $ROOT/locks ]]; then echo dyna-box-box_1; fi;;
 'volume inspect') printf '["dyna-box-box_1","local",0,"%s/volumes/dyna-box-box_1/_data",""]\n' "$ROOT";;
 'info --format') echo "$ROOT/volumes";;
 'container inspect') cat "$ROOT/meta";;
 'unshare perl') shift; export TEST_PROC=$ROOT/peer; exec "$@";;
 *) exit 125;;
esac`, 0700)
	const ident = "01M9RE4RSXBAAD7J8F25ZKZMQQ"
	src := mount + "/room_" + ident + "/shared"
	bind := fmt.Sprintf(`{"Type":"bind","Source":%q,"Destination":"/box/shared","RW":true}`, src)
	meta := fmt.Sprintf(`{"ID":"%064d","Name":"run_%s","Box":"","Stack":"","Infra":false,"Pod":"","Status":"running","Mounts":[%s]}`, 5, ident, bind)
	const invocation = "11111111111111111111111111111111"
	const device = "dyna-share-v1-0123456789abcdef0123456789abcdef"
	const group = "/user.slice/user@1000.service/app.slice/dyna-share.service"
	service := fmt.Sprintf("ActiveState=active\nSubState=running\nId=dyna-share.service\nNotifyAccess=main\nMainPID=42\nControlGroup=%s\nInvocationID=%s\nStatusText=dyna-share-v1:%s:%d:%s\n", group, invocation, invocation, unique.Mnt_id, device)
	uid := os.Geteuid()
	write(t, root+"/host/42/stat", "42 (dyna) S 1 "+strings.Repeat("0 ", 17)+"123\n", 0600)
	write(t, root+"/host/42/status", fmt.Sprintf("Uid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid), 0600)
	write(t, root+"/host/42/cgroup", "0::"+group+"\n", 0600)
	write(t, root+"/host/sys/kernel/random/boot_id", "12345678-abcd-0000-0000-000000000000\n", 0600)
	for who, ns := range map[string]string{"host/self": "mnt:[42]", "host/42": "mnt:[42]", "peer/self": "mnt:[43]"} {
		path := root + "/" + who + "/ns"
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(ns, path+"/mnt"); err != nil {
			t.Fatal(err)
		}
	}
	base := "999991 0 8:1 / / rw - ext4 /dev/fixture rw\n999993 999991 0:4 net:[12345] /run/netns/foo rw - nsfs nsfs rw\n"
	escaped := strings.ReplaceAll(mount, " ", `\040`)
	table := base + fmt.Sprintf("%d 999991 0:500 / %s rw shared:1 - fuse.rclone %s rw,user_id=%d,allow_other\n", local.Mnt_id, escaped, device, uid)
	write(t, root+"/meta", meta, 0600)
	write(t, root+"/service", service, 0600)
	for _, who := range []string{"host/self", "host/42", "peer/self"} {
		write(t, root+"/"+who+"/mountinfo", table, 0600)
	}
	r := &shareProofRunner{runner: runner{dead: true}}
	h, err := New("user@fixture", t.TempDir(), "host", r, root)
	if err != nil {
		t.Fatal(err)
	}
	a := box.AgyAdmission{Registration: 1, Destination: h.destination, Cutover: "held"}
	h.SetAgyAdmission(func(context.Context, bool) (box.AgyAdmission, func(), error) { return a, func() {}, nil })
	forward := box.Forward{HostPath: root + "/sock/share.sock", EnginePath: root + "/engine/share.sock"}
	check := func(mode string, initial bool, stage string) {
		t.Helper()
		t.Setenv("MODE", mode)
		r.offers = 0
		r.proofs = 0
		r.dead = true
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var err error
		if initial {
			err = h.AddForward(ctx, forward)
		} else {
			_, err = h.run(ctx, "heartbeat")
		}
		want := 0
		if stage == "" {
			want = 1
		}
		if r.proofs != 1 || r.offers != want || InventoryStage(err) != stage || h.AgyProven(a) != (want == 1) {
			t.Fatalf("%s: proofs=%d, forwards=%d, stage=%q (%v), want %q", mode, r.proofs, r.offers, InventoryStage(err), err, stage)
		}
	}
	check("unavailable", true, "share-mount")
	check("cold", true, "")
	if err := os.Remove(root + "/notified"); err != nil {
		t.Fatal(err)
	}
	check("drift", false, "share-mount")
	check("replay", false, "")
	// Session containers have an owned /box parent and hold both grants
	// during inspection. They can be stopped while the share stays mounted.
	for _, ext := range []string{"lock", "rotate", "epoch"} {
		write(t, root+"/locks/box-box_1."+ext, "1\n", 0600)
	}
	volume := root + "/volumes/dyna-box-box_1/_data"
	write(t, volume+"/.keep", "", 0600)
	for _, state := range []string{"running", "exited"} {
		session := fmt.Sprintf(`{"ID":"%064d","Name":"box_1","Box":"box_1","Status":%q,"Mounts":[{"Type":"volume","Source":%q,"Destination":"/box","Name":"dyna-box-box_1"},%s]}`, 5, state, volume, bind)
		write(t, root+"/meta", session, 0600)
		check(state, false, "")
	}
	write(t, root+"/meta", meta, 0600)
	if err := os.Rename(mount, mount+"-target"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(mount+"-target", mount); err != nil {
		t.Fatal(err)
	}
	check("symlinked root", false, "share-mount")
	if err := os.Remove(mount); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(mount+"-target", mount); err != nil {
		t.Fatal(err)
	}
	noMount := strings.ReplaceAll(base, "999991", fmt.Sprint(local.Mnt_id))
	for _, tc := range []struct{ name, file, from, to string }{
		{"host only", "peer/self/mountinfo", table, noMount},
		{"stale Podman copy", "host/self/mountinfo", table, noMount},
		{"missing status", "service", "StatusText", "PRIVATE"},
		{"stale invocation", "service", "InvocationID=1111", "InvocationID=2222"},
		{"access", "service", "Access=main", "Access=all"},
		{"duplicate", "service", "Id=", "Id=dyna-share.service\nId="},
		{"other service", "service", "MainPID=42", "MainPID=43"},
		{"recycled mount", "service", fmt.Sprintf(":%d:", unique.Mnt_id), ":1:"},
		{"old mount", "host/self/mountinfo", device, "share:"},
		{"subtree", "host/42/mountinfo", "0:500 / ", "0:500 /other "},
		{"mapped elsewhere", "peer/self/mountinfo", "0:500", "0:501"},
		{"bad escape", "host/self/mountinfo", `\040`, `\444`},
		{"wrong owner", "host/self/mountinfo", "user_id=", "user_id=98"},
		{"nested", "peer/self/mountinfo", base, base + "999992 999991 1:1 / " + escaped + "/sub rw - ext4 /dev/sub rw\n"},
		{"shadow", "host/self/mountinfo", base, base + "999992 999991 1:1 / " + escaped + " rw - ext4 /dev/sub rw\n"},
		{"alias", "host/self/mountinfo", base, base + "999992 999991 0:500 / /other rw - ext4 /dev/sub rw\n"},
		{"truncated", "peer/self/mountinfo", "allow_other\n", "allow_other"},
		{"wrong group", "host/42/cgroup", group, "/other"},
	} {
		path := root + "/" + tc.file
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		write(t, path, strings.Replace(string(b), tc.from, tc.to, 1), 0600)
		check(tc.name, false, "share-mount")
		write(t, path, string(b), 0600)
	}
	// Approved legacy mounts are a separate path: the service does not
	// notify, and only the operator can pin the reviewed launch incarnation.
	layout := box.Layout{Data: t.TempDir()}
	h.SetShareApproval(layout)
	path := layout.LegacyShareApproval(h.destination)
	t.Setenv("RECEIPT", path)
	old := strings.Replace(service, "NotifyAccess=main", "NotifyAccess=none", 1)
	old = old[:strings.Index(old, "StatusText=")] + "StatusText=\n"
	write(t, root+"/service", old, 0600)
	for _, who := range []string{"host/self", "host/42", "peer/self"} {
		write(t, root+"/"+who+"/mountinfo", strings.Replace(table, device, "share:", 1), 0600)
	}
	const exe = "reviewed Dyna binary"
	write(t, root+"/host/42/exe", exe, 0600)
	argv := []string{root + "/bin/current/dyna", "share", "mount", "--server", root + "/sock/share.sock", "--dir", mount, "--cache", root + "/share/cache", ""}
	write(t, root+"/host/42/cmdline", strings.Join(argv, "\x00"), 0600)
	write(t, root+"/host/42/environ", "PRIVATE=private\x00PATH=/bin\x00", 0600)
	write(t, root+"/host/42/fdinfo/9", "mnt_id:\t777\nfuse_connection:\t500\n", 0600)
	if err := os.Mkdir(root+"/host/42/fd", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/fuse", root+"/host/42/fd/9"); err != nil {
		t.Fatal(err)
	}
	seal := fmt.Sprintf("dyna-share-legacy-v1:12345678-abcd-0000-0000-000000000000:%s:%d:%x", invocation, unique.Mnt_id, sha256.Sum256([]byte(exe)))
	receipt := fmt.Sprintf("%x\n", sha256.Sum256([]byte(seal)))
	write(t, layout.LegacyShareApproval("other-host"), receipt, 0600)
	check("other destination", false, "share-mount")
	write(t, path, receipt, 0600)
	check("approved legacy", false, "")
	for _, tc := range []struct{ name, file, from, to string }{
		{"wrong executable", "host/42/exe", exe, "different"},
		{"other invocation", "service", "1111", "2222"},
		{"other boot", "host/sys/kernel/random/boot_id", "1234", "2345"},
		{"unexpected notification", "service", "StatusText=", "StatusText=stale"},
		{"not legacy", "service", "Access=none", "Access=main"},
		{"wrong argv", "host/42/cmdline", "--dir", "--links"},
		{"global links", "host/42/environ", "PRIVATE=private", "RCLONE_LINKS=true"},
		{"VFS links", "host/42/environ", "PATH=/bin", "RCLONE_VFS_LINKS=1"},
		{"loader", "host/42/environ", "PATH=/bin", "LD_PRELOAD=x"},
		{"missing connection", "host/42/fdinfo/9", "fuse_connection", "mnt_id"},
		{"other connection", "host/42/fdinfo/9", "500", "501"},
		{"ambiguous connection", "host/42/fdinfo/9", "500", "500\nfuse_connection:\t500"},
	} {
		f := root + "/" + tc.file
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		write(t, f, strings.Replace(string(b), tc.from, tc.to, 1), 0600)
		check(tc.name, false, "share-mount")
		write(t, f, string(b), 0600)
	}
	if err := os.Remove(root + "/notified"); err != nil {
		t.Fatal(err)
	}
	check("revoke", false, "share-mount")
	stale := strings.Replace(seal, fmt.Sprintf(":%d:", unique.Mnt_id), ":1:", 1)
	write(t, path, fmt.Sprintf("%x\n", sha256.Sum256([]byte(stale))), 0600)
	check("reused mount number", false, "share-mount")
	if _, err := os.Stat(root + "/lookups"); !os.IsNotExist(err) {
		t.Fatal("descended into a mounted share")
	}
	for _, who := range []string{"host/self", "peer/self"} {
		write(t, root+"/"+who+"/mountinfo", noMount, 0600)
	}
	check("local", false, "")
	if _, err := os.Stat(root + "/lookups"); err != nil {
		t.Fatal("unmounted source escaped ordinary canonicalization")
	}
}

func TestShareBindContract(t *testing.T) {
	const id = "01M9RE4RSXBAAD7J8F25ZKZMQQ"
	const mount = "/host/share/rooms"
	const src = mount + "/room_" + id + "/shared"
	const bind = `{"Type":"bind","Source":"` + src + `","Destination":"/box/shared","RW":true}`
	const volume = `{"Type":"volume","Destination":"/box","Name":"dyna-box-box_1"}`
	const run = `{"Box":"","Name":"run_` + id + `","Stack":"","Pod":"","Infra":false,"Mounts":[` + bind + `]}`
	const session = `{"Box":"box_1","Status":"running","Mounts":[` + volume + `,` + bind + `]}`
	for name, input := range map[string]string{
		"run": run, "running": session, "stopped": strings.Replace(session, "running", "exited", 1), "multiple": run + "\n" + session,
		"bad room":              strings.Replace(run, "room_0", "room_8", 1),
		"bad run":               strings.Replace(run, "run_", "foreign_", 1),
		"source child":          strings.Replace(run, src, src+"/file", 1),
		"source alias":          strings.Replace(run, src, mount+"/./room_"+id+"/shared", 1),
		"source parent":         strings.Replace(run, src, mount, 1),
		"bad byte":              strings.Replace(run, src, src+`\u0000`, 1),
		"destination child":     strings.Replace(run, "/box/shared", "/box/shared/file", 1),
		"sensitive destination": strings.Replace(run, "/box/shared", "/opt/agy", 1),
		"readonly":              strings.Replace(run, "true", "false", 1),
		"duplicate":             strings.Replace(run, bind, bind+","+bind, 1),
		"ancestor":              strings.Replace(run, bind, volume+","+bind, 1),
		"another volume":        strings.Replace(session, "dyna-box-box_1", "dyna-box-box_2", 1),
		"overmount":             strings.Replace(session, bind, bind+`,{"Type":"tmpfs","Destination":"/box/shared/other"}`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("perl", "-e", agyBindSources, "--", mount, fmt.Sprint(len(input)))
			cmd.Stdin = strings.NewReader(input + "\n")
			out, err := cmd.Output()
			valid := name == "run" || name == "running" || name == "stopped" || name == "multiple"
			if valid && (err != nil || string(out) != "S"+src+"\ncomplete\n") || !valid && (err == nil || len(out) > 0) {
				t.Fatalf("output %q, err %v", out, err)
			}
		})
	}
}

func TestLegacyShareApproval(t *testing.T) {
	h := &Host{destination: "user@fixture"}
	h.SetShareApproval(box.Layout{Data: t.TempDir()})
	path := h.shareApproval
	good := strings.Repeat("1", 64) + "\n"
	for _, bad := range []string{good[:64], good + "\n", strings.Repeat("X", 64) + "\n"} {
		write(t, path, bad, 0600)
		if h.legacyShareApproval() != "" {
			t.Fatal("invalid receipt")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	write(t, path, good, 0644)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if h.legacyShareApproval() != "" {
		t.Fatal("non-private receipt")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	write(t, path+"-target", good, 0600)
	if err := os.Symlink(path+"-target", path); err != nil {
		t.Fatal(err)
	}
	if h.legacyShareApproval() != "" {
		t.Fatal("symlinked receipt")
	}
}
