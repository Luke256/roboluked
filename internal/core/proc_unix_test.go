//go:build !windows

package core

import (
	"context"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestRunProcessKillsProcessGroup(t *testing.T) {
	for _, test := range []struct {
		name    string
		command string
		timeout bool
	}{
		{"timeout", "wait", true},
		{"launcher exits first", "exit 0", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()

			cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 30 & printf 'started\\n'; "+test.command)
			cmd.Stdout = writer
			err = runProcess(cmd, sandboxCreds{})
			if cmd.Process != nil {
				t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
			}
			if test.timeout {
				if err == nil || ctx.Err() != context.DeadlineExceeded {
					t.Errorf("runProcess() = %v, context = %v, want timeout", err, ctx.Err())
				}
			} else if err != nil {
				t.Errorf("runProcess() = %v, want success", err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			if err := reader.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			output, err := io.ReadAll(reader)
			if err != nil || string(output) != "started\n" {
				t.Fatalf("stdout = %q, err = %v; want a started process and EOF", output, err)
			}
		})
	}
}
