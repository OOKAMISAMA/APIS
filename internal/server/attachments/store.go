package attachments

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// StoredBlob describes a persisted attachment blob written to AttachmentStore.
type StoredBlob struct {
	StorageKey string
	SizeBytes  int64
	SHA256     string
}

// SessionDirInfo represents a top-level session subdirectory under the attachment root.
type SessionDirInfo struct {
	SessionID string
	ModTime   time.Time
}

// AttachmentStore abstracts physical storage for session image attachments.
// LocalStore provides the default single-container filesystem implementation.
type AttachmentStore interface {
	Save(ctx context.Context, sessionID, attachmentID, ext string, r io.Reader) (*StoredBlob, error)
	Open(ctx context.Context, storageKey string) (io.ReadSeekCloser, error)
	Delete(ctx context.Context, storageKey string) error
	DeleteSessionDir(ctx context.Context, sessionID string) error
	ListSessionDirs(ctx context.Context) ([]SessionDirInfo, error)
	CleanupStaleTempFiles(ctx context.Context, cutoff time.Time) (int, error)
	UsageBytes(ctx context.Context) (int64, error)
}

// LocalStore stores session attachments under <rootDir>/<sessionID>/<attachmentID><ext>
// using atomic temporary-file renames and strict path containment checks.
type LocalStore struct {
	rootDir string
}

var _ AttachmentStore = (*LocalStore)(nil)

// NewLocalStore initializes a LocalStore at rootDir, creating the directory if needed.
func NewLocalStore(rootDir string) (*LocalStore, error) {
	trimmed := strings.TrimSpace(rootDir)
	if trimmed == "" {
		return nil, fmt.Errorf("empty attachments root directory: %w", ErrInvalidPath)
	}
	absRoot, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, fmt.Errorf("resolve attachments root directory %q: %w", rootDir, err)
	}
	absRoot = filepath.Clean(absRoot)
	if err := os.MkdirAll(absRoot, 0o750); err != nil {
		return nil, fmt.Errorf("create attachments root directory %q: %w", absRoot, err)
	}
	return &LocalStore{rootDir: absRoot}, nil
}

// RootDir returns the cleaned absolute root directory managed by this LocalStore.
func (s *LocalStore) RootDir() string {
	if s == nil {
		return ""
	}
	return s.rootDir
}

// GenerateAttachmentID generates a cryptographically random 128-bit attachment ID ("att_<32hex>").
func GenerateAttachmentID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate attachment id: %w", err)
	}
	return "att_" + hex.EncodeToString(buf[:]), nil
}

// ValidateIDSegment ensures a session or attachment ID is strictly alphanumeric plus '-' and '_'
// with length 1..64, preventing any path traversal or separator injection.
func ValidateIDSegment(id string) error {
	if len(id) == 0 || len(id) > 64 {
		return fmt.Errorf("id segment length %d out of range: %w", len(id), ErrInvalidPath)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '-' && c != '_' {
			return fmt.Errorf("invalid character %q in id segment: %w", c, ErrInvalidPath)
		}
	}
	return nil
}

// ValidateExtension ensures ext is strictly one of the whitelisted canonical attachment extensions.
func ValidateExtension(ext string) error {
	switch ext {
	case ".png", ".jpg", ".webp", ".log":
		return nil
	default:
		return fmt.Errorf("unsupported extension %q: %w", ext, ErrInvalidPath)
	}
}

// CanonicalExtensionForMIME returns the canonical lowercase filename extension for a whitelisted MIME.
func CanonicalExtensionForMIME(mimeType string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/png":
		return ".png", nil
	case "image/jpeg":
		return ".jpg", nil
	case "image/webp":
		return ".webp", nil
	case "text/plain", "text/plain; charset=utf-8":
		return ".log", nil
	default:
		return "", fmt.Errorf("unsupported mime %q: %w", mimeType, ErrUnsupportedMediaType)
	}
}

func (s *LocalStore) resolveSafeKey(storageKey string) (string, error) {
	if s == nil || s.rootDir == "" {
		return "", fmt.Errorf("uninitialized local store: %w", ErrInvalidPath)
	}
	if storageKey == "" || strings.ContainsAny(storageKey, "\\\x00") || strings.HasPrefix(storageKey, "/") {
		return "", fmt.Errorf("invalid storage key %q: %w", storageKey, ErrInvalidPath)
	}
	parts := strings.Split(storageKey, "/")
	if len(parts) != 2 {
		return "", fmt.Errorf("storage key must have session/file format: %w", ErrInvalidPath)
	}
	if err := ValidateIDSegment(parts[0]); err != nil {
		return "", err
	}
	fileName := parts[1]
	ext := filepath.Ext(fileName)
	if err := ValidateExtension(ext); err != nil {
		return "", err
	}
	attID := strings.TrimSuffix(fileName, ext)
	if err := ValidateIDSegment(attID); err != nil {
		return "", err
	}

	absPath := filepath.Clean(filepath.Join(s.rootDir, parts[0], fileName))
	if err := s.assertContained(absPath); err != nil {
		return "", err
	}
	return absPath, nil
}

func (s *LocalStore) resolveSafeSessionDir(sessionID string) (string, error) {
	if s == nil || s.rootDir == "" {
		return "", fmt.Errorf("uninitialized local store: %w", ErrInvalidPath)
	}
	if err := ValidateIDSegment(sessionID); err != nil {
		return "", err
	}
	absDir := filepath.Clean(filepath.Join(s.rootDir, sessionID))
	if err := s.assertContained(absDir); err != nil {
		return "", err
	}
	return absDir, nil
}

func (s *LocalStore) assertContained(absTarget string) error {
	rel, err := filepath.Rel(s.rootDir, absTarget)
	if err != nil {
		return fmt.Errorf("rel path check failed: %w", ErrInvalidPath)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("path escapes attachment root: %w", ErrInvalidPath)
	}
	return nil
}

// Save atomically persists r to <rootDir>/<sessionID>/<attachmentID><ext>.
func (s *LocalStore) Save(ctx context.Context, sessionID, attachmentID, ext string, r io.Reader) (*StoredBlob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("nil reader: %w", ErrInvalidPath)
	}
	if err := ValidateIDSegment(sessionID); err != nil {
		return nil, err
	}
	if err := ValidateIDSegment(attachmentID); err != nil {
		return nil, err
	}
	if err := ValidateExtension(ext); err != nil {
		return nil, err
	}

	storageKey := sessionID + "/" + attachmentID + ext
	finalPath, err := s.resolveSafeKey(storageKey)
	if err != nil {
		return nil, err
	}

	sessionDir := filepath.Dir(finalPath)
	if err := os.MkdirAll(sessionDir, 0o750); err != nil {
		return nil, fmt.Errorf("create session attachment dir: %w", err)
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, fmt.Errorf("generate temp suffix: %w", err)
	}
	tmpPath := filepath.Join(sessionDir, ".tmp-"+hex.EncodeToString(rnd[:]))

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return nil, fmt.Errorf("create temp attachment file: %w", err)
	}

	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(f, hasher), r)
	if copyErr != nil {
		_ = f.Close()
		return nil, fmt.Errorf("write temp attachment file: %w", copyErr)
	}
	if err := ctx.Err(); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close temp attachment file: %w", err)
	}

	if err := os.Rename(tmpPath, finalPath); err != nil {
		return nil, fmt.Errorf("commit attachment file: %w", err)
	}
	cleanupTmp = false

	return &StoredBlob{
		StorageKey: storageKey,
		SizeBytes:  written,
		SHA256:     hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

// Open opens a stored attachment blob for read-only streaming.
func (s *LocalStore) Open(ctx context.Context, storageKey string) (io.ReadSeekCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absPath, err := s.resolveSafeKey(storageKey)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("open attachment %q: %w", storageKey, ErrNotFound)
		}
		return nil, fmt.Errorf("open attachment %q: %w", storageKey, err)
	}
	return f, nil
}

// Delete idempotently removes a single stored attachment file.
func (s *LocalStore) Delete(ctx context.Context, storageKey string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	absPath, err := s.resolveSafeKey(storageKey)
	if err != nil {
		return err
	}
	if err := os.Remove(absPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete attachment %q: %w", storageKey, err)
	}
	return nil
}

// DeleteSessionDir idempotently removes the entire attachment directory for sessionID.
func (s *LocalStore) DeleteSessionDir(ctx context.Context, sessionID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	absDir, err := s.resolveSafeSessionDir(sessionID)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(absDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete session attachment dir %q: %w", sessionID, err)
	}
	return nil
}

// ListSessionDirs lists top-level session directories under rootDir for GC reconciliation.
func (s *LocalStore) ListSessionDirs(ctx context.Context) ([]SessionDirInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.rootDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read attachments root dir: %w", err)
	}

	dirs := make([]SessionDirInfo, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil {
			continue
		}
		dirs = append(dirs, SessionDirInfo{
			SessionID: entry.Name(),
			ModTime:   info.ModTime().UTC(),
		})
	}
	return dirs, nil
}

// CleanupStaleTempFiles removes leftover `.tmp-*` files older than cutoff under rootDir.
func (s *LocalStore) CleanupStaleTempFiles(ctx context.Context, cutoff time.Time) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	removed := 0
	err := filepath.WalkDir(s.rootDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasPrefix(d.Name(), ".tmp-") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().UTC().Before(cutoff.UTC()) {
			if rmErr := os.Remove(p); rmErr == nil {
				removed++
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, fmt.Errorf("cleanup stale temp files: %w", err)
	}
	return removed, nil
}

// UsageBytes walks rootDir and sums the size of all regular files.
func (s *LocalStore) UsageBytes(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var total int64
	err := filepath.WalkDir(s.rootDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("calculate attachment usage bytes: %w", err)
	}
	return total, nil
}
