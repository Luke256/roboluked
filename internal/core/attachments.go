package core

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"roboluked/internal/config"
	"roboluked/internal/db"
)

const (
	defaultReadAttachmentChars = 4000
	binaryProbeBytes           = 8192
)

var (
	ErrAttachmentNotFound = errors.New("attachment not found")
	ErrAttachmentExpired  = errors.New("attachment has expired")
	ErrAttachmentTooLarge = errors.New("attachment exceeds maximum file size")
	ErrInvalidAttachment  = errors.New("invalid attachment id")
)

// IncomingAttachment summarizes an attachment received on a frontend message.
// Either ID is populated (cached successfully) or SkipReason explains why it was not cached.
type IncomingAttachment struct {
	ID          string
	Filename    string
	ContentType string
	SizeBytes   int64
	SkipReason  string
}

// AttachmentTextResult holds a bounded text slice read from a cached attachment.
type AttachmentTextResult struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	IsBinary    bool   `json:"is_binary"`
	Content     string `json:"content,omitempty"`
	Offset      int    `json:"offset"`
	CharsRead   int    `json:"chars_read"`
	NextOffset  int    `json:"next_offset,omitempty"`
	Truncated   bool   `json:"truncated"`
	Hint        string `json:"hint,omitempty"`
}

// AttachmentManager manages short-term cached file attachments on disk and in core.db.
type AttachmentManager struct {
	cfg *config.Config
	db  *db.DB
	now func() time.Time
	mu  sync.Mutex
}

// NewAttachmentManager constructs an AttachmentManager backed by config and core.db.
func NewAttachmentManager(cfg *config.Config, coreDB *db.DB, now func() time.Time) (*AttachmentManager, error) {
	if cfg == nil {
		return nil, errors.New("config must not be nil")
	}
	if now == nil {
		now = time.Now
	}
	return &AttachmentManager{
		cfg: cfg,
		db:  coreDB,
		now: now,
	}, nil
}

// ValidateAttachmentID ensures an attachment ID is a safe single path component.
func ValidateAttachmentID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: must not be empty", ErrInvalidAttachment)
	}
	if id == "." || id == ".." || strings.ContainsAny(id, `/\`) || filepath.Base(id) != id {
		return fmt.Errorf("%w: %q", ErrInvalidAttachment, id)
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return fmt.Errorf("%w: %q", ErrInvalidAttachment, id)
		}
	}
	return nil
}

// ValidateAttachmentIDs validates, trims, and deduplicates a slice of attachment IDs.
func ValidateAttachmentIDs(ids []string) ([]string, error) {
	if len(ids) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if err := ValidateAttachmentID(id); err != nil {
			return nil, err
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

// SaveFromReader streams an uploaded file into the attachment cache, enforcing max file size,
// computing SHA-256, recording metadata in core.db, and evicting expired/excess entries.
func (am *AttachmentManager) SaveFromReader(ctx context.Context, source, filename, contentType string, r io.Reader, declaredSize int64) (db.Attachment, error) {
	if am.db == nil {
		return db.Attachment{}, errors.New("core db is not configured")
	}
	if r == nil {
		return db.Attachment{}, errors.New("attachment reader must not be nil")
	}

	maxBytes := am.maxFileSizeBytes()
	if declaredSize > maxBytes {
		return db.Attachment{}, fmt.Errorf("%w (%s > %s)", ErrAttachmentTooLarge, formatBytes(declaredSize), formatBytes(maxBytes))
	}

	am.mu.Lock()
	defer am.mu.Unlock()

	attID, err := newAttachmentID()
	if err != nil {
		return db.Attachment{}, err
	}

	safeName := sanitizeAttachmentFilename(filename)
	attDir := filepath.Join(am.cfg.AttachmentsDir(), attID)
	if err := mkdirAllInheritOwner(attDir, 0o700); err != nil {
		return db.Attachment{}, fmt.Errorf("create attachment dir: %w", err)
	}
	cleanupDir := true
	defer func() {
		if cleanupDir {
			_ = os.RemoveAll(attDir)
		}
	}()

	tmpFile, err := os.CreateTemp(attDir, ".upload-*")
	if err != nil {
		return db.Attachment{}, fmt.Errorf("create temp attachment file: %w", err)
	}
	tmpPath := tmpFile.Name()

	hasher := sha256.New()
	limited := io.LimitReader(r, maxBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(tmpFile, hasher), limited)
	closeErr := tmpFile.Close()
	if copyErr != nil {
		return db.Attachment{}, fmt.Errorf("read attachment data: %w", copyErr)
	}
	if closeErr != nil {
		return db.Attachment{}, fmt.Errorf("close temp attachment file: %w", closeErr)
	}
	if written > maxBytes {
		return db.Attachment{}, fmt.Errorf("%w (> %s)", ErrAttachmentTooLarge, formatBytes(maxBytes))
	}

	finalPath := filepath.Join(attDir, safeName)
	_ = os.Chmod(tmpPath, 0o600)
	inheritFileOwner(tmpPath, finalPath)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return db.Attachment{}, fmt.Errorf("finalize attachment file: %w", err)
	}

	now := am.now().UTC()
	ttl := time.Duration(am.ttlHours()) * time.Hour
	src := strings.TrimSpace(source)
	if src == "" {
		src = "discord"
	}
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		ct = "application/octet-stream"
	}
	origName := strings.TrimSpace(filename)
	if origName == "" {
		origName = safeName
	}

	rec := db.Attachment{
		ID:          attID,
		Source:      src,
		Filename:    origName,
		ContentType: ct,
		SizeBytes:   written,
		SHA256:      hex.EncodeToString(hasher.Sum(nil)),
		LocalPath:   finalPath,
		CreatedAt:   now,
		ExpiresAt:   now.Add(ttl),
	}
	if err := am.db.InsertAttachment(ctx, rec); err != nil {
		return db.Attachment{}, err
	}
	cleanupDir = false

	_ = am.cleanupLocked(ctx)
	return rec, nil
}

// Get retrieves a valid, non-expired cached attachment whose file still exists on disk.
func (am *AttachmentManager) Get(ctx context.Context, id string) (db.Attachment, error) {
	if am.db == nil {
		return db.Attachment{}, errors.New("core db is not configured")
	}
	id = strings.TrimSpace(id)
	if err := ValidateAttachmentID(id); err != nil {
		return db.Attachment{}, err
	}

	am.mu.Lock()
	defer am.mu.Unlock()

	rec, err := am.db.GetAttachment(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return db.Attachment{}, fmt.Errorf("%w: %s", ErrAttachmentNotFound, id)
		}
		return db.Attachment{}, err
	}
	if !rec.ExpiresAt.After(am.now().UTC()) {
		am.removeAttachmentLocked(ctx, rec)
		return db.Attachment{}, fmt.Errorf("%w: %s", ErrAttachmentExpired, id)
	}
	if !fileExists(rec.LocalPath) {
		_ = am.db.DeleteAttachment(ctx, rec.ID)
		return db.Attachment{}, fmt.Errorf("%w: %s (file missing)", ErrAttachmentNotFound, id)
	}
	return rec, nil
}

// ListActive cleans expired entries and returns all currently cached active attachments (newest first).
func (am *AttachmentManager) ListActive(ctx context.Context) ([]db.Attachment, error) {
	if am.db == nil {
		return nil, nil
	}
	am.mu.Lock()
	defer am.mu.Unlock()

	if err := am.cleanupLocked(ctx); err != nil {
		return nil, err
	}
	items, err := am.db.ListActiveAttachments(ctx, am.now().UTC())
	if err != nil {
		return nil, err
	}
	active := make([]db.Attachment, 0, len(items))
	for _, item := range items {
		if !fileExists(item.LocalPath) {
			_ = am.db.DeleteAttachment(ctx, item.ID)
			continue
		}
		active = append(active, item)
	}
	return active, nil
}

// Cleanup removes expired attachments and evicts the oldest attachments beyond MaxCachedFiles.
func (am *AttachmentManager) Cleanup(ctx context.Context) error {
	if am.db == nil {
		return nil
	}
	am.mu.Lock()
	defer am.mu.Unlock()
	return am.cleanupLocked(ctx)
}

func (am *AttachmentManager) cleanupLocked(ctx context.Context) error {
	now := am.now().UTC()
	expired, err := am.db.ListExpiredAttachments(ctx, now)
	if err != nil {
		return err
	}
	for _, rec := range expired {
		am.removeAttachmentLocked(ctx, rec)
	}

	maxCached := am.maxCachedFiles()
	excess, err := am.db.ListExcessAttachments(ctx, maxCached)
	if err != nil {
		return err
	}
	for _, rec := range excess {
		am.removeAttachmentLocked(ctx, rec)
	}
	return nil
}

func (am *AttachmentManager) removeAttachmentLocked(ctx context.Context, rec db.Attachment) {
	if rec.ID != "" && ValidateAttachmentID(rec.ID) == nil {
		attDir := filepath.Join(am.cfg.AttachmentsDir(), rec.ID)
		_ = os.RemoveAll(attDir)
	}
	if rec.LocalPath != "" {
		_ = os.Remove(rec.LocalPath)
	}
	_ = am.db.DeleteAttachment(ctx, rec.ID)
}

// ReadText reads a bounded UTF-8 text slice from a cached attachment without loading the whole file
// into memory. Binary files are detected and rejected cleanly with IsBinary=true.
func (am *AttachmentManager) ReadText(ctx context.Context, id string, offset, maxChars int) (AttachmentTextResult, error) {
	rec, err := am.Get(ctx, id)
	if err != nil {
		return AttachmentTextResult{}, err
	}
	if offset < 0 {
		offset = 0
	}
	capChars := am.readMaxChars()
	if maxChars <= 0 {
		maxChars = defaultReadAttachmentChars
	}
	if maxChars > capChars {
		maxChars = capChars
	}

	f, err := os.Open(rec.LocalPath)
	if err != nil {
		return AttachmentTextResult{}, fmt.Errorf("open attachment %q: %w", rec.ID, err)
	}
	defer f.Close()

	// Probe leading bytes for binary content before attempting UTF-8 reading.
	probe := make([]byte, binaryProbeBytes)
	n, readErr := f.Read(probe)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return AttachmentTextResult{}, fmt.Errorf("probe attachment %q: %w", rec.ID, readErr)
	}
	probe = probe[:n]
	if isBinaryContent(probe) {
		return AttachmentTextResult{
			ID:          rec.ID,
			Filename:    rec.Filename,
			ContentType: rec.ContentType,
			SizeBytes:   rec.SizeBytes,
			IsBinary:    true,
			Offset:      offset,
			Hint:        "バイナリまたは特殊形式のファイルです。中身を解析するには attachment_ids と triggers=[{\"type\":\"once\",\"on_approve\":true}] を指定した一度限りのジョブを作成して承認リクエストを送ってください。",
		}, nil
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return AttachmentTextResult{}, fmt.Errorf("seek attachment %q: %w", rec.ID, err)
	}
	br := bufio.NewReaderSize(f, 32*1024)

	// Skip offset runes.
	for skipped := 0; skipped < offset; skipped++ {
		_, _, err := br.ReadRune()
		if errors.Is(err, io.EOF) {
			return AttachmentTextResult{
				ID:          rec.ID,
				Filename:    rec.Filename,
				ContentType: rec.ContentType,
				SizeBytes:   rec.SizeBytes,
				IsBinary:    false,
				Content:     "",
				Offset:      offset,
				CharsRead:   0,
				Truncated:   false,
			}, nil
		}
		if err != nil {
			return AttachmentTextResult{}, fmt.Errorf("read attachment %q: %w", rec.ID, err)
		}
	}

	var b strings.Builder
	charsRead := 0
	for charsRead < maxChars {
		r, _, err := br.ReadRune()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return AttachmentTextResult{}, fmt.Errorf("read attachment %q: %w", rec.ID, err)
		}
		b.WriteRune(r)
		charsRead++
	}

	truncated := false
	if _, _, err := br.ReadRune(); err == nil {
		truncated = true
	}

	res := AttachmentTextResult{
		ID:          rec.ID,
		Filename:    rec.Filename,
		ContentType: rec.ContentType,
		SizeBytes:   rec.SizeBytes,
		IsBinary:    false,
		Content:     b.String(),
		Offset:      offset,
		CharsRead:   charsRead,
		Truncated:   truncated,
	}
	if truncated {
		res.NextOffset = offset + charsRead
	}
	return res, nil
}

func (am *AttachmentManager) maxFileSizeBytes() int64 {
	if am.cfg.Attachments.MaxFileSizeBytes > 0 {
		return am.cfg.Attachments.MaxFileSizeBytes
	}
	return 25 << 20
}

func (am *AttachmentManager) ttlHours() int {
	if am.cfg.Attachments.TTLHours > 0 {
		return am.cfg.Attachments.TTLHours
	}
	return 24
}

func (am *AttachmentManager) maxCachedFiles() int {
	if am.cfg.Attachments.MaxCachedFiles > 0 {
		return am.cfg.Attachments.MaxCachedFiles
	}
	return 20
}

func (am *AttachmentManager) readMaxChars() int {
	if am.cfg.Attachments.ReadMaxChars > 0 {
		return am.cfg.Attachments.ReadMaxChars
	}
	return 8000
}

func newAttachmentID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate attachment id: %w", err)
	}
	return "att_" + hex.EncodeToString(b[:]), nil
}

func sanitizeAttachmentFilename(name string) string {
	name = strings.TrimSpace(name)
	// Strip any path prefix using both slash styles.
	if idx := strings.LastIndexAny(name, `/\`); idx >= 0 {
		name = name[idx+1:]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r == 0 || r < 0x20 || r == 0x7f:
			continue
		case strings.ContainsRune(`<>:"/\|?*`, r):
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	cleaned := strings.TrimSpace(strings.Trim(b.String(), "."))
	if cleaned == "" {
		return "attachment.bin"
	}
	runes := []rune(cleaned)
	if len(runes) > 120 {
		cleaned = string(runes[:120])
	}
	return cleaned
}

// isBinaryContent returns true when sample looks like a binary file (contains NUL bytes,
// SQLite header, invalid UTF-8 sequences beyond a trailing partial rune, or excessive control bytes).
func isBinaryContent(sample []byte) bool {
	if len(sample) == 0 {
		return false
	}
	// Trim up to 3 trailing bytes if they could be an incomplete UTF-8 rune split at buffer boundary.
	check := sample
	for i := 0; i < 3 && len(check) > 0 && !utf8.Valid(check); i++ {
		if utf8.RuneStart(check[len(check)-1]) {
			check = check[:len(check)-1]
			break
		}
		check = check[:len(check)-1]
	}

	nonPrintable := 0
	for _, b := range sample {
		if b == 0 {
			return true
		}
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' && b != '\f' {
			nonPrintable++
		}
	}
	if len(check) > 0 && !utf8.Valid(check) {
		return true
	}
	if len(sample) >= 16 && float64(nonPrintable)/float64(len(sample)) > 0.1 {
		return true
	}
	// Check for excessive non-printable unicode control runes.
	ctrlRunes := 0
	totalRunes := 0
	for len(check) > 0 {
		r, sz := utf8.DecodeRune(check)
		check = check[sz:]
		totalRunes++
		if r == utf8.RuneError && sz == 1 {
			return true
		}
		if unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r' {
			ctrlRunes++
		}
	}
	return totalRunes >= 16 && float64(ctrlRunes)/float64(totalRunes) > 0.1
}

// FormatIncomingAttachments renders concise metadata lines (never file contents) for
// recording into messages and passing to the Agent.
func FormatIncomingAttachments(atts []IncomingAttachment) string {
	if len(atts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[添付ファイル]")
	for _, a := range atts {
		name := strings.TrimSpace(a.Filename)
		if name == "" {
			name = "attachment"
		}
		if a.SkipReason != "" {
			fmt.Fprintf(&b, "\n- name=%q size=%s status=%s", name, formatBytes(a.SizeBytes), a.SkipReason)
			continue
		}
		ct := strings.TrimSpace(a.ContentType)
		if ct == "" {
			ct = "application/octet-stream"
		}
		fmt.Fprintf(&b, "\n- id=%s name=%q size=%s type=%q", a.ID, name, formatBytes(a.SizeBytes), ct)
	}
	return b.String()
}

func formatBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024.0)
	default:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024.0*1024.0))
	}
}
