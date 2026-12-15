package attachments

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	defaultGCStartupDelay   = 30 * time.Second
	defaultGCOrphanDirGrace = 10 * time.Minute
	defaultGCTempFileGrace  = 15 * time.Minute
	defaultGCBatchSize      = 200
)

// GCConfig configures the background attachment garbage collector.
type GCConfig struct {
	DB             store.Store
	BlobStore      AttachmentStore
	DraftTTL       time.Duration
	Interval       time.Duration
	StartupDelay   time.Duration
	OrphanDirGrace time.Duration
	TempFileGrace  time.Duration
	BatchSize      int
	Now            func() time.Time
	Logger         *slog.Logger
}

// GCStats summarizes what a single garbage collection pass reclaimed.
type GCStats struct {
	ExpiredDraftsDeleted int
	DraftsSkippedBound   int
	OrphanDirsRemoved    int
	TempFilesRemoved     int
}

// GarbageCollector reclaims expired unbound draft attachments, orphan session directories
// left behind by failed deletes, and stale temporary upload files.
type GarbageCollector struct {
	db             store.Store
	blobs          AttachmentStore
	draftTTL       time.Duration
	interval       time.Duration
	startupDelay   time.Duration
	orphanDirGrace time.Duration
	tempFileGrace  time.Duration
	batchSize      int
	nowFn          func() time.Time
	logger         *slog.Logger
}

// NewGarbageCollector constructs a GarbageCollector with safe defaults.
func NewGarbageCollector(cfg GCConfig) *GarbageCollector {
	draftTTL := cfg.DraftTTL
	if draftTTL <= 0 {
		draftTTL = DefaultDraftTTL
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultGCInterval
	}
	startupDelay := cfg.StartupDelay
	if startupDelay < 0 {
		startupDelay = 0
	} else if startupDelay == 0 {
		startupDelay = defaultGCStartupDelay
	}
	orphanGrace := cfg.OrphanDirGrace
	if orphanGrace <= 0 {
		orphanGrace = defaultGCOrphanDirGrace
	}
	tempGrace := cfg.TempFileGrace
	if tempGrace <= 0 {
		tempGrace = defaultGCTempFileGrace
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = defaultGCBatchSize
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return &GarbageCollector{
		db:             cfg.DB,
		blobs:          cfg.BlobStore,
		draftTTL:       draftTTL,
		interval:       interval,
		startupDelay:   startupDelay,
		orphanDirGrace: orphanGrace,
		tempFileGrace:  tempGrace,
		batchSize:      batchSize,
		nowFn:          nowFn,
		logger:         logger,
	}
}

// Start launches the background GC loop bound to ctx and returns a channel closed upon exit.
func (gc *GarbageCollector) Start(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	if gc == nil || gc.db == nil || gc.blobs == nil {
		close(done)
		return done
	}

	go func() {
		defer close(done)

		if gc.startupDelay > 0 {
			timer := time.NewTimer(gc.startupDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}

		gc.runOnceLogged(ctx)

		ticker := time.NewTicker(gc.interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				gc.runOnceLogged(ctx)
			}
		}
	}()

	return done
}

func (gc *GarbageCollector) runOnceLogged(ctx context.Context) {
	stats, err := gc.RunOnce(ctx)
	if err != nil {
		if ctx.Err() == nil {
			gc.logger.Warn("attachment gc pass completed with error", "err", err)
		}
		return
	}
	if stats.ExpiredDraftsDeleted > 0 || stats.OrphanDirsRemoved > 0 || stats.TempFilesRemoved > 0 {
		gc.logger.Info("attachment gc reclaimed storage",
			"expired_drafts_deleted", stats.ExpiredDraftsDeleted,
			"drafts_skipped_bound", stats.DraftsSkippedBound,
			"orphan_dirs_removed", stats.OrphanDirsRemoved,
			"temp_files_removed", stats.TempFilesRemoved,
		)
	}
}

// RunOnce executes both Stage A (expired unbound drafts) and Stage B (orphan session dirs & stale temp files).
func (gc *GarbageCollector) RunOnce(ctx context.Context) (GCStats, error) {
	var stats GCStats
	if gc == nil || gc.db == nil || gc.blobs == nil {
		return stats, nil
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	now := gc.nowFn().UTC()

	// Stage A: Reclaim expired unbound drafts in bounded batches.
	// Delete from DB conditionally (WHERE id = ? AND message_id IS NULL) first so a concurrent
	// message bind can never lose its backing file.
	draftCutoff := now.Add(-gc.draftTTL)
	for {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		drafts, err := gc.db.Attachments().ListExpiredDrafts(ctx, draftCutoff, gc.batchSize)
		if err != nil {
			return stats, err
		}
		if len(drafts) == 0 {
			break
		}

		progressed := false
		for _, draft := range drafts {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			deleted, delErr := gc.db.Attachments().DeleteDraftByID(ctx, draft.ID)
			if delErr != nil {
				gc.logger.Warn("attachment gc failed to delete expired draft row", "attachment_id", draft.ID, "err", delErr)
				continue
			}
			if !deleted {
				// Draft was concurrently bound to a message or deleted elsewhere.
				stats.DraftsSkippedBound++
				continue
			}
			progressed = true
			stats.ExpiredDraftsDeleted++
			if rmErr := gc.blobs.Delete(ctx, draft.StorageKey); rmErr != nil {
				gc.logger.Warn("attachment gc failed to remove expired draft blob", "attachment_id", draft.ID, "storage_key", draft.StorageKey, "err", rmErr)
			}
		}

		if len(drafts) < gc.batchSize || !progressed {
			break
		}
	}

	// Stage B1: Reconcile orphan session directories whose session no longer exists in SQLite.
	dirCutoff := now.Add(-gc.orphanDirGrace)
	dirs, err := gc.blobs.ListSessionDirs(ctx)
	if err != nil {
		return stats, err
	}
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if !dir.ModTime.Before(dirCutoff) {
			continue
		}
		if err := ValidateIDSegment(dir.SessionID); err != nil {
			continue
		}
		_, getErr := gc.db.Sessions().GetByID(ctx, dir.SessionID)
		if getErr == nil {
			continue
		}
		if !errors.Is(getErr, store.ErrNotFound) {
			gc.logger.Warn("attachment gc failed to verify session existence", "session_id", dir.SessionID, "err", getErr)
			continue
		}
		if rmErr := gc.blobs.DeleteSessionDir(ctx, dir.SessionID); rmErr != nil {
			gc.logger.Warn("attachment gc failed to remove orphan session dir", "session_id", dir.SessionID, "err", rmErr)
			continue
		}
		stats.OrphanDirsRemoved++
	}

	// Stage B2: Remove leftover `.tmp-*` files older than tempFileGrace.
	tempCutoff := now.Add(-gc.tempFileGrace)
	removedTmp, tmpErr := gc.blobs.CleanupStaleTempFiles(ctx, tempCutoff)
	stats.TempFilesRemoved = removedTmp
	if tmpErr != nil {
		return stats, tmpErr
	}

	return stats, nil
}
