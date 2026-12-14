//go:build !linux

package acp

import "syscall"

// Non-Linux builds can still run fixture CLIs. Provider workers only run
// inside Linux containers, with parent-death signaling.
func childAttrs() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
