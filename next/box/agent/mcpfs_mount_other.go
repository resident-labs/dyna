//go:build !linux

package agent

func isReadOnlyFUSEMount(_, _ string) bool { return false }
