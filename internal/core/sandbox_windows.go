//go:build windows

package core

import (
	"os"

	"roboluked/internal/config"
)

type sandboxCreds struct {
	enabled  bool
	username string
	uid      uint32
	gid      uint32
}

func resolveSandboxCreds(_ *config.Config) sandboxCreds {
	return sandboxCreds{}
}

// HardenSandboxPaths is a no-op on Windows (UID-based sandbox isolation applies on Linux/Unix).
func HardenSandboxPaths(_ *config.Config) {}

func prepareSandboxExecution(_ sandboxCreds, _, _, _, _ string, _ []string) error {
	return nil
}

func finalizeSandboxStoreOwnership(_ sandboxCreds, _ []string) {}

func inheritFileOwner(_, _ string) {}

func mkdirAllInheritOwner(dir string, perm os.FileMode) error {
	return os.MkdirAll(dir, perm)
}
