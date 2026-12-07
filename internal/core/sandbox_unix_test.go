//go:build !windows

package core

import (
	"os"
	"path/filepath"
	"testing"

	"roboluked/internal/config"
)

func TestStripOtherPermissionsPreservesOwnerAndGroup(t *testing.T) {
	tmp := t.TempDir()

	dirPath := filepath.Join(tmp, "data")
	if err := os.Mkdir(dirPath, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	filePath := filepath.Join(dirPath, "config.yaml")
	if err := os.WriteFile(filePath, []byte("timezone: UTC\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	privatePath := filepath.Join(dirPath, "job_secrets.env")
	if err := os.WriteFile(privatePath, []byte("K=V\n"), 0o600); err != nil {
		t.Fatalf("write private file: %v", err)
	}

	if err := stripOtherPermissions(dirPath); err != nil {
		t.Fatalf("stripOtherPermissions(dir): %v", err)
	}
	if err := stripOtherPermissions(filePath); err != nil {
		t.Fatalf("stripOtherPermissions(file): %v", err)
	}
	if err := stripOtherPermissions(privatePath); err != nil {
		t.Fatalf("stripOtherPermissions(private): %v", err)
	}
	if err := stripOtherPermissions(filepath.Join(dirPath, "missing.db")); err != nil {
		t.Fatalf("stripOtherPermissions(missing): %v", err)
	}

	if info, err := os.Stat(dirPath); err != nil || info.Mode().Perm() != 0o750 {
		t.Fatalf("dir perm = %o (err=%v), want 750", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(filePath); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("file perm = %o (err=%v), want 640", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(privatePath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("private perm = %o (err=%v), want 600", info.Mode().Perm(), err)
	}
}

func TestResolveSandboxCredsDisabledWhenEmptyOrNonRoot(t *testing.T) {
	cfg := config.Default()
	cfg.Runner.SandboxUser = ""
	if creds := resolveSandboxCreds(cfg); creds.enabled {
		t.Fatalf("expected sandbox disabled when SandboxUser is empty, got %+v", creds)
	}

	if os.Geteuid() != 0 {
		cfg.Runner.SandboxUser = "runner"
		if creds := resolveSandboxCreds(cfg); creds.enabled {
			t.Fatalf("expected sandbox disabled when running as non-root, got %+v", creds)
		}
	}
}

func TestAncestorNonRootOwnerAndMkdirAllInheritOwner(t *testing.T) {
	tmp := t.TempDir()
	nested := filepath.Join(tmp, "jobs", "demo_job")
	if err := mkdirAllInheritOwner(nested, 0o755); err != nil {
		t.Fatalf("mkdirAllInheritOwner: %v", err)
	}
	info, err := os.Stat(nested)
	if err != nil || !info.IsDir() {
		t.Fatalf("expected dir at %q, err=%v", nested, err)
	}

	if os.Geteuid() != 0 {
		uid, gid, ok := ancestorNonRootOwner(nested)
		if !ok || uid != os.Geteuid() || gid != os.Getegid() {
			t.Fatalf("ancestorNonRootOwner = (%d, %d, %t), want (%d, %d, true)", uid, gid, ok, os.Geteuid(), os.Getegid())
		}
		if _, _, ok := resolveInheritedOwner(filepath.Join(nested, "meta.json")); ok {
			t.Fatalf("expected resolveInheritedOwner disabled when running as non-root")
		}
	}
}
