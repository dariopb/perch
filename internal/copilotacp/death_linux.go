//go:build linux

package copilotacp

import (
	"os/exec"
	"syscall"
)

func parentDeath(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL} }
