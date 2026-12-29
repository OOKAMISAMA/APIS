package usage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// ErrShutdownIncomplete is returned by AsyncRecorder.Shutdown when the caller's
// context expires before background writer/GC goroutines confirm full exit.
// Callers participating in H-03 ordered shutdown MUST treat this error as a
// signal that a database write may still be in flight and skip closing SQLite.
var ErrShutdownIncomplete = errors.New("token usage recorder shutdown incomplete")

const (
	DefaultQueueCapacity  = 1024
	DefaultMaxBatchSize   = 32
	DefaultFlushInterval  = 500 * time.Millisecond
	DefaultWriteTimeout   = 5 * time.Second
	DefaultRetentionDays  = 90
	DefaultGCInitialDelay = 10 * time.Minute
	DefaultGCInterval     = 24 * time.Hour
	DefaultGCBatchLimit   = 1000

	dropWarnMinInterval = 30 * time.Second
)

// RecorderConfig configures AsyncRecorder batching, write timeouts, and
// periodic retention GC.
//
// Note: RetentionDays <= 0 disables retention GC (matching
// APIS_TOKEN_USAGE_RETENTION_DAYS=0). Use DefaultRecorderConfig() to start with
// production defaults including RetentionDays = 90.
type RecorderConfig struct {
	QueueCapacity  int
	MaxBatchSize   int
	FlushInterval  time.Duration
	WriteTimeout   time.Duration
	RetentionDays  int
	GCInitialDelay time.Duration
	GCInterval     time.Duration
	GCBatchLimit   int
	Logger         *slog.Logger
	Now            func() time.Time
}

// DefaultRecorderConfig returns production-safe defaults for AsyncRecorder.
func DefaultRecorderConfig() RecorderConfig {
	return RecorderConfig{
		QueueCapacity:  DefaultQueueCapacity,
		MaxBatchSize:   DefaultMaxBatchSize,
		FlushInterval:  DefaultFlushInterval,
		WriteTimeout:   DefaultWriteTimeout,
		RetentionDays:  DefaultRetentionDays,
		GCInitialDelay: DefaultGCInitialDelay,
		GCInterval:     DefaultGCInterval,
		GCBatchLimit:   DefaultGCBatchLimit,
	}
}

// HealthSnapshot exposes lock-free observability metrics for AsyncRecorder.
type HealthSnapshot struct {
	DroppedEvents     int64
	WriteErrors       int64
	WriteFailedEvents int64
	RetentionDays     int
}

// AsyncRecorder buffers LLMUsageEvents in a bounded channel and flushes them in
// short transactions on a single background writer goroutine tailored for SQLite
// WAL single-writer semantics, alongside an optional periodic retention GC loop.
type AsyncRecorder struct {
	repo           store.TokenUsageRepository
	queueCapacity  int
	maxBatchSize   int
	flushInterval  time.Duration
	writeTimeout   time.Duration
	retentionDays  int
	gcInitialDelay time.Duration
	gcInterval     time.Duration
	gcBatchLimit   int
	logger         *slog.Logger
	now            func() time.Time

	mu          sync.RWMutex
	closed      bool
	queue       chan *store.LLMUsageEvent
	done        chan struct{}
	gcCancel    context.CancelFunc
	writeCancel context.CancelFunc

	droppedEvents     atomic.Int64
	writeErrors       atomic.Int64
	writeFailedEvents atomic.Int64
	lastDropWarnNS    atomic.Int64
}

var _ EventSink = (*AsyncRecorder)(nil)

// NewAsyncRecorder constructs and immediately starts an AsyncRecorder backed by repo.
func NewAsyncRecorder(repo store.TokenUsageRepository, cfg RecorderConfig) *AsyncRecorder {
	if cfg.QueueCapacity <= 0 {
		cfg.QueueCapacity = DefaultQueueCapacity
	}
	if cfg.MaxBatchSize <= 0 {
		cfg.MaxBatchSize = DefaultMaxBatchSize
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = DefaultFlushInterval
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = DefaultWriteTimeout
	}
	if cfg.RetentionDays < 0 {
		cfg.RetentionDays = 0
	}
	if cfg.GCInitialDelay <= 0 {
		cfg.GCInitialDelay = DefaultGCInitialDelay
	}
	if cfg.GCInterval <= 0 {
		cfg.GCInterval = DefaultGCInterval
	}
	if cfg.GCBatchLimit <= 0 {
		cfg.GCBatchLimit = DefaultGCBatchLimit
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}

	r := &AsyncRecorder{
		repo:           repo,
		queueCapacity:  cfg.QueueCapacity,
		maxBatchSize:   cfg.MaxBatchSize,
		flushInterval:  cfg.FlushInterval,
		writeTimeout:   cfg.WriteTimeout,
		retentionDays:  cfg.RetentionDays,
		gcInitialDelay: cfg.GCInitialDelay,
		gcInterval:     cfg.GCInterval,
		gcBatchLimit:   cfg.GCBatchLimit,
		logger:         cfg.Logger,
		now:            cfg.Now,
	}

	if repo == nil {
		done := make(chan struct{})
		close(done)
		r.done = done
		r.closed = true
		return r
	}

	r.queue = make(chan *store.LLMUsageEvent, r.queueCapacity)
	r.done = make(chan struct{})

	writeCtx, writeCancel := context.WithCancel(context.Background())
	gcCtx, gcCancel := context.WithCancel(context.Background())
	r.writeCancel = writeCancel
	r.gcCancel = gcCancel

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.runWriter(writeCtx)
	}()

	if r.retentionDays > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.runGC(gcCtx)
		}()
	}

	go func() {
		wg.Wait()
		close(r.done)
	}()

	return r
}

// Enqueue submits event to the bounded buffer without blocking.
// When the recorder is closed or the queue is full, the event is dropped
// immediately, DroppedEvents is incremented, and a rate-limited warning is logged.
func (r *AsyncRecorder) Enqueue(event *store.LLMUsageEvent) {
	if r == nil || event == nil {
		return
	}

	r.mu.RLock()
	if r.closed || r.queue == nil {
		r.mu.RUnlock()
		r.droppedEvents.Add(1)
		return
	}
	select {
	case r.queue <- event:
		r.mu.RUnlock()
		return
	default:
		r.mu.RUnlock()
		r.recordQueueFullDrop()
	}
}

func (r *AsyncRecorder) recordQueueFullDrop() {
	dropped := r.droppedEvents.Add(1)
	nowNS := r.now().UnixNano()
	prevNS := r.lastDropWarnNS.Load()
	if prevNS == 0 || nowNS-prevNS >= int64(dropWarnMinInterval) {
		if r.lastDropWarnNS.CompareAndSwap(prevNS, nowNS) {
			r.logger.Warn("token usage recorder queue full; dropping event",
				"dropped_events", dropped,
				"queue_capacity", r.queueCapacity,
			)
		}
	}
}

// Health returns a lock-free snapshot of recorder drop/error counters and retention configuration.
func (r *AsyncRecorder) Health() HealthSnapshot {
	if r == nil {
		return HealthSnapshot{}
	}
	return HealthSnapshot{
		DroppedEvents:     r.droppedEvents.Load(),
		WriteErrors:       r.writeErrors.Load(),
		WriteFailedEvents: r.writeFailedEvents.Load(),
		RetentionDays:     r.retentionDays,
	}
}

// Shutdown stops accepting new events, signals retention GC to exit, closes the
// queue so the background writer drains and flushes all remaining buffered events,
// and waits until background goroutines exit or ctx expires.
//
// Shutdown is idempotent and safe to call multiple times. If ctx expires before
// background workers exit, Shutdown returns an error wrapping ErrShutdownIncomplete.
func (r *AsyncRecorder) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.Lock()
	if !r.closed {
		r.closed = true
		if r.gcCancel != nil {
			r.gcCancel()
		}
		if r.queue != nil {
			close(r.queue)
		}
	}
	done := r.done
	writeCancel := r.writeCancel
	r.mu.Unlock()

	if done == nil {
		if writeCancel != nil {
			writeCancel()
		}
		return nil
	}

	// Fast path when workers have already exited.
	select {
	case <-done:
		if writeCancel != nil {
			writeCancel()
		}
		return nil
	default:
	}

	select {
	case <-done:
		if writeCancel != nil {
			writeCancel()
		}
		return nil
	case <-ctx.Done():
		if writeCancel != nil {
			writeCancel()
		}
		return fmt.Errorf("%w: %v", ErrShutdownIncomplete, ctx.Err())
	}
}

func (r *AsyncRecorder) runWriter(writeCtx context.Context) {
	batch := make([]*store.LLMUsageEvent, 0, r.maxBatchSize)
	timer := time.NewTimer(r.flushInterval)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()
	timerRunning := false

	startTimer := func() {
		if !timerRunning {
			timer.Reset(r.flushInterval)
			timerRunning = true
		}
	}
	stopTimer := func() {
		if timerRunning {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timerRunning = false
		}
	}

	flush := func() {
		if len(batch) == 0 {
			stopTimer()
			return
		}
		toWrite := make([]*store.LLMUsageEvent, len(batch))
		copy(toWrite, batch)
		batch = batch[:0]
		stopTimer()
		r.writeBatch(writeCtx, toWrite)
	}

	for {
		if len(batch) == 0 {
			ev, ok := <-r.queue
			if !ok {
				return
			}
			if ev == nil {
				continue
			}
			batch = append(batch, ev)
			if len(batch) >= r.maxBatchSize {
				flush()
			} else {
				startTimer()
			}
			continue
		}

		select {
		case ev, ok := <-r.queue:
			if !ok {
				flush()
				return
			}
			if ev == nil {
				continue
			}
			batch = append(batch, ev)
			if len(batch) >= r.maxBatchSize {
				flush()
			}
		case <-timer.C:
			timerRunning = false
			flush()
		}
	}
}

func (r *AsyncRecorder) writeBatch(parentCtx context.Context, batch []*store.LLMUsageEvent) {
	if len(batch) == 0 {
		return
	}

	// L-04: Pre-validate each event before batch persistence so a single malformed
	// poison event is isolated and dropped without losing healthy peers in the batch.
	cleanBatch := make([]*store.LLMUsageEvent, 0, len(batch))
	for i, ev := range batch {
		if err := store.ValidateTokenUsageEvent(ev); err != nil {
			r.writeErrors.Add(1)
			r.writeFailedEvents.Add(1)
			r.logger.Warn("token usage poison event dropped before batch write",
				"batch_index", i,
				"err", err,
			)
			continue
		}
		cleanBatch = append(cleanBatch, ev)
	}
	if len(cleanBatch) == 0 {
		return
	}

	batchCtx, cancel := context.WithTimeout(parentCtx, r.writeTimeout)
	defer cancel()

	if err := r.repo.RecordBatch(batchCtx, cleanBatch); err != nil {
		r.writeErrors.Add(1)
		r.writeFailedEvents.Add(int64(len(cleanBatch)))
		r.logger.Error("token usage batch write failed",
			"batch_size", len(cleanBatch),
			"err", err,
		)
	}
}

func (r *AsyncRecorder) runGC(ctx context.Context) {
	initialTimer := time.NewTimer(r.gcInitialDelay)
	defer initialTimer.Stop()

	select {
	case <-ctx.Done():
		return
	case <-initialTimer.C:
	}

	r.runGCOnePass(ctx)

	ticker := time.NewTicker(r.gcInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.runGCOnePass(ctx)
		}
	}
}

func (r *AsyncRecorder) runGCOnePass(ctx context.Context) {
	cutoff := r.now().UTC().AddDate(0, 0, -r.retentionDays)
	var totalPurged int64

	for {
		if ctx.Err() != nil {
			return
		}
		batchCtx, cancel := context.WithTimeout(ctx, r.writeTimeout)
		deleted, err := r.repo.PurgeEventsBefore(batchCtx, cutoff, r.gcBatchLimit)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.logger.Error("token usage retention gc purge failed",
				"cutoff", cutoff.Format(time.RFC3339),
				"err", err,
			)
			return
		}
		totalPurged += deleted
		if deleted < int64(r.gcBatchLimit) {
			break
		}
	}

	if totalPurged > 0 {
		r.logger.Info("token usage retention gc purged expired events",
			"deleted_rows", totalPurged,
			"retention_days", r.retentionDays,
			"cutoff", cutoff.Format(time.RFC3339),
		)
	}
}
