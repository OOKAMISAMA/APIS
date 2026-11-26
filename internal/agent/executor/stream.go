package executor

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

const streamReadScratchSize = 4096

type emittedChunk struct {
	stream protocol.StreamType
	chunk  string
}

// streamCollector aggregates stdout and stderr streams for a single task,
// enforces the combined maxOutputBytes hard cap, splits chunks on UTF-8 rune
// boundaries, and flushes every flushInterval (100ms) or flushBytes (4KB) via
// a single ordered emitter goroutine.
type streamCollector struct {
	taskID        string
	maxBytes      int
	flushBytes    int
	flushInterval time.Duration
	reportTimeout time.Duration
	maxPending    int
	reporter      Reporter
	runCtx        context.Context
	cancelRun     context.CancelFunc
	logger        *slog.Logger

	// truncatedAtomic provides a lock-free fast path so pipe readers discard
	// excess output with O(1) memory and zero heap allocations once the hard
	// output cap is reached.
	truncatedAtomic atomic.Bool

	// inputStopped unblocks Pump goroutines waiting on backpressure during
	// post-kill cleanup without interfering with normal EOF draining.
	inputStopped atomic.Bool

	mu        sync.Mutex
	stdoutBuf []byte
	stderrBuf []byte
	remaining int
	truncated bool
	closed    bool

	notifyCh    chan struct{}
	drainCh     chan struct{}
	inputStopCh chan struct{}
	stopCh      chan struct{}
	shutdownCh  <-chan struct{}
	flusherDone chan struct{}
	abortOnce   sync.Once
	closeOnce   sync.Once
}

func newStreamCollector(
	emitCtx context.Context,
	taskID string,
	maxBytes int,
	flushBytes int,
	flushInterval time.Duration,
	reportTimeout time.Duration,
	reporter Reporter,
	logger *slog.Logger,
	shutdownCh <-chan struct{},
) *streamCollector {
	if maxBytes <= 0 {
		maxBytes = MaxOutputBytesCap
	}
	if flushBytes <= 0 {
		flushBytes = DefaultStreamFlushBytes
	}
	if flushInterval <= 0 {
		flushInterval = DefaultStreamFlushInterval
	}
	if reportTimeout <= 0 {
		reportTimeout = DefaultReportTimeout
	}
	maxPending := flushBytes * 8
	if maxPending < 32*1024 {
		maxPending = 32 * 1024
	}
	if maxPending < flushBytes+utf8.UTFMax {
		maxPending = flushBytes + utf8.UTFMax
	}

	if emitCtx == nil {
		emitCtx = context.Background()
	}
	// Detach stream emission cancellation from parent ctx cancellation so final
	// buffered chunks can still be flushed on per-task ctx cancel, while still
	// bounding every call and final drain via reportTimeout and Abort().
	runCtx, cancelRun := context.WithCancel(context.WithoutCancel(emitCtx))

	c := &streamCollector{
		taskID:        taskID,
		maxBytes:      maxBytes,
		flushBytes:    flushBytes,
		flushInterval: flushInterval,
		reportTimeout: reportTimeout,
		maxPending:    maxPending,
		reporter:      reporter,
		runCtx:        runCtx,
		cancelRun:     cancelRun,
		logger:        logger,
		remaining:     maxBytes,
		notifyCh:      make(chan struct{}, 1),
		drainCh:       make(chan struct{}),
		inputStopCh:   make(chan struct{}),
		stopCh:        make(chan struct{}),
		shutdownCh:    shutdownCh,
		flusherDone:   make(chan struct{}),
	}

	go c.flushLoop()
	return c
}

// Pump drains r until EOF/error using a fixed 4 KiB stack buffer. Once the
// hard output cap is reached, all remaining bytes are immediately discarded in
// O(1) memory so the subprocess never blocks on a full pipe buffer or hits SIGPIPE.
func (c *streamCollector) Pump(stream protocol.StreamType, r io.Reader) {
	var scratch [streamReadScratchSize]byte
	for {
		if c.inputStopped.Load() {
			return
		}
		n, err := r.Read(scratch[:])
		if n > 0 {
			if !c.truncatedAtomic.Load() && !c.inputStopped.Load() {
				c.write(stream, scratch[:n])
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *streamCollector) write(stream protocol.StreamType, data []byte) {
	if len(data) == 0 || c.truncatedAtomic.Load() || c.inputStopped.Load() {
		return
	}

	for len(data) > 0 {
		c.mu.Lock()
		if c.closed || c.truncated || c.inputStopped.Load() {
			c.mu.Unlock()
			return
		}

		// If the hard output budget is already exhausted, mark truncated
		// immediately without waiting on backpressure.
		if c.remaining == 0 {
			c.truncated = true
			c.truncatedAtomic.Store(true)
			c.mu.Unlock()
			c.signalFlush()
			return
		}

		// Apply gentle backpressure if the flusher is lagging behind a bursty
		// producer so live heap usage stays bounded even during the first 1 MiB.
		buf := c.bufPtrLocked(stream)
		if len(*buf) >= c.maxPending {
			waitDrain := c.drainCh
			c.mu.Unlock()
			c.signalFlush()
			select {
			case <-waitDrain:
			case <-c.inputStopCh:
				return
			case <-c.stopCh:
				return
			}
			continue
		}

		accept := len(data)
		if accept > c.remaining {
			accept = c.remaining
		}
		if accept > 0 {
			*buf = append(*buf, data[:accept]...)
			c.remaining -= accept
		}

		justTruncated := false
		if accept < len(data) {
			c.truncated = true
			c.truncatedAtomic.Store(true)
			justTruncated = true
		}

		shouldFlush := justTruncated || len(*buf) >= c.flushBytes
		c.mu.Unlock()

		if shouldFlush {
			c.signalFlush()
		}
		return
	}
}

// Abort immediately unblocks any Pump waiting on backpressure and cancels any
// stalled in-flight SendExecStream call. Used when post-kill pipe draining
// exceeds PostKillPipeDrainTimeout so Execute can never deadlock on a stalled
// reporter or escaped descendant.
func (c *streamCollector) Abort() {
	c.abortOnce.Do(func() {
		c.inputStopped.Store(true)
		close(c.inputStopCh)
		c.cancelRun()
	})
}

// CloseAndFlush signals EOF, flushes all remaining buffered chunks in strict
// sequence order (bounded by reportTimeout, or shortened during Shutdown so a
// stalled reporter cannot hang Shutdown), and waits until the emitter goroutine
// has completely exited.
func (c *streamCollector) CloseAndFlush() {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		close(c.stopCh)
	})

	alreadyShutdown := false
	if c.shutdownCh != nil {
		select {
		case <-c.shutdownCh:
			alreadyShutdown = true
		default:
		}
	}

	waitLimit := c.reportTimeout
	if alreadyShutdown && waitLimit > defaultShutdownReportTimeout {
		waitLimit = defaultShutdownReportTimeout
	}

	timer := time.NewTimer(waitLimit)
	defer timer.Stop()

	if alreadyShutdown || c.shutdownCh == nil {
		select {
		case <-c.flusherDone:
			c.cancelRun()
		case <-timer.C:
			c.cancelRun()
			<-c.flusherDone
		}
		return
	}

	select {
	case <-c.flusherDone:
		c.cancelRun()
	case <-c.shutdownCh:
		c.cancelRun()
		<-c.flusherDone
	case <-timer.C:
		c.cancelRun()
		<-c.flusherDone
	}
}

// Truncated reports whether output exceeded maxBytes and was truncated.
func (c *streamCollector) Truncated() bool {
	return c.truncatedAtomic.Load()
}

func (c *streamCollector) bufPtrLocked(stream protocol.StreamType) *[]byte {
	if stream == protocol.StreamStderr {
		return &c.stderrBuf
	}
	return &c.stdoutBuf
}

func (c *streamCollector) signalFlush() {
	select {
	case c.notifyCh <- struct{}{}:
	default:
	}
}

func (c *streamCollector) broadcastDrainedLocked() {
	close(c.drainCh)
	c.drainCh = make(chan struct{})
}

func (c *streamCollector) flushLoop() {
	defer close(c.flusherDone)

	ticker := time.NewTicker(c.flushInterval)
	defer ticker.Stop()

	var seq int64
	emitBatch := func(chunks []emittedChunk) {
		for _, ch := range chunks {
			if c.runCtx.Err() != nil {
				return
			}
			if ch.chunk == "" {
				continue
			}
			seq++
			if c.reporter == nil {
				continue
			}
			payload := protocol.ExecStreamPayload{
				TaskID: c.taskID,
				Seq:    seq,
				Stream: ch.stream,
				Chunk:  ch.chunk,
			}
			callCtx, cancel := context.WithTimeout(c.runCtx, c.reportTimeout)
			err := c.reporter.SendExecStream(callCtx, payload)
			cancel()
			if err != nil {
				c.logger.Warn("failed to send EXEC_STREAM chunk",
					"task_id", c.taskID,
					"seq", seq,
					"stream", ch.stream,
					"err", err,
				)
			}
		}
	}

	for {
		select {
		case <-ticker.C:
			chunks := c.extractChunks(true, false)
			emitBatch(chunks)
		case <-c.notifyCh:
			chunks := c.extractChunks(false, false)
			emitBatch(chunks)
		case <-c.stopCh:
			if c.runCtx.Err() == nil {
				chunks := c.extractChunks(true, true)
				emitBatch(chunks)
			}
			return
		}
	}
}

// extractChunks pops UTF-8-safe chunks from stdoutBuf and stderrBuf under lock.
//   - If flushSmall is false (threshold-triggered), only buffers at/above
//     flushBytes (or when truncated) are drained.
//   - If flushSmall is true (100ms ticker or final EOF), partial buffers below
//     flushBytes are also flushed while preserving any trailing incomplete
//     UTF-8 prefix unless finalEOF or truncated is set.
func (c *streamCollector) extractChunks(flushSmall bool, finalEOF bool) []emittedChunk {
	c.mu.Lock()
	defer c.mu.Unlock()

	var out []emittedChunk
	out = c.drainStreamLocked(protocol.StreamStdout, &c.stdoutBuf, flushSmall, finalEOF, out)
	out = c.drainStreamLocked(protocol.StreamStderr, &c.stderrBuf, flushSmall, finalEOF, out)

	if len(out) > 0 || c.truncated {
		c.broadcastDrainedLocked()
	}
	return out
}

func (c *streamCollector) drainStreamLocked(
	stream protocol.StreamType,
	bufPtr *[]byte,
	flushSmall bool,
	finalEOF bool,
	dst []emittedChunk,
) []emittedChunk {
	buf := *bufPtr
	if len(buf) == 0 {
		return dst
	}

	if c.truncated {
		// Hard cap reached: emit all complete UTF-8 runes in chunks of <= flushBytes
		// and discard any incomplete trailing multi-byte UTF-8 prefix so we never
		// emit broken UTF-8 at the truncation boundary.
		safeLen := splitUTF8Safe(buf)
		safe := buf[:safeLen]
		for len(safe) > 0 {
			n := chunkCutPoint(safe, c.flushBytes)
			dst = append(dst, emittedChunk{stream: stream, chunk: string(safe[:n])})
			safe = safe[n:]
		}
		*bufPtr = nil
		return dst
	}

	// Emit full flushBytes-sized UTF-8-safe chunks first.
	for len(buf) >= c.flushBytes {
		n := splitUTF8Safe(buf[:c.flushBytes])
		if n == 0 {
			// flushBytes is smaller than a single UTF-8 rune (< 4 bytes).
			if !utf8.FullRune(buf) {
				break
			}
			_, size := utf8.DecodeRune(buf)
			n = size
		}
		dst = append(dst, emittedChunk{stream: stream, chunk: string(buf[:n])})
		buf = buf[n:]
	}

	if len(buf) > 0 && flushSmall {
		if finalEOF {
			// Stream reached EOF normally; flush any remaining bytes.
			dst = append(dst, emittedChunk{stream: stream, chunk: string(buf)})
			buf = nil
		} else {
			// Timer flush: keep any trailing incomplete multi-byte UTF-8 prefix
			// (1..3 bytes) for the next read so multi-byte characters split across
			// reads/timers are never broken.
			n := splitUTF8Safe(buf)
			if n > 0 {
				dst = append(dst, emittedChunk{stream: stream, chunk: string(buf[:n])})
				buf = buf[n:]
			}
		}
	}

	if len(buf) == 0 {
		*bufPtr = nil
	} else {
		// Compact remaining tail (at most flushBytes-1 or 3 bytes) to avoid
		// retaining large backing arrays on the heap.
		rem := make([]byte, len(buf))
		copy(rem, buf)
		*bufPtr = rem
	}
	return dst
}

// chunkCutPoint picks a UTF-8-safe cut point <= maxChunk for a slice whose end
// is already known to be UTF-8-safe.
func chunkCutPoint(b []byte, maxChunk int) int {
	if len(b) <= maxChunk {
		return len(b)
	}
	n := splitUTF8Safe(b[:maxChunk])
	if n > 0 {
		return n
	}
	_, size := utf8.DecodeRune(b)
	if size <= 0 || size > len(b) {
		return len(b)
	}
	return size
}

// splitUTF8Safe returns the largest prefix length n <= len(b) that does not
// end in the middle of a valid incomplete multi-byte UTF-8 sequence.
// Invalid/corrupt bytes do not stall splitting because utf8.FullRune returns
// true for invalid leading bytes and sequences >= 4 bytes.
func splitUTF8Safe(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	start := len(b) - 1
	limit := len(b) - utf8.UTFMax
	if limit < 0 {
		limit = 0
	}
	for start > limit && !utf8.RuneStart(b[start]) {
		start--
	}
	if !utf8.FullRune(b[start:]) {
		return start
	}
	return len(b)
}
