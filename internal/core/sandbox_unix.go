//go:build !windows

package core

import (
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"roboluked/internal/config"
)

type sandboxCreds struct {
	enabled  bool
	username string
	uid      uint32
	gid      uint32
}

var (
	sandboxWarnMu   sync.Mutex
	sandboxWarnedAs = make(map[string]bool)
)

// resolveSandboxCreds returns the non-privileged UID/GID to drop script subprocesses into.
// Privilege dropping activates automatically when Core runs as root (e.g. inside the Docker
// container) and runner.sandbox_user resolves to a non-root system user. Non-root local
// development runs transparently without dropping privileges.
func resolveSandboxCreds(cfg *config.Config) sandboxCreds {
	if cfg == nil || os.Geteuid() != 0 {
		return sandboxCreds{}
	}
	name := strings.TrimSpace(cfg.Runner.SandboxUser)
	if name == "" {
		return sandboxCreds{}
	}
	u, err := user.Lookup(name)
	if err != nil {
		warnSandboxLookupOnce(name, err)
		return sandboxCreds{}
	}
	uid64, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil || uid64 == 0 {
		warnSandboxLookupOnce(name, fmt.Errorf("invalid non-root uid %q", u.Uid))
		return sandboxCreds{}
	}
	gid64, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		warnSandboxLookupOnce(name, fmt.Errorf("invalid gid %q", u.Gid))
		return sandboxCreds{}
	}
	return sandboxCreds{
		enabled:  true,
		username: name,
		uid:      uint32(uid64),
		gid:      uint32(gid64),
	}
}

func warnSandboxLookupOnce(name string, err error) {
	sandboxWarnMu.Lock()
	defer sandboxWarnMu.Unlock()
	if sandboxWarnedAs[name] {
		return
	}
	sandboxWarnedAs[name] = true
	log.Printf("sandbox: runner.sandbox_user %q unavailable (%v); scripts will run without UID drop", name, err)
}

// HardenSandboxPaths restricts "other" (o-rwx) access on Core's sensitive data paths without
// changing their owner/group so host users and Arcane keep access while the unprivileged
// runner UID/GID is blocked at the OS permission layer. It also ensures uv-cache is writable
// by the runner user.
func HardenSandboxPaths(cfg *config.Config) {
	creds := resolveSandboxCreds(cfg)
	if !creds.enabled {
		return
	}

	sensitivePaths := []string{
		cfg.Paths.DataDir,
		cfg.CoreDBPath(),
		cfg.CoreDBPath() + "-wal",
		cfg.CoreDBPath() + "-shm",
		cfg.Paths.JobSecretsFile,
		filepath.Join(cfg.Paths.DataDir, "config.yaml"),
		cfg.AttachmentsDir(),
	}
	if mdb := strings.TrimSpace(cfg.TraQ.Markov.MessagesDBPath); mdb != "" {
		sensitivePaths = append(sensitivePaths, mdb, mdb+"-wal", mdb+"-shm")
	}
	for _, p := range sensitivePaths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if err := stripOtherPermissions(p); err != nil {
			log.Printf("sandbox: strip other perms on %q failed: %v", p, err)
		}
	}

	if uvCache := strings.TrimSpace(cfg.Paths.UVCacheDir); uvCache != "" {
		if absCache, err := filepath.Abs(uvCache); err == nil {
			if err := ensureTreeOwnedBy(absCache, creds.uid, creds.gid); err != nil {
				log.Printf("sandbox: prepare uv_cache_dir %q for %s failed: %v", absCache, creds.username, err)
			}
		}
	}

	log.Printf("sandbox: enabled for script execution (user=%s uid=%d gid=%d)", creds.username, creds.uid, creds.gid)
}

func stripOtherPermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	mode := info.Mode()
	perm := mode.Perm()
	newPerm := perm &^ 0o007
	if newPerm == perm {
		return nil
	}
	return os.Chmod(path, (mode&^os.ModePerm)|newPerm)
}

func prepareSandboxExecution(creds sandboxCreds, runTmpDir, uvCacheDir, workDir, scriptPath string, useDB, dryRun bool) error {
	if !creds.enabled {
		return nil
	}

	if err := ensureTreeOwnedBy(runTmpDir, creds.uid, creds.gid); err != nil {
		return fmt.Errorf("chown run temp dir: %w", err)
	}
	if err := ensurePathOwnedBy(uvCacheDir, creds.uid, creds.gid); err != nil {
		return fmt.Errorf("chown uv cache dir: %w", err)
	}
	pyDir := filepath.Join(uvCacheDir, "python")
	if _, err := os.Stat(pyDir); err == nil {
		_ = ensurePathOwnedBy(pyDir, creds.uid, creds.gid)
	}

	// Ensure the script itself is readable (but NEVER writable) by the runner group,
	// preserving original owner so host/Arcane ownership stays intact.
	if err := ensureGroupReadableFile(scriptPath, creds.gid); err != nil {
		return fmt.Errorf("grant script read access: %w", err)
	}

	if useDB && !dryRun {
		// Grant sticky group-rwx on the job dir so SQLite can create -wal/-shm/-journal
		// while sticky bit prevents runner from unlinking or replacing root-owned script.py/meta.json.
		if err := ensureStickyGroupWritableDir(workDir, creds.gid); err != nil {
			return fmt.Errorf("prepare job dir for db access: %w", err)
		}
		prodDB := filepath.Join(workDir, "data.db")
		for _, dbFile := range []string{prodDB, prodDB + "-wal", prodDB + "-shm"} {
			if fileExists(dbFile) {
				if err := ensureGroupWritableFile(dbFile, creds.gid); err != nil {
					return fmt.Errorf("grant db access on %q: %w", filepath.Base(dbFile), err)
				}
			}
		}
	} else {
		if err := ensureGroupTraverseDir(workDir, creds.gid); err != nil {
			return fmt.Errorf("grant workdir traverse access: %w", err)
		}
	}

	return nil
}

func ensurePathOwnedBy(path string, uid, gid uint32) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == uid && st.Gid == gid {
		return nil
	}
	return os.Lchown(path, int(uid), int(gid))
}

func ensureTreeOwnedBy(root string, uid, gid uint32) error {
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return nil
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == uid && st.Gid == gid {
			return nil
		}
		return os.Lchown(p, int(uid), int(gid))
	})
}

func ensureGroupReadableFile(path string, gid uint32) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err := os.Chown(path, -1, int(gid)); err != nil {
		return err
	}
	mode := info.Mode()
	perm := mode.Perm()
	newPerm := (perm | 0o040) &^ 0o020 // group read only, never group write
	if newPerm == perm {
		return nil
	}
	return os.Chmod(path, (mode&^os.ModePerm)|newPerm)
}

func ensureGroupWritableFile(path string, gid uint32) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err := os.Chown(path, -1, int(gid)); err != nil {
		return err
	}
	mode := info.Mode()
	perm := mode.Perm()
	newPerm := perm | 0o060
	if newPerm == perm {
		return nil
	}
	return os.Chmod(path, (mode&^os.ModePerm)|newPerm)
}

func ensureGroupTraverseDir(dir string, gid uint32) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if err := os.Chown(dir, -1, int(gid)); err != nil {
		return err
	}
	mode := info.Mode()
	perm := mode.Perm()
	newPerm := (perm | 0o050) &^ 0o020
	if newPerm == perm {
		return nil
	}
	return os.Chmod(dir, (mode&^os.ModePerm)|newPerm)
}

func ensureStickyGroupWritableDir(dir string, gid uint32) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if err := os.Chown(dir, -1, int(gid)); err != nil {
		return err
	}
	mode := info.Mode()
	newMode := mode | os.ModeSticky | 0o070
	if newMode == mode {
		return nil
	}
	return os.Chmod(dir, newMode)
}
