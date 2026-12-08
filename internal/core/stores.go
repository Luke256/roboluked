package core

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"modernc.org/sqlite"

	"roboluked/internal/config"
	"roboluked/internal/db"
)

const (
	StoreModeRO = "ro"
	StoreModeRW = "rw"

	maxDeclaredStoresPerEntity = 16
	defaultStoreQueryMaxRows   = 50
	maxStoreQueryRows          = 200
	storeQueryTimeout          = 5 * time.Second
	maxStoreCellChars          = 4000
	defaultStorePreviewLimit   = 50
	maxStorePreviewLimit       = 200
)

var (
	ErrStoreNotFound = errors.New("store not found")
	ErrStoreInUse    = errors.New("store is still referenced by jobs or tools")

	validStoreNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)
)

// StoreAccess declares a named SQLite store dependency and access mode ("ro" or "rw")
// inside a job or custom tool's meta.json.
type StoreAccess struct {
	Name string `json:"name"`
	Mode string `json:"mode"`
}

// ScriptStoreMount describes one mounted store exposed to a script in stdin context.stores[name].
type ScriptStoreMount struct {
	Path   string `json:"path"`
	Mode   string `json:"mode"`
	Exists bool   `json:"exists"`
}

// StoreReference identifies a job or custom tool that declares access to a store.
type StoreReference struct {
	Kind   string `json:"kind"` // "job" or "tool"
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	Status string `json:"status"`
	Mode   string `json:"mode"`
}

// StoreTableInfo summarizes one table inside a named SQLite store.
type StoreTableInfo struct {
	Name     string `json:"name"`
	SQL      string `json:"sql"`
	RowCount int64  `json:"row_count"`
}

// StoreObjectInfo describes a view or index inside a named SQLite store.
type StoreObjectInfo struct {
	Name      string `json:"name"`
	TableName string `json:"table_name,omitempty"`
	SQL       string `json:"sql"`
}

// StoreSummary is a lightweight overview of a named SQLite store.
type StoreSummary struct {
	Name         string           `json:"name"`
	Description  string           `json:"description,omitempty"`
	Exists       bool             `json:"exists"`
	SizeBytes    int64            `json:"size_bytes"`
	UpdatedAt    *time.Time       `json:"updated_at,omitempty"`
	Tables       []string         `json:"tables"`
	TableCount   int              `json:"table_count"`
	ReferencedBy []StoreReference `json:"referenced_by"`
}

// StoreDetail holds schema inspection results and references for one named store.
type StoreDetail struct {
	Name         string            `json:"name"`
	Description  string            `json:"description,omitempty"`
	Exists       bool              `json:"exists"`
	SizeBytes    int64             `json:"size_bytes"`
	UpdatedAt    *time.Time        `json:"updated_at,omitempty"`
	Tables       []StoreTableInfo  `json:"tables"`
	Views        []StoreObjectInfo `json:"views"`
	Indexes      []StoreObjectInfo `json:"indexes"`
	ReferencedBy []StoreReference  `json:"referenced_by"`
}

// StoreQueryResult holds the bounded tabular result of a read-only SQL query on a store.
type StoreQueryResult struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	RowCount  int      `json:"row_count"`
	Truncated bool     `json:"truncated"`
}

// StoreTablePreview holds paginated rows for a single table in the admin dashboard.
type StoreTablePreview struct {
	Store     string   `json:"store"`
	Table     string   `json:"table"`
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	RowCount  int      `json:"row_count"`
	TotalRows int64    `json:"total_rows"`
	Limit     int      `json:"limit"`
	Offset    int      `json:"offset"`
	HasMore   bool     `json:"has_more"`
}

// ValidateStoreName verifies name is safe as both a directory name and JSON object key.
func ValidateStoreName(name string) error {
	if name == "" {
		return errors.New("store name must not be empty")
	}
	if !validStoreNamePattern.MatchString(name) {
		return fmt.Errorf("invalid store name %q: must match ^[a-z][a-z0-9_]{0,47}$ (lowercase letters, digits, underscore)", name)
	}
	return nil
}

// ValidateStoreAccesses validates and normalizes a meta.json stores list.
func ValidateStoreAccesses(stores []StoreAccess) ([]StoreAccess, error) {
	if len(stores) == 0 {
		return nil, nil
	}
	if len(stores) > maxDeclaredStoresPerEntity {
		return nil, fmt.Errorf("too many stores declared (%d; max %d)", len(stores), maxDeclaredStoresPerEntity)
	}
	seen := make(map[string]struct{}, len(stores))
	out := make([]StoreAccess, 0, len(stores))
	for i, raw := range stores {
		name := strings.TrimSpace(raw.Name)
		if err := ValidateStoreName(name); err != nil {
			return nil, fmt.Errorf("stores[%d]: %w", i, err)
		}
		if _, dup := seen[name]; dup {
			return nil, fmt.Errorf("stores[%d]: duplicate store name %q", i, name)
		}
		mode := strings.ToLower(strings.TrimSpace(raw.Mode))
		switch mode {
		case StoreModeRO, StoreModeRW:
		default:
			return nil, fmt.Errorf("stores[%d] (%q): mode must be %q or %q (got %q)", i, name, StoreModeRO, StoreModeRW, raw.Mode)
		}
		seen[name] = struct{}{}
		out = append(out, StoreAccess{Name: name, Mode: mode})
	}
	return out, nil
}

// RWStoreNames extracts all store names declared with mode "rw".
func RWStoreNames(stores []StoreAccess) []string {
	var out []string
	for _, s := range stores {
		if s.Mode == StoreModeRW {
			out = append(out, s.Name)
		}
	}
	return out
}

// FormatStoreAccessesSummary renders a concise summary like "tasks (rw), rss (ro)".
func FormatStoreAccessesSummary(stores []StoreAccess) string {
	if len(stores) == 0 {
		return ""
	}
	parts := make([]string, 0, len(stores))
	for _, s := range stores {
		parts = append(parts, fmt.Sprintf("%s (%s)", s.Name, s.Mode))
	}
	return strings.Join(parts, ", ")
}

func formatStoreAccessesWithNewFlag(stores []StoreAccess, storesDir string) string {
	if len(stores) == 0 {
		return ""
	}
	parts := make([]string, 0, len(stores))
	for _, s := range stores {
		label := fmt.Sprintf("%s (%s)", s.Name, s.Mode)
		if storesDir != "" && s.Mode == StoreModeRW {
			if !fileExists(filepath.Join(storesDir, s.Name, "data.db")) {
				label = fmt.Sprintf("%s (%s, 新規作成)", s.Name, s.Mode)
			}
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

func equalStoreAccesses(a, b []StoreAccess) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Mode != b[i].Mode {
			return false
		}
	}
	return true
}

// StoreManager manages named SQLite stores under <stores_dir>/<name>/data.db,
// per-store RW execution locks, schema inspection, and read-only SQL queries.
type StoreManager struct {
	cfg         *config.Config
	db          *db.DB
	jobs        *JobManager
	customTools *CustomToolManager
	loc         *time.Location
	now         func() time.Time

	lockMu  sync.Mutex
	rwLocks map[string]chan struct{}
}

// NewStoreManager creates a StoreManager rooted at cfg.StoresDir().
func NewStoreManager(cfg *config.Config, coreDB *db.DB, jobs *JobManager, customTools *CustomToolManager, now func() time.Time) (*StoreManager, error) {
	if cfg == nil {
		return nil, errors.New("config must not be nil")
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load timezone %q: %w", cfg.Timezone, err)
	}
	if now == nil {
		now = time.Now
	}
	return &StoreManager{
		cfg:         cfg,
		db:          coreDB,
		jobs:        jobs,
		customTools: customTools,
		loc:         loc,
		now:         now,
		rwLocks:     make(map[string]chan struct{}),
	}, nil
}

// StoreDir returns the directory path for a named store (<stores_dir>/<name>).
func (sm *StoreManager) StoreDir(name string) (string, error) {
	if err := ValidateStoreName(name); err != nil {
		return "", err
	}
	return filepath.Join(sm.cfg.StoresDir(), name), nil
}

// StoreDBPath returns the SQLite file path for a named store (<stores_dir>/<name>/data.db).
func (sm *StoreManager) StoreDBPath(name string) (string, error) {
	dir, err := sm.StoreDir(name)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "data.db"), nil
}

func (sm *StoreManager) storeLockCh(name string) chan struct{} {
	sm.lockMu.Lock()
	defer sm.lockMu.Unlock()
	ch, ok := sm.rwLocks[name]
	if !ok {
		ch = make(chan struct{}, 1)
		sm.rwLocks[name] = ch
	}
	return ch
}

// AcquireRWLocks acquires exclusive write locks for all given store names in sorted order
// (preventing deadlocks) while respecting ctx cancellation. Returns an idempotent unlock func.
func (sm *StoreManager) AcquireRWLocks(ctx context.Context, names []string) (func(), error) {
	if sm == nil || len(names) == 0 {
		return func() {}, nil
	}
	seen := make(map[string]struct{}, len(names))
	unique := make([]string, 0, len(names))
	for _, raw := range names {
		n := strings.TrimSpace(raw)
		if n == "" {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		unique = append(unique, n)
	}
	if len(unique) == 0 {
		return func() {}, nil
	}
	sort.Strings(unique)

	acquired := make([]chan struct{}, 0, len(unique))
	releaseAll := func() {
		for i := len(acquired) - 1; i >= 0; i-- {
			<-acquired[i]
		}
	}

	for _, name := range unique {
		ch := sm.storeLockCh(name)
		select {
		case ch <- struct{}{}:
			acquired = append(acquired, ch)
		case <-ctx.Done():
			releaseAll()
			return nil, fmt.Errorf("wait for write lock on store %q: %w", name, ctx.Err())
		}
	}

	var once sync.Once
	return func() {
		once.Do(releaseAll)
	}, nil
}

// EnsureStore creates <stores_dir>/<name>/data.db initialized in WAL mode if missing.
func (sm *StoreManager) EnsureStore(ctx context.Context, name string) (string, error) {
	dbPath, err := sm.StoreDBPath(name)
	if err != nil {
		return "", err
	}
	if err := ensureStoreDB(ctx, dbPath); err != nil {
		return "", err
	}
	if sm.db != nil {
		_ = sm.db.UpsertStoreMetadata(ctx, name, "", false, sm.now().UTC())
	}
	return dbPath, nil
}

// EnsureRWDeclaredStores initializes any store declared with mode "rw".
func (sm *StoreManager) EnsureRWDeclaredStores(ctx context.Context, stores []StoreAccess) error {
	for _, st := range stores {
		if st.Mode != StoreModeRW {
			continue
		}
		if _, err := sm.EnsureStore(ctx, st.Name); err != nil {
			return err
		}
	}
	return nil
}

// UpdateStoreDescription sets or clears the optional description for an existing or referenced store.
func (sm *StoreManager) UpdateStoreDescription(ctx context.Context, name, description string) error {
	if err := ValidateStoreName(name); err != nil {
		return err
	}
	if sm.db == nil {
		return errors.New("core db is not configured")
	}
	exists, err := sm.storeExistsOrReferenced(name)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%w: %s", ErrStoreNotFound, name)
	}
	return sm.db.UpsertStoreMetadata(ctx, name, strings.TrimSpace(description), true, sm.now().UTC())
}

// DeleteStore deletes <stores_dir>/<name>/ and its core.db metadata.
// Unless force is true, deletion is refused when any job or custom tool still references the store.
func (sm *StoreManager) DeleteStore(ctx context.Context, name string, force bool) error {
	if err := ValidateStoreName(name); err != nil {
		return err
	}
	refs := sm.collectReferences()[name]
	if len(refs) > 0 && !force {
		labels := make([]string, 0, len(refs))
		for _, ref := range refs {
			labels = append(labels, fmt.Sprintf("%s:%s(%s)", ref.Kind, ref.ID, ref.Mode))
		}
		return fmt.Errorf("%w: %s is referenced by %s", ErrStoreInUse, name, strings.Join(labels, ", "))
	}

	unlock, err := sm.AcquireRWLocks(ctx, []string{name})
	if err != nil {
		return err
	}
	defer unlock()

	dir, err := sm.StoreDir(name)
	if err != nil {
		return err
	}
	_, statErr := os.Stat(dir)
	dirExists := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	metaExists := false
	if sm.db != nil {
		if _, err := sm.db.GetStoreMetadata(ctx, name); err == nil {
			metaExists = true
		}
	}
	if !dirExists && !metaExists {
		return fmt.Errorf("%w: %s", ErrStoreNotFound, name)
	}
	if dirExists {
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("remove store dir %q: %w", name, err)
		}
	}
	if sm.db != nil {
		if err := sm.db.DeleteStoreMetadata(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

// ListStores returns all named stores present on disk or referenced by registered jobs/tools.
func (sm *StoreManager) ListStores(ctx context.Context) ([]StoreSummary, error) {
	refsByStore := sm.collectReferences()
	metaByStore := map[string]db.StoreMetadata{}
	if sm.db != nil {
		if loaded, err := sm.db.ListStoreMetadata(ctx); err == nil {
			metaByStore = loaded
		}
	}

	nameSet := make(map[string]struct{})
	if entries, err := os.ReadDir(sm.cfg.StoresDir()); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if err := ValidateStoreName(e.Name()); err != nil {
				continue
			}
			if fileExists(filepath.Join(sm.cfg.StoresDir(), e.Name(), "data.db")) {
				nameSet[e.Name()] = struct{}{}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read stores dir: %w", err)
	}
	for name := range refsByStore {
		nameSet[name] = struct{}{}
	}

	names := make([]string, 0, len(nameSet))
	for name := range nameSet {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]StoreSummary, 0, len(names))
	for _, name := range names {
		dbPath := filepath.Join(sm.cfg.StoresDir(), name, "data.db")
		summary := StoreSummary{
			Name:         name,
			Description:  metaByStore[name].Description,
			Tables:       []string{},
			ReferencedBy: refsByStore[name],
		}
		if summary.ReferencedBy == nil {
			summary.ReferencedBy = []StoreReference{}
		}
		if info, err := os.Stat(dbPath); err == nil && !info.IsDir() {
			summary.Exists = true
			summary.SizeBytes = storeTotalSizeBytes(dbPath, info.Size())
			modTime := info.ModTime().UTC()
			summary.UpdatedAt = &modTime
			if tables, err := listSQLiteTableNames(ctx, dbPath); err == nil {
				summary.Tables = tables
				summary.TableCount = len(tables)
			}
		}
		out = append(out, summary)
	}
	return out, nil
}

// InspectStore returns full schema details (tables with DDL & row counts, views, indexes)
// and job/tool references for one named store.
func (sm *StoreManager) InspectStore(ctx context.Context, name string) (StoreDetail, error) {
	if err := ValidateStoreName(name); err != nil {
		return StoreDetail{}, err
	}
	dbPath, err := sm.StoreDBPath(name)
	if err != nil {
		return StoreDetail{}, err
	}
	refs := sm.collectReferences()[name]
	if refs == nil {
		refs = []StoreReference{}
	}
	var desc string
	if sm.db != nil {
		if m, err := sm.db.GetStoreMetadata(ctx, name); err == nil {
			desc = m.Description
		}
	}

	detail := StoreDetail{
		Name:         name,
		Description:  desc,
		Tables:       []StoreTableInfo{},
		Views:        []StoreObjectInfo{},
		Indexes:      []StoreObjectInfo{},
		ReferencedBy: refs,
	}

	info, statErr := os.Stat(dbPath)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			if len(refs) == 0 && desc == "" {
				return StoreDetail{}, fmt.Errorf("%w: %s", ErrStoreNotFound, name)
			}
			return detail, nil
		}
		return StoreDetail{}, statErr
	}
	if info.IsDir() {
		return StoreDetail{}, fmt.Errorf("invalid store path %q: is a directory", dbPath)
	}

	detail.Exists = true
	detail.SizeBytes = storeTotalSizeBytes(dbPath, info.Size())
	modTime := info.ModTime().UTC()
	detail.UpdatedAt = &modTime

	qctx, cancel := context.WithTimeout(ctx, storeQueryTimeout)
	defer cancel()

	sqlDB, err := openStoreReadOnly(qctx, dbPath)
	if err != nil {
		return StoreDetail{}, fmt.Errorf("open store %q: %w", name, err)
	}
	defer sqlDB.Close()

	rows, err := sqlDB.QueryContext(qctx, `
SELECT type, name, tbl_name, COALESCE(sql, '')
FROM sqlite_master
WHERE name NOT LIKE 'sqlite_%'
ORDER BY type ASC, name ASC
`)
	if err != nil {
		return StoreDetail{}, fmt.Errorf("inspect sqlite_master for %q: %w", name, err)
	}
	type masterRow struct {
		objType string
		name    string
		tblName string
		ddl     string
	}
	var objects []masterRow
	for rows.Next() {
		var mr masterRow
		if err := rows.Scan(&mr.objType, &mr.name, &mr.tblName, &mr.ddl); err != nil {
			_ = rows.Close()
			return StoreDetail{}, fmt.Errorf("scan sqlite_master for %q: %w", name, err)
		}
		objects = append(objects, mr)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return StoreDetail{}, err
	}
	_ = rows.Close()

	for _, obj := range objects {
		switch obj.objType {
		case "table":
			var count int64
			countSQL := fmt.Sprintf("SELECT COUNT(*) FROM %s", quoteSQLiteIdent(obj.name))
			if err := sqlDB.QueryRowContext(qctx, countSQL).Scan(&count); err != nil {
				count = -1
			}
			detail.Tables = append(detail.Tables, StoreTableInfo{
				Name:     obj.name,
				SQL:      obj.ddl,
				RowCount: count,
			})
		case "view":
			detail.Views = append(detail.Views, StoreObjectInfo{
				Name:      obj.name,
				TableName: obj.tblName,
				SQL:       obj.ddl,
			})
		case "index":
			if strings.TrimSpace(obj.ddl) == "" {
				continue
			}
			detail.Indexes = append(detail.Indexes, StoreObjectInfo{
				Name:      obj.name,
				TableName: obj.tblName,
				SQL:       obj.ddl,
			})
		}
	}
	return detail, nil
}

// QueryStore executes a single read-only SQL query (SELECT / WITH / EXPLAIN) against a named store
// using SQLite mode=ro + PRAGMA query_only=ON with timeout and row count caps.
func (sm *StoreManager) QueryStore(ctx context.Context, name, query string, params []any, maxRows int) (StoreQueryResult, error) {
	if err := ValidateStoreName(name); err != nil {
		return StoreQueryResult{}, err
	}
	normalizedSQL, err := validateReadOnlySQL(query)
	if err != nil {
		return StoreQueryResult{}, err
	}
	dbPath, err := sm.StoreDBPath(name)
	if err != nil {
		return StoreQueryResult{}, err
	}
	if !fileExists(dbPath) {
		return StoreQueryResult{}, fmt.Errorf("%w: %s (database file has not been created yet)", ErrStoreNotFound, name)
	}

	if maxRows <= 0 {
		maxRows = defaultStoreQueryMaxRows
	}
	if maxRows > maxStoreQueryRows {
		maxRows = maxStoreQueryRows
	}

	qctx, cancel := context.WithTimeout(ctx, storeQueryTimeout)
	defer cancel()

	sqlDB, err := openStoreReadOnly(qctx, dbPath)
	if err != nil {
		return StoreQueryResult{}, fmt.Errorf("open store %q: %w", name, err)
	}
	defer sqlDB.Close()

	rows, err := sqlDB.QueryContext(qctx, normalizedSQL, params...)
	if err != nil {
		return StoreQueryResult{}, fmt.Errorf("query store %q: %w", name, err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return StoreQueryResult{}, fmt.Errorf("read columns for %q: %w", name, err)
	}
	if cols == nil {
		cols = []string{}
	}

	resultRows := make([][]any, 0)
	truncated := false
	for rows.Next() {
		if len(resultRows) >= maxRows {
			truncated = true
			break
		}
		rawVals := make([]any, len(cols))
		scanPtrs := make([]any, len(cols))
		for i := range rawVals {
			scanPtrs[i] = &rawVals[i]
		}
		if err := rows.Scan(scanPtrs...); err != nil {
			return StoreQueryResult{}, fmt.Errorf("scan row for %q: %w", name, err)
		}
		row := make([]any, len(cols))
		for i, v := range rawVals {
			row[i] = normalizeSQLiteCell(v)
		}
		resultRows = append(resultRows, row)
	}
	if err := rows.Err(); err != nil {
		return StoreQueryResult{}, fmt.Errorf("iterate rows for %q: %w", name, err)
	}

	return StoreQueryResult{
		Columns:   cols,
		Rows:      resultRows,
		RowCount:  len(resultRows),
		Truncated: truncated,
	}, nil
}

// PreviewStoreTable returns paginated rows from a verified table or view in a named store.
func (sm *StoreManager) PreviewStoreTable(ctx context.Context, name, table string, limit, offset int) (StoreTablePreview, error) {
	if err := ValidateStoreName(name); err != nil {
		return StoreTablePreview{}, err
	}
	table = strings.TrimSpace(table)
	if table == "" {
		return StoreTablePreview{}, errors.New("table name must not be empty")
	}
	dbPath, err := sm.StoreDBPath(name)
	if err != nil {
		return StoreTablePreview{}, err
	}
	if !fileExists(dbPath) {
		return StoreTablePreview{}, fmt.Errorf("%w: %s", ErrStoreNotFound, name)
	}

	if limit <= 0 {
		limit = defaultStorePreviewLimit
	}
	if limit > maxStorePreviewLimit {
		limit = maxStorePreviewLimit
	}
	if offset < 0 {
		offset = 0
	}

	qctx, cancel := context.WithTimeout(ctx, storeQueryTimeout)
	defer cancel()

	sqlDB, err := openStoreReadOnly(qctx, dbPath)
	if err != nil {
		return StoreTablePreview{}, fmt.Errorf("open store %q: %w", name, err)
	}
	defer sqlDB.Close()

	var exists int
	if err := sqlDB.QueryRowContext(qctx, `
SELECT COUNT(1) FROM sqlite_master
WHERE type IN ('table', 'view') AND name = ? AND name NOT LIKE 'sqlite_%'
`, table).Scan(&exists); err != nil {
		return StoreTablePreview{}, err
	}
	if exists == 0 {
		return StoreTablePreview{}, fmt.Errorf("%w: table %q in store %q", ErrStoreNotFound, table, name)
	}

	quoted := quoteSQLiteIdent(table)
	var totalRows int64
	if err := sqlDB.QueryRowContext(qctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", quoted)).Scan(&totalRows); err != nil {
		totalRows = -1
	}

	rows, err := sqlDB.QueryContext(qctx, fmt.Sprintf("SELECT * FROM %s LIMIT ? OFFSET ?", quoted), limit+1, offset)
	if err != nil {
		return StoreTablePreview{}, fmt.Errorf("preview table %q in store %q: %w", table, name, err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return StoreTablePreview{}, err
	}
	if cols == nil {
		cols = []string{}
	}

	outRows := make([][]any, 0)
	hasMore := false
	for rows.Next() {
		if len(outRows) >= limit {
			hasMore = true
			break
		}
		rawVals := make([]any, len(cols))
		scanPtrs := make([]any, len(cols))
		for i := range rawVals {
			scanPtrs[i] = &rawVals[i]
		}
		if err := rows.Scan(scanPtrs...); err != nil {
			return StoreTablePreview{}, err
		}
		row := make([]any, len(cols))
		for i, v := range rawVals {
			row[i] = normalizeSQLiteCell(v)
		}
		outRows = append(outRows, row)
	}
	if err := rows.Err(); err != nil {
		return StoreTablePreview{}, err
	}

	return StoreTablePreview{
		Store:     name,
		Table:     table,
		Columns:   cols,
		Rows:      outRows,
		RowCount:  len(outRows),
		TotalRows: totalRows,
		Limit:     limit,
		Offset:    offset,
		HasMore:   hasMore,
	}, nil
}

func (sm *StoreManager) storeExistsOrReferenced(name string) (bool, error) {
	dbPath, err := sm.StoreDBPath(name)
	if err != nil {
		return false, err
	}
	if fileExists(dbPath) {
		return true, nil
	}
	if len(sm.collectReferences()[name]) > 0 {
		return true, nil
	}
	return false, nil
}

func (sm *StoreManager) collectReferences() map[string][]StoreReference {
	out := make(map[string][]StoreReference)
	if sm.jobs != nil {
		if jobs, err := sm.jobs.ListJobs(); err == nil {
			for _, j := range jobs {
				for _, st := range j.Stores {
					out[st.Name] = append(out[st.Name], StoreReference{
						Kind:   "job",
						ID:     j.ID,
						Name:   j.Name,
						Status: string(j.Status),
						Mode:   st.Mode,
					})
				}
			}
		}
	}
	if sm.customTools != nil {
		if tools, err := sm.customTools.ListTools(); err == nil {
			for _, t := range tools {
				for _, st := range t.Stores {
					out[st.Name] = append(out[st.Name], StoreReference{
						Kind:   "tool",
						ID:     t.ID,
						Name:   t.Name,
						Status: string(t.Status),
						Mode:   st.Mode,
					})
				}
			}
		}
	}
	for name := range out {
		sort.Slice(out[name], func(i, j int) bool {
			if out[name][i].Kind != out[name][j].Kind {
				return out[name][i].Kind < out[name][j].Kind
			}
			return out[name][i].ID < out[name][j].ID
		})
	}
	return out
}

func sqliteFileURI(path, rawQuery string) string {
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(path),
		OmitHost: true,
		RawQuery: rawQuery,
	}
	return u.String()
}

func openStoreReadOnly(ctx context.Context, dbPath string) (*sql.DB, error) {
	dsn := sqliteFileURI(dbPath, "mode=ro&_pragma=query_only(ON)&_pragma=busy_timeout(5000)")
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if _, err := sqlDB.ExecContext(ctx, "PRAGMA query_only = ON;"); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return sqlDB, nil
}

// ensureStoreDB creates the parent store directory and initializes data.db in WAL mode
// so subsequent Python sqlite3 connections automatically operate in WAL mode.
func ensureStoreDB(ctx context.Context, dbPath string) error {
	dir := filepath.Dir(dbPath)
	if err := mkdirAllInheritOwner(dir, 0o755); err != nil {
		return fmt.Errorf("create store dir %q: %w", dir, err)
	}
	existed := fileExists(dbPath)
	dsn := sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open store db %q: %w", dbPath, err)
	}
	sqlDB.SetMaxOpenConns(1)
	defer sqlDB.Close()

	if _, err := sqlDB.ExecContext(ctx, "PRAGMA journal_mode = WAL;"); err != nil {
		return fmt.Errorf("init WAL on store db %q: %w", dbPath, err)
	}
	if _, err := sqlDB.ExecContext(ctx, "PRAGMA busy_timeout = 5000;"); err != nil {
		return fmt.Errorf("set busy_timeout on store db %q: %w", dbPath, err)
	}
	if !existed {
		inheritFileOwner(dbPath, dbPath)
	}
	return nil
}

// snapshotSQLiteIfExists copies srcPath into dstPath via SQLite's online Backup API.
// Returns (true, nil) if srcPath existed and was copied, or (false, nil) if srcPath does not exist.
func snapshotSQLiteIfExists(ctx context.Context, srcPath, dstPath string) (bool, error) {
	if _, err := os.Stat(srcPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return false, err
	}
	srcURI := sqliteFileURI(srcPath, "mode=ro&_pragma=busy_timeout(5000)")
	source, err := sql.Open("sqlite", srcURI)
	if err != nil {
		return false, err
	}
	defer source.Close()

	conn, err := source.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	err = conn.Raw(func(driverConn any) error {
		backup, err := driverConn.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		}).NewBackup(dstPath)
		if err != nil {
			return err
		}
		_, err = backup.Step(-1)
		return errors.Join(err, backup.Finish())
	})
	if err != nil {
		return false, err
	}
	return true, nil
}

// cloneSQLiteSchemaIfExists creates a schema-only SQLite database at dstPath containing
// the tables, views, indexes, and triggers from srcPath with zero rows. Used for dry_run
// so unapproved draft scripts can validate SQL against real schemas without seeing user data.
func cloneSQLiteSchemaIfExists(ctx context.Context, srcPath, dstPath string) (bool, error) {
	if _, err := os.Stat(srcPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return false, err
	}

	source, err := openStoreReadOnly(ctx, srcPath)
	if err != nil {
		return false, err
	}
	defer source.Close()

	type ddlItem struct {
		objType string
		name    string
		ddl     string
	}
	rows, err := source.QueryContext(ctx, `
SELECT type, name, sql
FROM sqlite_master
WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%'
ORDER BY CASE type
    WHEN 'table' THEN 1
    WHEN 'index' THEN 2
    WHEN 'trigger' THEN 3
    WHEN 'view' THEN 4
    ELSE 5
END, rowid ASC
`)
	if err != nil {
		return false, fmt.Errorf("read schema from %q: %w", srcPath, err)
	}
	var virtualTables, normalTables, others []ddlItem
	for rows.Next() {
		var item ddlItem
		if err := rows.Scan(&item.objType, &item.name, &item.ddl); err != nil {
			_ = rows.Close()
			return false, err
		}
		trimmed := strings.TrimSpace(item.ddl)
		if trimmed == "" {
			continue
		}
		if item.objType == "table" {
			upper := strings.ToUpper(trimmed)
			if strings.HasPrefix(upper, "CREATE VIRTUAL TABLE") {
				virtualTables = append(virtualTables, item)
			} else {
				normalTables = append(normalTables, item)
			}
		} else {
			others = append(others, item)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()

	dstDSN := sqliteFileURI(dstPath, "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	dst, err := sql.Open("sqlite", dstDSN)
	if err != nil {
		return false, fmt.Errorf("create schema clone %q: %w", dstPath, err)
	}
	dst.SetMaxOpenConns(1)
	defer dst.Close()

	if _, err := dst.ExecContext(ctx, "PRAGMA foreign_keys = OFF;"); err != nil {
		return false, err
	}

	// Create virtual tables first (e.g. FTS5) so their internal shadow tables exist before
	// replaying regular tables; then skip any shadow table names already created in dst.
	for _, vt := range virtualTables {
		if _, err := dst.ExecContext(ctx, vt.ddl); err != nil {
			return false, fmt.Errorf("clone virtual table %q: %w", vt.name, err)
		}
	}

	existingInDst := make(map[string]bool)
	if len(virtualTables) > 0 {
		if existing, err := listSQLiteTableNamesConn(ctx, dst); err == nil {
			for _, n := range existing {
				existingInDst[n] = true
			}
		}
	}

	for _, tbl := range normalTables {
		if existingInDst[tbl.name] {
			continue
		}
		if _, err := dst.ExecContext(ctx, tbl.ddl); err != nil {
			return false, fmt.Errorf("clone table %q: %w", tbl.name, err)
		}
	}
	for _, obj := range others {
		if _, err := dst.ExecContext(ctx, obj.ddl); err != nil {
			return false, fmt.Errorf("clone %s %q: %w", obj.objType, obj.name, err)
		}
	}
	if _, err := dst.ExecContext(ctx, "PRAGMA foreign_keys = ON;"); err != nil {
		return false, err
	}
	return true, nil
}

func listSQLiteTableNames(ctx context.Context, dbPath string) ([]string, error) {
	qctx, cancel := context.WithTimeout(ctx, storeQueryTimeout)
	defer cancel()
	sqlDB, err := openStoreReadOnly(qctx, dbPath)
	if err != nil {
		return nil, err
	}
	defer sqlDB.Close()
	return listSQLiteTableNamesConn(qctx, sqlDB)
}

func listSQLiteTableNamesConn(ctx context.Context, sqlDB *sql.DB) ([]string, error) {
	rows, err := sqlDB.QueryContext(ctx, `
SELECT name FROM sqlite_master
WHERE type = 'table' AND name NOT LIKE 'sqlite_%'
ORDER BY name ASC
`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if names == nil {
		names = []string{}
	}
	return names, nil
}

func storeTotalSizeBytes(dbPath string, mainSize int64) int64 {
	total := mainSize
	for _, suffix := range []string{"-wal", "-shm"} {
		if info, err := os.Stat(dbPath + suffix); err == nil && !info.IsDir() {
			total += info.Size()
		}
	}
	return total
}

func quoteSQLiteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func normalizeSQLiteCell(v any) any {
	switch val := v.(type) {
	case nil:
		return nil
	case []byte:
		if utf8.Valid(val) {
			return truncateRunes(string(val), maxStoreCellChars)
		}
		if len(val) > 256 {
			return fmt.Sprintf("<binary %d bytes>", len(val))
		}
		return "base64:" + base64.StdEncoding.EncodeToString(val)
	case string:
		return truncateRunes(val, maxStoreCellChars)
	case time.Time:
		return val.UTC().Format(time.RFC3339)
	default:
		return val
	}
}

// validateReadOnlySQL ensures query is a single read-only SQL statement (SELECT, WITH, EXPLAIN, or VALUES).
// SQLite's mode=ro + PRAGMA query_only=ON additionally enforces read-only execution at the engine level.
func validateReadOnlySQL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("sql query must not be empty")
	}

	// Scan for multiple statements by finding semicolons outside strings and comments.
	var (
		inSingle      bool
		inDouble      bool
		inLineComment bool
		inBlock       bool
		firstSemi     = -1
	)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inLineComment {
			if c == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlock {
			if c == '*' && i+1 < len(s) && s[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if inDouble {
			if c == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i++
				} else {
					inDouble = false
				}
			}
			continue
		}
		if c == '-' && i+1 < len(s) && s[i+1] == '-' {
			inLineComment = true
			i++
			continue
		}
		if c == '/' && i+1 < len(s) && s[i+1] == '*' {
			inBlock = true
			i++
			continue
		}
		if c == '\'' {
			inSingle = true
			continue
		}
		if c == '"' {
			inDouble = true
			continue
		}
		if c == ';' {
			if firstSemi == -1 {
				firstSemi = i
			} else {
				return "", errors.New("multiple SQL statements are not allowed")
			}
		}
	}
	if firstSemi != -1 {
		trailing := stripLeadingSQLCommentsAndSpace(s[firstSemi+1:])
		if trailing != "" {
			return "", errors.New("multiple SQL statements are not allowed")
		}
		s = strings.TrimSpace(s[:firstSemi])
	}

	lead := stripLeadingSQLCommentsAndSpace(s)
	if lead == "" {
		return "", errors.New("sql query must not be empty")
	}
	keyword := leadingSQLKeyword(lead)
	switch keyword {
	case "SELECT", "WITH", "EXPLAIN", "VALUES":
		return s, nil
	default:
		return "", fmt.Errorf("only read-only SELECT/WITH/EXPLAIN queries are allowed (got %q)", keyword)
	}
}

func stripLeadingSQLCommentsAndSpace(s string) string {
	for {
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "--") {
			if nl := strings.IndexByte(s, '\n'); nl >= 0 {
				s = s[nl+1:]
				continue
			}
			return ""
		}
		if strings.HasPrefix(s, "/*") {
			if end := strings.Index(s[2:], "*/"); end >= 0 {
				s = s[end+4:]
				continue
			}
			return ""
		}
		return s
	}
}

func leadingSQLKeyword(s string) string {
	end := 0
	for end < len(s) {
		c := s[end]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
			end++
		} else {
			break
		}
	}
	return strings.ToUpper(s[:end])
}
