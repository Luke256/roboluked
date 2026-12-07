//go:build windows

package core

import (
	"os/exec"
	"strconv"
	"time"
)

func runProcess(cmd *exec.Cmd, _ sandboxCreds) error {
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Terminate the full process tree (uv.exe + python.exe child) so pipes close promptly.
		killCmd := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
		if err := killCmd.Run(); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	return cmd.Run()
}
