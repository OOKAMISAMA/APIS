package usage

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	DefaultToolQueueCapacity  = 2048
	DefaultToolMaxBatchSize   = 64
	DefaultToolFlushInterval   = 500 * time.Millisecond
	DefaultToolWriteTimeout    = 5 * time.Second
	DefaultToolShutdownTimeout = 15 * time.Second
	DefaultToolRetentionDays   = 30
	DefaultToolGCInitialDelay = 10 * time.Minute
	DefaultToolGCInterval     = 24 * time.Hour
	DefaultToolGCBatchLimit   = 1000
)

// ToolUsageSink receives ToolUsageEvent entries for asynchronous persistence.
// Implementations MUST be non-blocking so telemetry recording never stalls
// conversations, shell command dispatches, or MCP responses.
type ToolUsageSink interface {
	Record(ev store.ToolUsageEvent)
}

// ToolRecorderConfig configures ToolUsageRecorder batching, write timeouts,
// and periodic retention GC.
//
// Note: RetentionDays <= 0 disables retention GC. Use DefaultToolRecorderConfig()
// to start with production defaults (QueueCapacity=2048, MaxBatchSize=64,
// FlushInterval=500ms, RetentionDays=30).
type ToolRecorderConfig struct {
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

// DefaultToolRecorderConfig returns production-safe defaults for ToolUsageRecorder.
func DefaultToolRecorderConfig() ToolRecorderConfig {
	return ToolRecorderConfig{
		QueueCapacity:  DefaultToolQueueCapacity,
		MaxBatchSize:   DefaultToolMaxBatchSize,
		FlushInterval:  DefaultToolFlushInterval,
		WriteTimeout:   DefaultToolWriteTimeout,
		RetentionDays:  DefaultToolRetentionDays,
		GCInitialDelay: DefaultToolGCInitialDelay,
		GCInterval:     DefaultToolGCInterval,
		GCBatchLimit:   DefaultToolGCBatchLimit,
	}
}

// ToolUsageRecorder buffers store.ToolUsageEvent entries in a bounded channel
// and flushes them in short SQLite WAL transactions on a single background
// writer goroutine, alongside an optional periodic retention GC loop and
// H-03 ordered graceful shutdown drain.
type ToolUsageRecorder struct {
	repo           store.ToolUsageRepository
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

	mu           sync.RWMutex
	closed       bool
	shutdownOnce sync.Once
	queue        chan store.ToolUsageEvent
	done         chan struct{}
	gcCancel     context.CancelFunc
	writeCancel  context.CancelFunc

	droppedEvents     atomic.Int64
	writeErrors       atomic.Int64
	writeFailedEvents atomic.Int64
	lastDropWarnNS    atomic.Int64
}

var _ ToolUsageSink = (*ToolUsageRecorder)(nil)

// NewToolUsageRecorder constructs and immediately starts a ToolUsageRecorder backed by repo.
func NewToolUsageRecorder(repo store.ToolUsageRepository, cfg ToolRecorderConfig) *ToolUsageRecorder {
	if cfg.QueueCapacity <= 0 {
		cfg.QueueCapacity = DefaultToolQueueCapacity
	}
	if cfg.MaxBatchSize <= 0 {
		cfg.MaxBatchSize = DefaultToolMaxBatchSize
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = DefaultToolFlushInterval
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = DefaultToolWriteTimeout
	}
	if cfg.RetentionDays < 0 {
		cfg.RetentionDays = 0
	}
	if cfg.GCInitialDelay <= 0 {
		cfg.GCInitialDelay = DefaultToolGCInitialDelay
	}
	if cfg.GCInterval <= 0 {
		cfg.GCInterval = DefaultToolGCInterval
	}
	if cfg.GCBatchLimit <= 0 {
		cfg.GCBatchLimit = DefaultToolGCBatchLimit
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}

	r := &ToolUsageRecorder{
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

	r.queue = make(chan store.ToolUsageEvent, r.queueCapacity)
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

// Record submits ev to the bounded buffer without blocking.
// If OccurredAt <= 0, it is filled with now().UTC().UnixMilli().
// If DayUTC is empty, it is derived from OccurredAt in UTC (YYYY-MM-DD).
// When the recorder is nil, closed, or the queue is full, the event is dropped
// immediately without blocking and DroppedCount() is atomically incremented.
func (r *ToolUsageRecorder) Record(ev store.ToolUsageEvent) {
	if r == nil {
		return
	}

	if ev.OccurredAt <= 0 {
		ev.OccurredAt = r.now().UTC().UnixMilli()
	}
	if strings.TrimSpace(ev.DayUTC) == "" {
		ev.DayUTC = time.UnixMilli(ev.OccurredAt).UTC().Format("2006-01-02")
	}

	r.mu.RLock()
	if r.closed || r.queue == nil {
		r.mu.RUnlock()
		r.droppedEvents.Add(1)
		return
	}
	select {
	case r.queue <- ev:
		r.mu.RUnlock()
		return
	default:
		r.mu.RUnlock()
		r.recordQueueFullDrop()
	}
}

func (r *ToolUsageRecorder) recordQueueFullDrop() {
	dropped := r.droppedEvents.Add(1)
	nowNS := r.now().UnixNano()
	prevNS := r.lastDropWarnNS.Load()
	if prevNS == 0 || nowNS-prevNS >= int64(dropWarnMinInterval) {
		if r.lastDropWarnNS.CompareAndSwap(prevNS, nowNS) {
			r.logger.Warn("tool usage recorder queue full; dropping event",
				"dropped_events", dropped,
				"queue_capacity", r.queueCapacity,
			)
		}
	}
}

// DroppedCount returns the total number of tool usage events dropped due to a
// full queue or post-shutdown submission.
func (r *ToolUsageRecorder) DroppedCount() int64 {
	if r == nil {
		return 0
	}
	return r.droppedEvents.Load()
}

// Health returns a lock-free snapshot of recorder drop/error counters and retention configuration.
func (r *ToolUsageRecorder) Health() HealthSnapshot {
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
func (r *ToolUsageRecorder) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	r.shutdownOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		if r.gcCancel != nil {
			r.gcCancel()
		}
		if r.queue != nil {
			close(r.queue)
		}
		r.mu.Unlock()
	})

	done := r.done
	writeCancel := r.writeCancel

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
		return fmt.Errorf("%w: tool usage recorder: %v", ErrShutdownIncomplete, ctx.Err())
	}
}

func (r *ToolUsageRecorder) runWriter(writeCtx context.Context) {
	batch := make([]store.ToolUsageEvent, 0, r.maxBatchSize)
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
		toWrite := make([]store.ToolUsageEvent, len(batch))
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

func (r *ToolUsageRecorder) writeBatch(parentCtx context.Context, batch []store.ToolUsageEvent) {
	if len(batch) == 0 {
		return
	}

	batchCtx, cancel := context.WithTimeout(parentCtx, r.writeTimeout)
	defer cancel()

	if err := r.repo.RecordToolUsageBatch(batchCtx, batch); err != nil {
		r.writeErrors.Add(1)
		r.writeFailedEvents.Add(int64(len(batch)))
		r.logger.Error("tool usage batch write failed",
			"batch_size", len(batch),
			"err", err,
		)
	}
}

func (r *ToolUsageRecorder) runGC(ctx context.Context) {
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

func (r *ToolUsageRecorder) runGCOnePass(ctx context.Context) {
	cutoff := r.now().UTC().AddDate(0, 0, -r.retentionDays)
	cutoffUnixMs := cutoff.UnixMilli()
	var totalPurged int64

	for {
		if ctx.Err() != nil {
			return
		}
		batchCtx, cancel := context.WithTimeout(ctx, r.writeTimeout)
		deleted, err := r.repo.PruneToolUsageEvents(batchCtx, cutoffUnixMs, r.gcBatchLimit)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.logger.Error("tool usage retention gc purge failed",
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
		r.logger.Info("tool usage retention gc purged expired events",
			"deleted_rows", totalPurged,
			"retention_days", r.retentionDays,
			"cutoff", cutoff.Format(time.RFC3339),
		)
	}
}
