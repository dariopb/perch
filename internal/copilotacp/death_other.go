//go:build !linux

package copilotacp

import "os/exec"

func parentDeath(*exec.Cmd) {}
