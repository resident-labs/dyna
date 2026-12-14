package main

import (
	"os"
	"os/signal"
	"syscall"
)

// providerInit is the container's PID 1, the same pinned Dyna executable
// the supervisor attests. Run the manager in a separate process so this
// sole waiter can reap adopted descendants without racing any cmd.Wait.
func providerInit() error {
	children := make(chan os.Signal, 1)
	stop := make(chan os.Signal, 2)
	signal.Notify(children, syscall.SIGCHLD)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(children)
	defer signal.Stop(stop)
	manager, err := syscall.ForkExec("/proc/self/exe", os.Args, &syscall.ProcAttr{Env: os.Environ(), Files: []uintptr{0, 1, 2}})
	if err != nil {
		return err
	}
	for {
		select {
		case sig := <-stop:
			// Only this loop can reap the manager and release its PID.
			if err := syscall.Kill(manager, sig.(syscall.Signal)); err != nil && err != syscall.ESRCH {
				return err
			}
		case <-children:
		}
		// SIGCHLD can coalesce. Drain every exited child on each wake.
		for {
			var status syscall.WaitStatus
			pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
			if err == syscall.EINTR {
				continue
			}
			if err != nil {
				return err
			}
			if pid == 0 {
				break
			}
			if pid != manager {
				continue
			}
			if status.Signaled() {
				return commandExit(128 + status.Signal())
			}
			if code := status.ExitStatus(); code != 0 {
				return commandExit(code)
			}
			return nil
		}
	}
}
