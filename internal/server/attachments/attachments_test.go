package attachments

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func makeValidPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 30, G: 120, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makeValidJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 200, G: 80, B: 40, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func makeValidGIF(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	return buf.Bytes()
}

// makeMinimalStaticWebP builds a valid 1x1 lossless VP8L WebP image recognized by
// both http.DetectContentType and golang.org/x/image/webp.
func makeMinimalStaticWebP() []byte {
	// Standard 1x1 transparent lossless VP8L WebP (26 bytes).
	return []byte{
		'R', 'I', 'F', 'F',
		0x1a, 0x00, 0x00, 0x00, // file size - 8 = 26
		'W', 'E', 'B', 'P',
		'V', 'P', '8', 'L',
		0x0e, 0x00, 0x00, 0x00, // VP8L chunk size = 14
		0x2f, 0x00, 0x00, 0x00, 0x00, 0x00, 0x07, 0x10, 0xfe, 0x8f, 0xfe, 0x07, 0x00, 0x00,
	}
}

// makeVP8XWebP builds a RIFF/WEBP container starting with a VP8X chunk (with configurable flags)
// followed by a VP8L 1x1 payload.
func makeVP8XWebP(flags byte, w, h int) []byte {
	vp8xPayload := make([]byte, 10)
	vp8xPayload[0] = flags
	// Canvas width-1 and height-1 are 24-bit little-endian integers at offsets 4..6 and 7..9.
	wm1 := uint32(w - 1)
	hm1 := uint32(h - 1)
	vp8xPayload[4] = byte(wm1)
	vp8xPayload[5] = byte(wm1 >> 8)
	vp8xPayload[6] = byte(wm1 >> 16)
	vp8xPayload[7] = byte(hm1)
	vp8xPayload[8] = byte(hm1 >> 8)
	vp8xPayload[9] = byte(hm1 >> 16)

	vp8lPayload := []byte{0x2f, 0x00, 0x00, 0x00, 0x00, 0x00, 0x07, 0x10, 0xfe, 0x8f, 0xfe, 0x07, 0x00, 0x00}

	var body bytes.Buffer
	body.WriteString("WEBP")
	body.WriteString("VP8X")
	_ = binary.Write(&body, binary.LittleEndian, uint32(len(vp8xPayload)))
	body.Write(vp8xPayload)
	body.WriteString("VP8L")
	_ = binary.Write(&body, binary.LittleEndian, uint32(len(vp8lPayload)))
	body.Write(vp8lPayload)

	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(body.Len()))
	out.Write(body.Bytes())
	return out.Bytes()
}

// makePNGHeaderBomb constructs a tiny (~67 byte) PNG claiming w x h in IHDR with valid CRCs.
func makePNGHeaderBomb(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})

	writeChunk := func(typ string, data []byte) {
		_ = binary.Write(&buf, binary.BigEndian, uint32(len(data)))
		buf.WriteString(typ)
		buf.Write(data)
		crc := crc32.NewIEEE()
		_, _ = crc.Write([]byte(typ))
		_, _ = crc.Write(data)
		_ = binary.Write(&buf, binary.BigEndian, crc.Sum32())
	}

	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA
	writeChunk("IHDR", ihdr)
	writeChunk("IEND", nil)
	return buf.Bytes()
}

func TestValidateImageReader_ValidFormats(t *testing.T) {
	t.Run("png", func(t *testing.T) {
		raw := makeValidPNG(t, 64, 32)
		got, err := ValidateImageReader(bytes.NewReader(raw), DefaultMaxBytes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.MIMEType != "image/png" || got.Extension != ".png" || got.Width != 64 || got.Height != 32 {
			t.Fatalf("unexpected metadata: %+v", got)
		}
		if got.SizeBytes != int64(len(raw)) || len(got.SHA256) != 64 {
			t.Fatalf("unexpected size/hash: size=%d sha=%q", got.SizeBytes, got.SHA256)
		}
	})

	t.Run("jpeg", func(t *testing.T) {
		raw := makeValidJPEG(t, 48, 24)
		got, err := ValidateImageReader(bytes.NewReader(raw), DefaultMaxBytes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.MIMEType != "image/jpeg" || got.Extension != ".jpg" || got.Width != 48 || got.Height != 24 {
			t.Fatalf("unexpected metadata: %+v", got)
		}
	})

	t.Run("static_webp_vp8l", func(t *testing.T) {
		raw := makeMinimalStaticWebP()
		got, err := ValidateImageReader(bytes.NewReader(raw), DefaultMaxBytes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.MIMEType != "image/webp" || got.Extension != ".webp" || got.Width != 1 || got.Height != 1 {
			t.Fatalf("unexpected metadata: %+v", got)
		}
	})

	t.Run("static_webp_vp8x_without_animation_flag", func(t *testing.T) {
		raw := makeVP8XWebP(0x10, 128, 64) // Alpha bit only, Animation bit (0x02) unset
		got, err := ValidateImageReader(bytes.NewReader(raw), DefaultMaxBytes)
		if err != nil {
			t.Fatalf("unexpected error for static VP8X webp: %v", err)
		}
		if got.MIMEType != "image/webp" || got.Width != 128 || got.Height != 64 {
			t.Fatalf("unexpected metadata: %+v", got)
		}
	})
}

func TestValidateImageReader_RejectsSpoofingAnimatedAndBombs(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
		maxSize int64
		wantErr error
	}{
		{
			name:    "svg_xss",
			payload: []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
			wantErr: ErrUnsupportedMediaType,
		},
		{
			name:    "html_payload",
			payload: []byte(`<!DOCTYPE html><html><body><script>alert(1)</script></body></html>`),
			wantErr: ErrUnsupportedMediaType,
		},
		{
			name:    "gif_disallowed",
			payload: makeValidGIF(t, 16, 16),
			wantErr: ErrUnsupportedMediaType,
		},
		{
			name:    "animated_webp_vp8x_flag",
			payload: makeVP8XWebP(0x02, 64, 64),
			wantErr: ErrUnsupportedMediaType,
		},
		{
			name:    "corrupted_png_magic_only",
			payload: []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 1, 2, 3},
			wantErr: ErrUnsupportedMediaType,
		},
		{
			name:    "decompression_bomb_50000x50000",
			payload: makePNGHeaderBomb(50000, 50000),
			wantErr: ErrDimensionsExceeded,
		},
		{
			name:    "edge_exceeds_8192",
			payload: makePNGHeaderBomb(8193, 100),
			wantErr: ErrDimensionsExceeded,
		},
		{
			name:    "total_pixels_exceeds_33mp",
			payload: makePNGHeaderBomb(6000, 6000), // 36,000,000 > 33,554,432
			wantErr: ErrDimensionsExceeded,
		},
		{
			name:    "exceeds_max_bytes",
			payload: makeValidPNG(t, 32, 32),
			maxSize: 32,
			wantErr: ErrTooLarge,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			_, err := ValidateImageReader(bytes.NewReader(tc.payload), tc.maxSize)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err=%v, want %v", err, tc.wantErr)
			}
			if time.Since(start) > 200*time.Millisecond {
				t.Fatalf("validation took too long (%v), possible bomb decode", time.Since(start))
			}
		})
	}
}

func TestSanitizeFilename(t *testing.T) {
	if got := SanitizeFilename("../../etc/passwd"); got != "passwd" {
		t.Fatalf("got %q, want passwd", got)
	}
	if got := SanitizeFilename(`C:\Users\ops\..\secret\error\x00.png`); strings.ContainsAny(got, `/\`) {
		t.Fatalf("sanitized filename still contains separator: %q", got)
	}
	if got := SanitizeFilename("line1\r\nSet-Cookie: evil\x00.png"); strings.ContainsAny(got, "\r\n\x00") {
		t.Fatalf("sanitized filename still contains control chars: %q", got)
	}
	longName := strings.Repeat("图", 300) + ".png"
	if got := SanitizeFilename(longName); len([]rune(got)) != MaxFilenameRunes {
		t.Fatalf("got %d runes, want %d", len([]rune(got)), MaxFilenameRunes)
	}
	if got := SanitizeFilename(".."); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

func TestLocalStore_AtomicSaveOpenDeleteAndTraversal(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	ls, err := NewLocalStore(root)
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}

	payload := makeValidPNG(t, 10, 10)
	attID, err := GenerateAttachmentID()
	if err != nil {
		t.Fatalf("GenerateAttachmentID: %v", err)
	}

	blob, err := ls.Save(ctx, "sess_01", attID, ".png", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if blob.StorageKey != "sess_01/"+attID+".png" || blob.SizeBytes != int64(len(payload)) {
		t.Fatalf("unexpected blob: %+v", blob)
	}

	// Ensure no leftover .tmp-* files exist.
	entries, err := os.ReadDir(filepath.Join(root, "sess_01"))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("unexpected leftover temp file %q", e.Name())
		}
	}

	rc, err := ls.Open(ctx, blob.StorageKey)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	gotBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("stored bytes mismatch")
	}

	// Path traversal and invalid extension checks.
	badKeys := []string{
		"../secret.png",
		"sess_01/../../etc/passwd",
		"sess_01/att_1.svg",
		`/etc/passwd`,
		`sess_01\att_1.png`,
		"sess_01/att_1.png\x00",
	}
	for _, k := range badKeys {
		if _, err := ls.Open(ctx, k); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("Open(%q) got err=%v, want ErrInvalidPath", k, err)
		}
		if err := ls.Delete(ctx, k); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("Delete(%q) got err=%v, want ErrInvalidPath", k, err)
		}
	}
	if err := ls.DeleteSessionDir(ctx, "../escape"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("DeleteSessionDir traversal got err=%v, want ErrInvalidPath", err)
	}
	if _, err := ls.Save(ctx, "../escape", attID, ".png", bytes.NewReader(payload)); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Save traversal got err=%v, want ErrInvalidPath", err)
	}

	// Delete is idempotent.
	if err := ls.Delete(ctx, blob.StorageKey); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := ls.Delete(ctx, blob.StorageKey); err != nil {
		t.Fatalf("second Delete should be idempotent: %v", err)
	}
	if _, err := ls.Open(ctx, blob.StorageKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open deleted got err=%v, want ErrNotFound", err)
	}
}

func TestGarbageCollector_StageAAndStageB(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()

	root := t.TempDir()
	ls, err := NewLocalStore(root)
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if err := db.Sessions().Create(ctx, &store.Session{
		ID:        "sess_live",
		Title:     "live",
		CreatedAt: now.Add(-48 * time.Hour),
		UpdatedAt: now.Add(-48 * time.Hour),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	raw := makeValidPNG(t, 8, 8)
	saveAtt := func(id string, createdAt time.Time, bindToMsg bool) *store.SessionAttachment {
		blob, err := ls.Save(ctx, "sess_live", id, ".png", bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("save blob %s: %v", id, err)
		}
		att := &store.SessionAttachment{
			ID:         id,
			SessionID:  "sess_live",
			Kind:       store.AttachmentKindImage,
			MIMEType:   "image/png",
			StorageKey: blob.StorageKey,
			SizeBytes:  blob.SizeBytes,
			Width:      8,
			Height:     8,
			SHA256:     blob.SHA256,
			CreatedAt:  createdAt,
		}
		if err := db.Attachments().Create(ctx, att); err != nil {
			t.Fatalf("create att %s: %v", id, err)
		}
		if bindToMsg {
			msg := &store.Message{
				ID:        "msg_" + id,
				SessionID: "sess_live",
				Role:      store.RoleUser,
				Content:   "check image",
				CreatedAt: createdAt,
			}
			if _, err := db.Attachments().CreateMessageWithAttachments(ctx, msg, []string{id}, createdAt); err != nil {
				t.Fatalf("bind att %s: %v", id, err)
			}
		}
		return att
	}

	expiredDraft := saveAtt("att_expired_draft", now.Add(-25*time.Hour), false)
	freshDraft := saveAtt("att_fresh_draft", now.Add(-2*time.Hour), false)
	oldBound := saveAtt("att_old_bound", now.Add(-48*time.Hour), true)

	// Stage B fixtures: old orphan session dir, recent orphan dir within grace, stale .tmp file, fresh .tmp file.
	orphanOldDir := filepath.Join(root, "sess_deleted_old")
	if err := os.MkdirAll(orphanOldDir, 0o750); err != nil {
		t.Fatalf("mkdir orphanOldDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(orphanOldDir, "att_x.png"), raw, 0o640); err != nil {
		t.Fatalf("write orphan file: %v", err)
	}
	oldMod := now.Add(-30 * time.Minute)
	_ = os.Chtimes(orphanOldDir, oldMod, oldMod)

	orphanRecentDir := filepath.Join(root, "sess_deleted_recent")
	if err := os.MkdirAll(orphanRecentDir, 0o750); err != nil {
		t.Fatalf("mkdir orphanRecentDir: %v", err)
	}
	recentMod := now.Add(-2 * time.Minute)
	_ = os.Chtimes(orphanRecentDir, recentMod, recentMod)

	staleTmp := filepath.Join(root, "sess_live", ".tmp-stale")
	if err := os.WriteFile(staleTmp, []byte("partial"), 0o640); err != nil {
		t.Fatalf("write staleTmp: %v", err)
	}
	_ = os.Chtimes(staleTmp, oldMod, oldMod)

	freshTmp := filepath.Join(root, "sess_live", ".tmp-fresh")
	if err := os.WriteFile(freshTmp, []byte("uploading"), 0o640); err != nil {
		t.Fatalf("write freshTmp: %v", err)
	}
	_ = os.Chtimes(freshTmp, recentMod, recentMod)

	gc := NewGarbageCollector(GCConfig{
		DB:             db,
		BlobStore:      ls,
		DraftTTL:       24 * time.Hour,
		OrphanDirGrace: 10 * time.Minute,
		TempFileGrace:  15 * time.Minute,
		Now:            func() time.Time { return now },
	})

	stats, err := gc.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if stats.ExpiredDraftsDeleted != 1 || stats.OrphanDirsRemoved != 1 || stats.TempFilesRemoved != 1 {
		t.Fatalf("unexpected GC stats: %+v", stats)
	}

	// Verify expired draft removed from DB & disk.
	if _, err := db.Attachments().GetByID(ctx, expiredDraft.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired draft still in DB: err=%v", err)
	}
	if _, err := ls.Open(ctx, expiredDraft.StorageKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired draft blob still on disk: err=%v", err)
	}

	// Verify fresh draft and old bound attachment remain intact.
	if _, err := db.Attachments().GetByID(ctx, freshDraft.ID); err != nil {
		t.Fatalf("fresh draft missing: %v", err)
	}
	if rc, err := ls.Open(ctx, freshDraft.StorageKey); err != nil {
		t.Fatalf("fresh draft blob missing: %v", err)
	} else {
		_ = rc.Close()
	}
	if _, err := db.Attachments().GetByID(ctx, oldBound.ID); err != nil {
		t.Fatalf("old bound attachment missing: %v", err)
	}
	if rc, err := ls.Open(ctx, oldBound.StorageKey); err != nil {
		t.Fatalf("old bound blob missing: %v", err)
	} else {
		_ = rc.Close()
	}

	// Verify orphan dir & temp file outcomes.
	if _, err := os.Stat(orphanOldDir); !os.IsNotExist(err) {
		t.Fatalf("old orphan dir should have been removed")
	}
	if _, err := os.Stat(orphanRecentDir); err != nil {
		t.Fatalf("recent orphan dir within grace should remain: %v", err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("stale temp file should have been removed")
	}
	if _, err := os.Stat(freshTmp); err != nil {
		t.Fatalf("fresh temp file should remain: %v", err)
	}
}

// TestL02_LocalStoreRejectsSymlinksOnOpenAndSave verifies L-02:
// LocalStore.Open rejects symlinked files and LocalStore.Save rejects symlinked session directories.
func TestL02_LocalStoreRejectsSymlinksOnOpenAndSave(t *testing.T) {
	ctx := context.Background()
	outerDir := t.TempDir()
	rootDir := filepath.Join(outerDir, "attachments")
	outsideSecret := filepath.Join(outerDir, "outside.log")
	outsideDir := filepath.Join(outerDir, "outside_dir")

	if err := os.WriteFile(outsideSecret, []byte("OUTSIDE_SECRET"), 0o600); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o750); err != nil {
		t.Fatalf("mkdir outside dir: %v", err)
	}

	ls, err := NewLocalStore(rootDir)
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}

	// 1. Symlinked file inside a normal session directory must be rejected by Open.
	sessDir := filepath.Join(rootDir, "sess_sym_file")
	if err := os.MkdirAll(sessDir, 0o750); err != nil {
		t.Fatalf("mkdir sess_sym_file: %v", err)
	}
	symFile := filepath.Join(sessDir, "att_symlink01.log")
	if err := os.Symlink(outsideSecret, symFile); err != nil {
		t.Skipf("os.Symlink unavailable in current environment: %v", err)
	}
	if rc, err := ls.Open(ctx, "sess_sym_file/att_symlink01.log"); !errors.Is(err, ErrInvalidPath) {
		if rc != nil {
			_ = rc.Close()
		}
		t.Fatalf("Open(file symlink) err = %v, want ErrInvalidPath", err)
	}

	// 2. Symlinked session directory must be rejected by Save without writing outside root.
	symSessDir := filepath.Join(rootDir, "sess_sym_dir")
	if err := os.Symlink(outsideDir, symSessDir); err != nil {
		t.Skipf("os.Symlink dir unavailable in current environment: %v", err)
	}
	if _, err := ls.Save(ctx, "sess_sym_dir", "att_escape01", ".log", strings.NewReader("OUTSIDE_WRITE")); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Save(symlinked session dir) err = %v, want ErrInvalidPath", err)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "att_escape01.log")); !os.IsNotExist(err) {
		t.Fatalf("Save through symlinked dir wrote outside root!")
	}
}
