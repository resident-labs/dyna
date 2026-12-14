//go:build !linux

package share

import "github.com/rclone/rclone/cmd/mountlib"

func notifyMount(*mountlib.MountPoint, string) {}
