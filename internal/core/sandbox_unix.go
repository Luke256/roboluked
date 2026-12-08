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
	if cfg == nil {
		return
	}
	name := strings.TrimSpace(cfg.Runner.SandboxUser)
	if name == "" {
		log.Printf("sandbox: disabled (runner.sandbox_user is empty)")
		return
	}
	if os.Geteuid() != 0 {
		log.Printf("sandbox: disabled (running as non-root uid=%d; root is required for UID drop to %q)", os.Geteuid(), name)
		return
	}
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
		inheritOwnerIfRoot(p)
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

	if storesDir := strings.TrimSpace(cfg.StoresDir()); storesDir != "" {
		if entries, err := os.ReadDir(storesDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				sDir := filepath.Join(storesDir, e.Name())
				inheritOwnerIfRoot(sDir)
				_ = stripOtherPermissions(sDir)
				for _, name := range []string{"data.db", "data.db-wal", "data.db-shm"} {
					fp := filepath.Join(sDir, name)
					if fileExists(fp) {
						inheritOwnerIfRoot(fp)
						_ = stripOtherPermissions(fp)
					}
				}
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

func prepareSandboxExecution(creds sandboxCreds, runTmpDir, uvCacheDir, workDir, scriptPath string, rwStoreDirs []string) error {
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

	// Ensure the script itself and its job/tool directory are readable (NEVER writable) by runner,
	// preserving original owner so host/Arcane ownership stays intact.
	if err := ensureGroupTraverseDir(workDir, creds.gid); err != nil {
		return fmt.Errorf("grant workdir traverse access: %w", err)
	}
	if err := ensureGroupReadableFile(scriptPath, creds.gid); err != nil {
		return fmt.Errorf("grant script read access: %w", err)
	}

	// Grant group-rwx (0770) on declared rw store dirs and group-rw (0660) on their SQLite files,
	// keeping host/Arcane owner intact and stripping "other" permissions.
	for _, storeDir := range rwStoreDirs {
		if err := ensureStoreDirGroupWritable(storeDir, creds.gid); err != nil {
			return fmt.Errorf("prepare store dir %q for rw access: %w", filepath.Base(storeDir), err)
		}
		prodDB := filepath.Join(storeDir, "data.db")
		for _, dbFile := range []string{prodDB, prodDB + "-wal", prodDB + "-shm"} {
			if fileExists(dbFile) {
				if err := ensureStoreFileGroupWritable(dbFile, creds.gid); err != nil {
					return fmt.Errorf("grant store db access on %q: %w", filepath.Base(dbFile), err)
				}
			}
		}
	}

	return nil
}

// finalizeSandboxStoreOwnership restores inherited host/Arcane non-root UID on SQLite files
// created by runner (such as -wal/-shm) while preserving runner group rw access (0660).
func finalizeSandboxStoreOwnership(creds sandboxCreds, rwStoreDirs []string) {
	if !creds.enabled || len(rwStoreDirs) == 0 {
		return
	}
	for _, storeDir := range rwStoreDirs {
		prodDB := filepath.Join(storeDir, "data.db")
		for _, dbFile := range []string{prodDB, prodDB + "-wal", prodDB + "-shm"} {
			if !fileExists(dbFile) {
				continue
			}
			if uid, _, ok := ancestorNonRootOwner(storeDir); ok {
				_ = os.Lchown(dbFile, uid, int(creds.gid))
			}
			_ = ensureStoreFileGroupWritable(dbFile, creds.gid)
		}
	}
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

func ensureStoreFileGroupWritable(path string, gid uint32) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err := os.Chown(path, -1, int(gid)); err != nil {
		return err
	}
	mode := info.Mode()
	perm := mode.Perm()
	newPerm := (perm | 0o060) &^ 0o007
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

func ensureStoreDirGroupWritable(dir string, gid uint32) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if err := os.Chown(dir, -1, int(gid)); err != nil {
		return err
	}
	mode := info.Mode()
	perm := mode.Perm()
	newPerm := (perm | 0o070) &^ 0o007
	if newPerm == perm {
		return nil
	}
	return os.Chmod(dir, (mode&^os.ModePerm)|newPerm)
}

func statOwner(path string) (uid, gid int, ok bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

// ancestorNonRootOwner walks upward from dir to find the mounted volume's non-root
// owner. When multiple consecutive ancestors share the same non-root UID, it prefers
// the highest ancestor's GID (e.g. /app/jobs with 1000:1000 instead of /app/jobs/<id>
// whose group may have been set to runner for script execution).
func ancestorNonRootOwner(dir string) (uid, gid int, ok bool) {
	cur := filepath.Clean(dir)
	if abs, err := filepath.Abs(cur); err == nil {
		cur = abs
	}
	foundUID := -1
	foundGID := -1
	for {
		u, g, exists := statOwner(cur)
		if exists {
			if foundUID == -1 {
				if u != 0 {
					foundUID = u
					foundGID = g
				}
			} else {
				if u == foundUID {
					foundGID = g
				} else {
					break
				}
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if foundUID <= 0 {
		return 0, 0, false
	}
	return foundUID, foundGID, true
}

func resolveInheritedOwner(targetPath string) (uid, gid int, ok bool) {
	if os.Geteuid() != 0 {
		return 0, 0, false
	}
	if fuid, fgid, found := statOwner(targetPath); found && fuid != 0 {
		if puid, pgid, pfound := ancestorNonRootOwner(filepath.Dir(targetPath)); pfound && puid == fuid {
			return puid, pgid, true
		}
		return fuid, fgid, true
	}
	return ancestorNonRootOwner(filepath.Dir(targetPath))
}

// inheritFileOwner preserves the non-root host/Arcane UID:GID of targetPath (or its
// parent mount) on filePath when Core runs as root, preventing atomic rewrites from
// leaving root-only 0600 files inaccessible to non-root host tools like Arcane.
func inheritFileOwner(filePath, targetPath string) {
	uid, gid, ok := resolveInheritedOwner(targetPath)
	if !ok {
		return
	}
	_ = os.Lchown(filePath, uid, gid)
}

// inheritOwnerIfRoot updates an existing root-owned file/dir inside a non-root mount
// (such as SQLite -wal/-shm files created while Core runs as root) to match the mount's owner.
func inheritOwnerIfRoot(path string) {
	if os.Geteuid() != 0 {
		return
	}
	u, _, exists := statOwner(path)
	if !exists || u != 0 {
		return
	}
	uid, gid, ok := ancestorNonRootOwner(filepath.Dir(path))
	if !ok {
		return
	}
	_ = os.Lchown(path, uid, gid)
}

// mkdirAllInheritOwner works like os.MkdirAll and, when Core runs as root inside a
// non-root host volume, applies the existing ancestor's UID:GID to any newly created
// directories.
func mkdirAllInheritOwner(dir string, perm os.FileMode) error {
	if os.Geteuid() != 0 {
		return os.MkdirAll(dir, perm)
	}
	clean := filepath.Clean(dir)
	var missing []string
	cur := clean
	for {
		if _, err := os.Lstat(cur); err == nil {
			break
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if err := os.MkdirAll(clean, perm); err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	uid, gid, ok := ancestorNonRootOwner(cur)
	if !ok {
		return nil
	}
	for i := len(missing) - 1; i >= 0; i-- {
		_ = os.Chown(missing[i], uid, gid)
	}
	return nil
}
