//go:build !windows

package core

import (
	"os/exec"
	"syscall"
	"time"
)

func runProcess(cmd *exec.Cmd, creds sandboxCreds) error {
	attr := &syscall.SysProcAttr{Setpgid: true}
	if creds.enabled {
		attr.Credential = &syscall.Credential{
			Uid:    creds.uid,
			Gid:    creds.gid,
			Groups: []uint32{},
		}
	}
	cmd.SysProcAttr = attr
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Negative PID kills the entire process group (uv + python child).
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	err := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return err
}
