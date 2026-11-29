//go:build !linux

package zotcontinuous

import "os/exec"

func parentDeath(cmd *exec.Cmd) {}
