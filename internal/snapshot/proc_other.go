//go:build !windows

package snapshot

import "os/exec"

func hideWindow(cmd *exec.Cmd) {}
