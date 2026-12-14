package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/resident-labs/dyna/harness/testutil"
	"golang.org/x/sys/unix"
)

// Emulate PID 1's adoption rule in an isolated subprocess. The re-exec is
// this same test binary, playing a manager with its own direct child wait.
func TestProviderInit(t *testing.T) {
	const role = "DYNA_FIXTURE_INIT"
	switch os.Getenv(role) {
	case "init":
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			t.Fatal(err)
		}
		t.Setenv(role, "manager")
		if err := providerInit(); err != nil {
			if code, ok := err.(commandExit); ok {
				os.Exit(int(code))
			}
			t.Fatal(err)
		}
		os.Exit(0)
	case "manager":
		mode := os.Getenv("DYNA_FIXTURE_EXIT")
		if mode == "fail" {
			os.Exit(37)
		}
		if mode == "killed" {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			t.Fatal("survived kill")
		}
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
		// Keep the grandchild alive until its direct parent has exited and
		// the manager has collected that parent's exit status itself.
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		child := exec.Command("sh", "-c", `cat <&3 >/dev/null & echo $!`)
		child.ExtraFiles = []*os.File{r}
		child.Stderr = os.Stderr
		out, err := child.Output()
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		path := "/proc/" + strings.TrimSpace(string(out)) + "/status"
		status, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(status), fmt.Sprintf("PPid:\t%d\n", os.Getppid())) {
			t.Fatal("orphan was not adopted by init")
		}
		w.Close()
		testutil.Eventually(t, 3*time.Second, "reaped orphan", func() bool {
			_, err := os.Stat(path)
			return errors.Is(err, os.ErrNotExist)
		})
		fmt.Println("ready")
		select {
		case sig := <-stop:
			if sig.String() != mode {
				t.Fatal("wrong forwarded signal")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("signal not forwarded")
		}
		os.Exit(0)
	}
	for _, test := range []struct {
		mode string
		sig  os.Signal
		exit int
	}{
		{syscall.SIGTERM.String(), syscall.SIGTERM, 0},
		{syscall.SIGINT.String(), syscall.SIGINT, 0},
		{"fail", nil, 37},
		{"killed", nil, 137},
	} {
		t.Run(test.mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^TestProviderInit$")
			cmd.Env = append(os.Environ(), role+"=init", "DYNA_FIXTURE_EXIT="+test.mode)
			cmd.Stderr = os.Stderr
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if test.sig != nil {
				line, err := bufio.NewReader(out).ReadString('\n')
				if err != nil || line != "ready\n" {
					t.Fatalf("manager: %q %v", line, err)
				}
				if err := cmd.Process.Signal(test.sig); err != nil {
					t.Fatal(err)
				}
			}
			err = cmd.Wait()
			if cmd.ProcessState.ExitCode() != test.exit {
				t.Fatalf("exit: %v, want %d", err, test.exit)
			}
		})
	}
}
