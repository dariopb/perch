//go:build linux

package zotcontinuous

import (
	"os/exec"
	"syscall"
)

// A managed agent must not survive an abruptly killed bridge on Linux.
func parentDeath(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL} }
