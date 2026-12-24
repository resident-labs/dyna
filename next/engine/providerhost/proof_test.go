package providerhost

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAgyLaunchRequiresIsolationAndReadiness(t *testing.T) {
	for _, broken := range []string{"failed-probe", "changed-id", "missing-capture", "changed-process", "receipt-failure", "bad-run"} {
		t.Run(broken, func(t *testing.T) {
			s, a := proofFixture(t)
			t.Setenv("FAKE_RECEIPT_BLOCK", filepath.Dir(s.Layout.ProviderBoot(identity(a))))
			if err := os.WriteFile(filepath.Join(s.Layout.Data, broken), []byte("bad"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.Start(t.Context(), a); err == nil {
				t.Fatal("unproved launch succeeded")
			} else if broken == "missing-capture" && err != ErrRuntimeLost {
				t.Fatal("provider startup disclosed smoke diagnostics")
			}
		})
	}
}

func TestStopPublishedAfterLostBoot(t *testing.T) {
	ctx := t.Context()
	s, a := proofFixture(t)
	if err := s.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	restart := &Supervisor{Layout: s.Layout}
	id, _, err := restart.receipt(a)
	if err != nil || id == "" {
		t.Fatal(id, err)
	}
	initial := logCalls(t)
	for range 2 { // including a crash after physical removal but before the CAS
		if err := restart.StopPublished(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	calls := strings.TrimPrefix(logCalls(t), initial)
	if strings.Count(calls, "rm --force --time=5 "+id+"\n") != 1 || strings.Contains(calls, "manager ") || strings.Contains(calls, "run ") {
		t.Fatal(calls)
	}
	if got, err := os.ReadFile(s.Layout.HostAgyToken(string(a.Account))); err != nil || string(got) != "synthetic-only" {
		t.Fatal("stop changed sign-in")
	}
	if err := os.Remove(s.Layout.ProviderBoot(identity(a))); err != nil {
		t.Fatal(err)
	}
	if err := restart.StopPublished(ctx, a); err == nil {
		t.Fatal("accepted absence without a receipt")
	}
}

func TestStopPublishedRequiresReceiptAtRemoval(t *testing.T) {
	for _, fault := range []string{"missing", "damaged", "changed ID", "foreign label", "renamed", "unknown", "bad-inspect", "stuck"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			s, a := proofFixture(t)
			if err := s.Start(ctx, a); err != nil {
				t.Fatal(err)
			}
			restart := &Supervisor{Layout: s.Layout}
			id, _, err := restart.receipt(a)
			if err != nil || id == "" {
				t.Fatal(id, err)
			}
			root := s.Layout.Data
			receipt := s.Layout.ProviderBoot(identity(a))
			container := filepath.Join(root, name(a))
			switch fault {
			case "missing":
				err = os.Remove(receipt)
			case "damaged":
				err = os.WriteFile(receipt, []byte(id+" bad"), 0600)
			case "changed ID":
				err = os.WriteFile(container, []byte(strings.Repeat("1", 64)+" true "+identity(a)), 0600)
			case "foreign label":
				err = os.WriteFile(container, []byte(id+" true other"), 0600)
			case "renamed":
				err = os.Rename(container, filepath.Join(root, "renamed"))
			default:
				err = os.WriteFile(filepath.Join(root, fault), nil, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := restart.StopPublished(ctx, a); err == nil {
				t.Fatal("accepted an unverified stop")
			}
			if _, err := os.Stat(filepath.Join(s.Layout.ProviderScratch(), identity(a))); err != nil {
				t.Fatal("uncertain removal discarded provider scratch", err)
			}
			if fault != "stuck" && strings.Contains(logCalls(t), "rm --force") {
				t.Fatal("removed an unverified container")
			}
			if fault == "missing" {
				// The ordinary switch path can still clean up a launch interrupted
				// before its receipt was written.
				if err := restart.Stop(ctx, a); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestAgyAdoptsExistingReceiptAfterDeploy(t *testing.T) {
	for _, fault := range []string{"plain", "agy2", "damaged", "missing", "rebooted", "changed-id"} {
		t.Run(fault, func(t *testing.T) {
			s, a := proofFixture(t)
			if err := s.Start(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			id, boot, err := s.receipt(a)
			if err != nil {
				t.Fatal(err)
			}
			claim := s.Layout.ProviderBoot(identity(a))
			switch fault {
			case "plain":
			case "agy2":
				err = os.WriteFile(claim, []byte("agy2 "+strings.Repeat("1", 64)+" "+id+" "+boot), 0600)
			case "damaged":
				err = os.WriteFile(claim, []byte("agy2 broken "+id+" "+boot), 0600)
			case "missing":
				err = os.Remove(claim)
			case "changed-id":
				err = os.WriteFile(filepath.Join(s.Layout.Data, name(a)), []byte(strings.Repeat("3", 64)+" true "+identity(a)), 0600)
			default:
				err = os.WriteFile(filepath.Join(s.Layout.Data, fault), nil, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := logCalls(t)
			restart := &Supervisor{Layout: s.Layout, Binary: s.Binary + ".new"}
			err = restart.Start(t.Context(), a)
			calls := strings.TrimPrefix(logCalls(t), before)
			if strings.Contains(calls, "run ") || strings.Contains(calls, "rm ") || strings.Contains(calls, "capture") {
				t.Fatal(calls)
			}
			if fault != "plain" && fault != "agy2" {
				if !errors.Is(err, ErrRuntimeLost) {
					t.Fatalf("adopted different runtime: %v", err)
				}
				return
			}
			if err != nil || strings.Count(calls, "manager probe") != 1 {
				t.Fatal(err, calls)
			}
			if current, nonce, err := restart.receipt(a); err != nil || current != id || nonce != boot {
				t.Fatal("receipt changed identity", err)
			}
		})
	}
}

func TestScratchSurvivesRestartAndIsRemovedAfterContainerDisappears(t *testing.T) {
	s, a := proofFixture(t)
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	root := s.Layout.ProviderScratch()
	scratch := filepath.Join(root, identity(a))
	for _, dir := range []string{root, scratch} {
		if info, err := os.Lstat(dir); err != nil || info.Mode() != os.ModeDir|0700 {
			t.Fatalf("not private: %v %v", info, err)
		}
	}
	if !strings.Contains(logCalls(t), "--volume "+scratch+":/scratch:rw,nosuid,nodev,rprivate ") {
		t.Fatal("wrong scratch mount")
	}
	plugins := filepath.Join(scratch, "home", "plugins")
	if err := os.MkdirAll(plugins, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(plugins, "fixture")
	if err := os.WriteFile(marker, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(plugins, 0500); err != nil {
		t.Fatal(err)
	}
	restart := &Supervisor{Layout: s.Layout}
	if err := restart.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "preserve" {
		t.Fatal("reattach changed scratch")
	}
	id, _, err := s.receipt(a)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{name(a), id} {
		if err := os.Remove(filepath.Join(s.Layout.Data, file)); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := restart.StopPublished(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatal("activation tree retained after confirmed absence", err)
	}
}

func TestLaunchRejectsPreexistingScratch(t *testing.T) {
	for _, fault := range []string{"occupied", "symlink", "public"} {
		t.Run(fault, func(t *testing.T) {
			s, a := fixture(t)
			root := s.Layout.ProviderScratch()
			switch fault {
			case "occupied":
				if err := os.MkdirAll(filepath.Join(root, identity(a)), 0700); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink(t.TempDir(), root); err != nil {
					t.Fatal(err)
				}
			case "public":
				if err := os.Mkdir(root, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(root, 0755); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Start(t.Context(), a); err == nil || strings.Contains(logCalls(t), "run --detach") {
				t.Fatal("adopted unsafe scratch")
			}
		})
	}
}

func TestScratchCleanupChecksRenamedUnpublishedContainer(t *testing.T) {
	s, a := fixture(t)
	if err := os.WriteFile(filepath.Join(s.Layout.Data, "bad-run"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context(), a); err == nil {
		t.Fatal("published failed launch")
	}
	id, _, err := lookup(t.Context(), a)
	if err != nil || id == "" {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(s.Layout.Data, name(a)), filepath.Join(s.Layout.Data, "other")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Layout.Data, id), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(s.Layout.ProviderScratch(), identity(a))
	if err := s.Stop(t.Context(), a); err == nil {
		t.Fatal("renamed container treated as absent")
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Fatal("removed live scratch", err)
	}
	if err := os.Remove(filepath.Join(s.Layout.Data, id+".limit")); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatal("orphan scratch survived confirmed absence", err)
	}
}

func TestScratchPreflightReadOnly(t *testing.T) {
	s, _ := fixture(t)
	var disk unix.Statfs_t
	if err := unix.Statfs(s.Layout.HostData, &disk); err != nil {
		t.Fatal(err)
	}
	memory := disk.Type == unix.TMPFS_MAGIC || disk.Type == unix.RAMFS_MAGIC
	if err := s.CheckScratch(); (err != nil) != memory {
		t.Fatalf("memory=%t preflight: %v", memory, err)
	}
	root := s.Layout.ProviderScratch()
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatal("preview created a directory")
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckScratch(); (err != nil) != memory {
		t.Fatalf("existing root: %v", err)
	}
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckScratch(); err == nil {
		t.Fatal("preview accepted an exposed root")
	}
	if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
		t.Fatal("preview left residue", err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(s.Layout.HostData, root); err != nil {
		t.Fatal(err)
	}
	s.Layout.HostData = root
	if err := s.CheckScratch(); err == nil {
		t.Fatal("preview accepted a symlink in the host data path")
	}
}
