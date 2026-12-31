package notify

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	defaultPersistTimeout     = 5 * time.Second
	defaultShutdownAbortGrace = 2 * time.Second
	// Must exceed SQLite PRAGMA busy_timeout (5000ms) because SQLite's C busy
	// handler sleeps up to busy_timeout before returning to honor sqlite3_interrupt.
	defaultShutdownForceWait = 6 * time.Second
)

// ErrShutdownIncomplete is returned by Shutdown when background worker
// goroutines could not be confirmed exited even after force-canceling both
// worker and persistence contexts (for example, a custom store that ignores
// context cancellation). Callers MUST NOT close the backing SQLite store when
// Shutdown returns ErrShutdownIncomplete.
var ErrShutdownIncomplete = errors.New("notify: shutdown incomplete; background worker still active")

// DispatcherConfig configures an asynchronous notification Dispatcher.
type DispatcherConfig struct {
	Store                store.Store
	Encryptor            *store.Encryptor
	Sender               *Sender
	QueueCapacity        int
	RetryDelays          []time.Duration
	DeliveryRetention    time.Duration
	DeliveryMaxRows      int
	DeliveryGCInterval   time.Duration
	BaseURLResolver      func(ctx context.Context) string
	OfflineGraceResolver func(ctx context.Context) time.Duration
	IsNodeOnline         func(nodeID string) bool
	Now                  func() time.Time
	Logger               *slog.Logger
}

type debounceKey struct {
	channelID string
	nodeID    string
	newStatus string
}

// Dispatcher consumes notification events asynchronously from a bounded in-memory
// queue, renders channel templates, enforces node status alert debouncing, retries
// transient delivery failures with exponential backoff, and persists sanitized audit logs.
type Dispatcher struct {
	store              store.Store
	encryptor          *store.Encryptor
	sender             *Sender
	queue              chan Event
	retryDelays        []time.Duration
	deliveryRetention  time.Duration
	deliveryMaxRows    int
	deliveryGCInterval   time.Duration
	baseURLResolver      func(ctx context.Context) string
	offlineGraceResolver func(ctx context.Context) time.Duration
	isNodeOnline         func(nodeID string) bool
	nowFn                func() time.Time
	logger               *slog.Logger

	stateMu        sync.Mutex
	started        bool
	stopped        bool
	queueClosed    bool
	workerCtx      context.Context
	cancelFn       context.CancelFunc
	graceStopAfter func() bool
	workerDone     chan struct{}
	persistCtx     context.Context
	persistCancel  context.CancelFunc
	wg             sync.WaitGroup

	shutdownAbortGrace time.Duration
	shutdownForceWait  time.Duration

	offlineGrace *offlineGraceDebouncer

	debounceMu  sync.Mutex
	debounceMap map[debounceKey]time.Time
}

// NewDispatcher constructs a Dispatcher. Call Start(ctx) to launch the background worker.
func NewDispatcher(cfg DispatcherConfig) (*Dispatcher, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("new notify dispatcher: nil store: %w", store.ErrInvalidInput)
	}
	if cfg.Encryptor == nil {
		return nil, fmt.Errorf("new notify dispatcher: %w", ErrMissingEncryptor)
	}

	sender := cfg.Sender
	if sender == nil {
		sender = NewSender()
	}
	queueCap := cfg.QueueCapacity
	if queueCap <= 0 {
		queueCap = DefaultQueueCapacity
	}
	retryDelays := cfg.RetryDelays
	if retryDelays == nil {
		retryDelays = append([]time.Duration(nil), DefaultRetryDelays...)
	}
	retention := cfg.DeliveryRetention
	if retention <= 0 {
		retention = DefaultDeliveryRetention
	}
	maxRows := cfg.DeliveryMaxRows
	if maxRows <= 0 {
		maxRows = DefaultDeliveryMaxRows
	}
	gcInterval := cfg.DeliveryGCInterval
	if gcInterval <= 0 {
		gcInterval = DefaultDeliveryGCInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	persistCtx, persistCancel := context.WithCancel(context.Background())

	return &Dispatcher{
		store:                cfg.Store,
		encryptor:            cfg.Encryptor,
		sender:               sender,
		queue:                make(chan Event, queueCap),
		retryDelays:          retryDelays,
		deliveryRetention:    retention,
		deliveryMaxRows:      maxRows,
		deliveryGCInterval:   gcInterval,
		baseURLResolver:      cfg.BaseURLResolver,
		offlineGraceResolver: cfg.OfflineGraceResolver,
		isNodeOnline:         cfg.IsNodeOnline,
		nowFn:                nowFn,
		logger:               logger,
		persistCtx:           persistCtx,
		persistCancel:        persistCancel,
		shutdownAbortGrace:   defaultShutdownAbortGrace,
		shutdownForceWait:    defaultShutdownForceWait,
		offlineGrace:         newOfflineGraceDebouncer(),
		debounceMap:          make(map[debounceKey]time.Time),
	}, nil
}

// Start launches the background notification worker goroutine. Calling Start more
// than once on the same Dispatcher is a safe no-op.
func (d *Dispatcher) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	if d.started || d.stopped {
		return
	}
	workerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	d.workerCtx = workerCtx
	d.cancelFn = cancel
	d.graceStopAfter = context.AfterFunc(workerCtx, d.offlineGrace.closeAll)
	d.workerDone = done
	d.started = true
	d.wg.Add(1)
	go d.runWorker(workerCtx, done)
}

// Shutdown performs a strict three-phase bounded shutdown (H-03):
//  1. Phase 1 (bounded drain): atomically marks stopped=true and closes d.queue
//     WITHOUT canceling workerCtx so runWorker consumes all remaining queued
//     events and persists their audit rows cleanly.
//  2. Phase 2 (abort slow HTTP + short persist grace): if ctx expires before
//     workerDone closes, calls workerCancel() to abort in-flight HTTP/backoff
//     and waits shutdownAbortGrace (2s) so an in-progress persistDelivery can
//     finish committing.
//  3. Phase 3 (force-cancel blocked DB writes + exit confirmation): if
//     workerDone is still open after grace (e.g. blocked on a SQLite WAL write
//     lock), calls persistCancel() to interrupt blocked DB operations and waits
//     for workerDone to close. Only when an external store completely ignores
//     context cancellation does Shutdown return ErrShutdownIncomplete.
//
// Safe to call multiple times or even if Start was never invoked.
func (d *Dispatcher) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	// Immediately cancel all pending offline grace timers so graceful shutdown
	// never triggers a mass offline alert storm.
	d.offlineGrace.closeAll()

	d.stateMu.Lock()
	d.stopped = true
	if !d.queueClosed {
		close(d.queue)
		d.queueClosed = true
	}
	workerCancel := d.cancelFn
	graceStopAfter := d.graceStopAfter
	d.graceStopAfter = nil
	persistCancel := d.persistCancel
	workerDone := d.workerDone
	d.stateMu.Unlock()

	if graceStopAfter != nil {
		graceStopAfter()
	}

	if workerDone == nil {
		if persistCancel != nil {
			persistCancel()
		}
		return nil
	}

	// Fast path if worker already exited.
	select {
	case <-workerDone:
		if persistCancel != nil {
			persistCancel()
		}
		return nil
	default:
	}

	// Phase 1: Wait for natural drain of all queued events.
	select {
	case <-workerDone:
		if persistCancel != nil {
			persistCancel()
		}
		return nil
	case <-ctx.Done():
	}

	// Phase 2: Drain budget exhausted; abort slow in-flight HTTP/backoff and
	// wait a short grace window so an in-progress persistDelivery can commit.
	drainErr := ctx.Err()
	if workerCancel != nil {
		workerCancel()
	}

	grace := d.shutdownAbortGrace
	if grace <= 0 {
		grace = defaultShutdownAbortGrace
	}
	graceTimer := time.NewTimer(grace)
	select {
	case <-workerDone:
		graceTimer.Stop()
		if persistCancel != nil {
			persistCancel()
		}
		return fmt.Errorf("notify dispatcher drain timed out (in-flight aborted cleanly): %w", drainErr)
	case <-graceTimer.C:
	}

	// Phase 3: Grace exhausted (e.g., persistDelivery blocked on SQLite WAL
	// write lock); forcibly cancel persistCtx to interrupt blocked DB writes
	// and confirm worker exit before returning.
	if persistCancel != nil {
		persistCancel()
	}

	select {
	case <-workerDone:
		return fmt.Errorf("notify dispatcher drain timed out (blocked persistence interrupted cleanly): %w", drainErr)
	default:
	}

	forceWait := d.shutdownForceWait
	if forceWait <= 0 {
		forceWait = defaultShutdownForceWait
	}
	forceTimer := time.NewTimer(forceWait)
	defer forceTimer.Stop()

	select {
	case <-workerDone:
		return fmt.Errorf("notify dispatcher drain timed out (blocked persistence interrupted cleanly): %w", drainErr)
	case <-forceTimer.C:
		return fmt.Errorf("notify dispatcher worker still active after force cancel (%s): %w: %w", forceWait, ErrShutdownIncomplete, drainErr)
	}
}

// Emit enqueues ev into the bounded memory queue without blocking. When the queue
// is full or the dispatcher has stopped, the event is dropped with a warning log.
// Holding stateMu across the non-blocking buffered channel send guarantees Emit
// can never race with Shutdown's close(d.queue).
func (d *Dispatcher) Emit(ev Event) bool {
	if d == nil {
		return false
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = d.nowFn()
	}

	var dropped bool
	d.stateMu.Lock()
	if d.stopped || d.queueClosed || (d.workerCtx != nil && d.workerCtx.Err() != nil) {
		d.stateMu.Unlock()
		return false
	}
	select {
	case d.queue <- ev:
	default:
		dropped = true
	}
	d.stateMu.Unlock()

	if dropped {
		d.logger.Warn("notify queue full; dropping event",
			"event_type", ev.EventType,
			"entity_id", ev.EntityID,
			"queue_capacity", cap(d.queue),
		)
		return false
	}
	return true
}

func (d *Dispatcher) resolveConsoleBaseURL(ctx context.Context) string {
	if d == nil || d.baseURLResolver == nil {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(d.baseURLResolver(ctx)), "/")
	return SanitizeDeepLink(base)
}

// EmitExternalApprovalPending enqueues an external_approval.pending event non-blockingly.
func (d *Dispatcher) EmitExternalApprovalPending(ctx context.Context, payload ExternalApprovalPayload) bool {
	payload.ApprovalURL = SanitizeDeepLink(payload.ApprovalURL)
	if payload.ApprovalURL == "" && payload.ExecID != "" {
		if base := d.resolveConsoleBaseURL(ctx); base != "" {
			payload.ApprovalURL = base + "/audit?tab=external-approvals&approval=" + url.QueryEscape(payload.ExecID)
		}
	}
	return d.Emit(Event{
		EventType:        EventExternalApprovalPending,
		EntityID:         payload.ExecID,
		OccurredAt:       d.nowFn(),
		Severity:         "warning",
		DeepLink:         payload.ApprovalURL,
		ExternalApproval: &payload,
	})
}

// EmitCronTriageAlert enqueues a cron_triage.alert event non-blockingly.
func (d *Dispatcher) EmitCronTriageAlert(ctx context.Context, payload CronTriageAlertPayload) bool {
	payload.HandoffURL = SanitizeDeepLink(payload.HandoffURL)
	payload.TriageURL = SanitizeDeepLink(payload.TriageURL)
	if base := d.resolveConsoleBaseURL(ctx); base != "" {
		if payload.TriageURL == "" && payload.TriageID != "" {
			payload.TriageURL = base + "/audit?tab=triage&run=" + url.QueryEscape(payload.TriageID)
		}
	}
	entityID := payload.TriageID
	if entityID == "" {
		entityID = payload.CronJobID
	}
	deepLink := payload.HandoffURL
	if deepLink == "" {
		deepLink = payload.TriageURL
	}
	return d.Emit(Event{
		EventType:       EventCronTriageAlert,
		EntityID:        entityID,
		OccurredAt:      d.nowFn(),
		Severity:        payload.Severity,
		DeepLink:        deepLink,
		CronTriageAlert: &payload,
	})
}

// EmitNodeStatusAlert handles node.status_alert transitions with per-node
// offline grace debouncing:
//   - OldStatus == NewStatus refreshes are ignored.
//   - Offline/relay_lost transitions either dispatch immediately (grace == 0)
//     or start/reset a per-node grace timer (grace > 0).
//   - Online recovery transitions cancel any pending grace timer silently (0
//     offline alerts, 0 recovery alerts) or emit a recovery alert if the node
//     was previously alerted offline.
func (d *Dispatcher) EmitNodeStatusAlert(ctx context.Context, payload NodeStatusAlertPayload) bool {
	if d == nil {
		return false
	}
	payload.NodeID = strings.TrimSpace(payload.NodeID)
	payload.OldStatus = strings.TrimSpace(payload.OldStatus)
	payload.NewStatus = strings.TrimSpace(payload.NewStatus)
	if payload.NodeID == "" || payload.OldStatus == payload.NewStatus {
		return false
	}

	switch payload.NewStatus {
	case string(store.NodeStatusOffline), string(store.NodeStatusRelayLost):
		grace := d.resolveOfflineGrace(ctx)
		if grace <= 0 {
			gen, ok := d.offlineGrace.recordImmediateOffline(payload.NodeID, payload)
			if !ok {
				return false
			}
			enqueued := d.enqueueNodeStatusAlert(ctx, payload)
			if !enqueued {
				d.offlineGrace.rollbackFailedOfflineEnqueue(payload.NodeID, gen)
			}
			return enqueued
		}
		return d.offlineGrace.scheduleOffline(payload.NodeID, payload, grace, d.onOfflineGraceExpired)

	case string(store.NodeStatusOnline):
		if !d.offlineGrace.recordOnline(payload.NodeID) {
			return false
		}
		return d.enqueueNodeStatusAlert(ctx, payload)

	default:
		return false
	}
}

func (d *Dispatcher) enqueueNodeStatusAlert(ctx context.Context, payload NodeStatusAlertPayload) bool {
	payload.NodesURL = SanitizeDeepLink(payload.NodesURL)
	if payload.NodesURL == "" {
		if base := d.resolveConsoleBaseURL(ctx); base != "" {
			payload.NodesURL = base + "/nodes"
		}
	}
	return d.Emit(Event{
		EventType:       EventNodeStatusAlert,
		EntityID:        payload.NodeID,
		OccurredAt:      d.nowFn(),
		DeepLink:        payload.NodesURL,
		NodeStatusAlert: &payload,
	})
}

// TestChannel executes a single synchronous test delivery (no retries, 10s timeout)
// against the channel identified by channelID, records the delivery outcome, and
// returns a fully redacted DeliveryResult.
func (d *Dispatcher) TestChannel(ctx context.Context, channelID string) (*DeliveryResult, error) {
	ch, err := d.store.Notifications().GetChannelByID(ctx, channelID)
	if err != nil {
		return nil, err
	}

	now := d.nowFn()
	deliveryID := newDeliveryID()
	ev := Event{
		EventType:  EventTestPing,
		EntityID:   ch.ID,
		OccurredAt: now,
		Severity:   "info",
		Title:      "[APIS] 通知渠道测试",
		Summary:    fmt.Sprintf("渠道「%s」连通性验证消息（发送时间 %s）", ch.Name, now.Format(time.RFC3339)),
	}
	if base := d.resolveConsoleBaseURL(ctx); base != "" {
		ev.DeepLink = base + "/settings?tab=notifications"
	}

	target, secret, err := d.decryptChannelSecrets(ch)
	if err != nil {
		errMsg := RedactError(err)
		res := &DeliveryResult{
			DeliveryID:   deliveryID,
			ChannelID:    ch.ID,
			ChannelName:  ch.Name,
			Status:       store.NotificationDeliveryFailed,
			Attempts:     1,
			ErrorMessage: errMsg,
		}
		_ = d.persistDelivery(ctx, ch, ev, res, now)
		return res, nil
	}

	rendered, err := RenderTemplate(ch, target, secret, ev, deliveryID, now)
	if err != nil {
		errMsg := RedactError(err, target, secret)
		res := &DeliveryResult{
			DeliveryID:   deliveryID,
			ChannelID:    ch.ID,
			ChannelName:  ch.Name,
			Status:       store.NotificationDeliveryFailed,
			Attempts:     1,
			ErrorMessage: errMsg,
		}
		_ = d.persistDelivery(ctx, ch, ev, res, now)
		return res, nil
	}

	cidrs, cidrErr := ParseAllowedPrivateCIDRs(ch.AllowedPrivateCIDRs)
	if cidrErr != nil {
		errMsg := RedactError(cidrErr, rendered.RedactSecrets...)
		res := &DeliveryResult{
			DeliveryID:   deliveryID,
			ChannelID:    ch.ID,
			ChannelName:  ch.Name,
			Status:       store.NotificationDeliveryFailed,
			Attempts:     1,
			ErrorMessage: errMsg,
		}
		_ = d.persistDelivery(ctx, ch, ev, res, now)
		return res, nil
	}

	// Single synchronous outbound attempt — no locks or SQLite transactions held.
	outcome := d.sender.Send(ctx, rendered, cidrs)
	status := store.NotificationDeliveryFailed
	if outcome.Success {
		status = store.NotificationDeliverySuccess
	}
	res := &DeliveryResult{
		DeliveryID:   deliveryID,
		ChannelID:    ch.ID,
		ChannelName:  ch.Name,
		Status:       status,
		Attempts:     1,
		HTTPStatus:   outcome.HTTPStatus,
		ErrorMessage: outcome.ErrorMessage,
		DurationMS:   outcome.DurationMS,
	}
	if persistErr := d.persistDelivery(ctx, ch, ev, res, d.nowFn()); persistErr != nil {
		d.logger.Warn("failed to persist test notification delivery", "channel_id", ch.ID, "error", persistErr)
	}
	return res, nil
}

// RunDeliveryGC removes expired (> retention) and excess (> maxRows) delivery log rows
// and sweeps stale in-memory debounce entries.
func (d *Dispatcher) RunDeliveryGC(ctx context.Context) (int64, error) {
	now := d.nowFn()
	cutoff := now.Add(-d.deliveryRetention)
	deleted, err := d.store.Notifications().PruneDeliveries(ctx, cutoff, d.deliveryMaxRows)
	d.sweepDebounceMap(now)
	return deleted, err
}

func (d *Dispatcher) runWorker(ctx context.Context, done chan struct{}) {
	defer close(done)
	defer d.wg.Done()
	defer d.offlineGrace.closeAll()
	defer func() {
		if r := recover(); r != nil {
			d.logger.Error("notify worker top-level panic recovered",
				"panic", r,
				"stack", string(debug.Stack()),
			)
		}
	}()

	gcTicker := time.NewTicker(d.deliveryGCInterval)
	defer gcTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-d.queue:
			if !ok {
				return
			}
			d.safeHandleEvent(ctx, ev)
		case <-gcTicker.C:
			d.safeRunGC(ctx)
		}
	}
}

func (d *Dispatcher) safeHandleEvent(ctx context.Context, ev Event) {
	defer func() {
		if r := recover(); r != nil {
			d.logger.Error("notify event handler panic recovered",
				"event_type", ev.EventType,
				"entity_id", ev.EntityID,
				"panic", r,
				"stack", string(debug.Stack()),
			)
		}
	}()
	d.handleEvent(ctx, ev)
}

func (d *Dispatcher) safeRunGC(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			d.logger.Error("notify delivery gc panic recovered",
				"panic", r,
				"stack", string(debug.Stack()),
			)
		}
	}()
	if _, err := d.RunDeliveryGC(ctx); err != nil && ctx.Err() == nil {
		d.logger.Warn("notify delivery gc failed", "error", err)
	}
}

func (d *Dispatcher) handleEvent(ctx context.Context, ev Event) {
	if ctx.Err() != nil {
		return
	}
	channels, err := d.store.Notifications().ListEnabledChannelsByEvent(ctx, ev.EventType)
	if err != nil {
		if ctx.Err() == nil {
			d.logger.Warn("load subscribed notification channels failed", "event_type", ev.EventType, "error", err)
		}
		return
	}
	if len(channels) == 0 {
		return
	}

	for _, ch := range channels {
		if ctx.Err() != nil {
			return
		}
		d.deliverToChannel(ctx, ch, ev)
	}
}

func (d *Dispatcher) deliverToChannel(ctx context.Context, ch *store.NotificationChannel, ev Event) {
	now := d.nowFn()
	deliveryID := newDeliveryID()

	isNodeStatusDebounceCandidate := ev.EventType == EventNodeStatusAlert &&
		ev.NodeStatusAlert != nil &&
		ch.DebounceSec > 0 &&
		strings.TrimSpace(ev.NodeStatusAlert.NewStatus) != string(store.NodeStatusOnline)

	// Node status alert debounce check (memory lock held ONLY for map lookup).
	// Recovery notifications (NewStatus == online) intentionally bypass channel
	// cooldown: upstream offline_grace guarantees only previously alerted-offline
	// nodes emit a single paired recovery event.
	if isNodeStatusDebounceCandidate {
		key := debounceKey{
			channelID: ch.ID,
			nodeID:    ev.NodeStatusAlert.NodeID,
			newStatus: ev.NodeStatusAlert.NewStatus,
		}
		window := time.Duration(ch.DebounceSec) * time.Second
		if d.isDebounced(key, now, window) {
			res := &DeliveryResult{
				DeliveryID:  deliveryID,
				ChannelID:   ch.ID,
				ChannelName: ch.Name,
				Status:      store.NotificationDeliverySuppressed,
				Attempts:    0,
			}
			if err := d.persistDelivery(ctx, ch, ev, res, now); err != nil && ctx.Err() == nil {
				d.logger.Warn("persist suppressed notification delivery failed", "channel_id", ch.ID, "error", err)
			}
			return
		}
	}

	target, secret, err := d.decryptChannelSecrets(ch)
	if err != nil {
		res := &DeliveryResult{
			DeliveryID:   deliveryID,
			ChannelID:    ch.ID,
			ChannelName:  ch.Name,
			Status:       store.NotificationDeliveryFailed,
			Attempts:     1,
			ErrorMessage: RedactError(err),
		}
		_ = d.persistDelivery(ctx, ch, ev, res, now)
		return
	}

	cidrs, cidrErr := ParseAllowedPrivateCIDRs(ch.AllowedPrivateCIDRs)
	if cidrErr != nil {
		res := &DeliveryResult{
			DeliveryID:   deliveryID,
			ChannelID:    ch.ID,
			ChannelName:  ch.Name,
			Status:       store.NotificationDeliveryFailed,
			Attempts:     1,
			ErrorMessage: RedactError(cidrErr, target, secret),
		}
		_ = d.persistDelivery(ctx, ch, ev, res, now)
		return
	}

	maxAttempts := 1 + len(d.retryDelays)
	var (
		lastOutcome SendOutcome
		attempts    int
		totalStart  = time.Now()
	)

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return
		}
		attempts = attempt

		rendered, renderErr := RenderTemplate(ch, target, secret, ev, deliveryID, d.nowFn())
		if renderErr != nil {
			lastOutcome = SendOutcome{
				Success:      false,
				Retryable:    false,
				ErrorMessage: RedactError(renderErr, target, secret),
			}
			break
		}

		// Outbound HTTP I/O executes strictly outside any mutex or SQLite transaction.
		lastOutcome = d.sender.Send(ctx, rendered, cidrs)
		if lastOutcome.Success || !lastOutcome.Retryable || attempt == maxAttempts {
			break
		}

		delay := d.retryDelays[attempt-1]
		if !sleepWithContext(ctx, delay) {
			return
		}
	}

	status := store.NotificationDeliveryFailed
	if lastOutcome.Success {
		status = store.NotificationDeliverySuccess
		if isNodeStatusDebounceCandidate {
			d.markDebounced(debounceKey{
				channelID: ch.ID,
				nodeID:    ev.NodeStatusAlert.NodeID,
				newStatus: ev.NodeStatusAlert.NewStatus,
			}, d.nowFn())
		}
	}

	res := &DeliveryResult{
		DeliveryID:   deliveryID,
		ChannelID:    ch.ID,
		ChannelName:  ch.Name,
		Status:       status,
		Attempts:     attempts,
		HTTPStatus:   lastOutcome.HTTPStatus,
		ErrorMessage: lastOutcome.ErrorMessage,
		DurationMS:   time.Since(totalStart).Milliseconds(),
	}
	if err := d.persistDelivery(ctx, ch, ev, res, d.nowFn()); err != nil && ctx.Err() == nil {
		d.logger.Warn("persist notification delivery failed",
			"channel_id", ch.ID,
			"event_type", ev.EventType,
			"status", res.Status,
			"error", err,
		)
	}
}

func (d *Dispatcher) decryptChannelSecrets(ch *store.NotificationChannel) (string, string, error) {
	target, err := d.encryptor.Decrypt(ch.TargetEncrypted)
	if err != nil {
		return "", "", fmt.Errorf("decrypt channel target: %w", err)
	}
	var secret string
	if strings.TrimSpace(ch.SecretEncrypted) != "" {
		secret, err = d.encryptor.Decrypt(ch.SecretEncrypted)
		if err != nil {
			return "", "", fmt.Errorf("decrypt channel secret: %w", err)
		}
	}
	return target, secret, nil
}

func (d *Dispatcher) persistDelivery(
	_ context.Context,
	ch *store.NotificationChannel,
	ev Event,
	res *DeliveryResult,
	createdAt time.Time,
) error {
	baseCtx := d.persistCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	persistCtx, cancel := context.WithTimeout(baseCtx, defaultPersistTimeout)
	defer cancel()
	return d.store.Notifications().RecordDeliveryResult(persistCtx, &store.NotificationDelivery{
		ID:           res.DeliveryID,
		ChannelID:    ch.ID,
		ChannelName:  ch.Name,
		EventType:    ev.EventType,
		EntityID:     ev.EntityID,
		Status:       res.Status,
		Attempts:     res.Attempts,
		HTTPStatus:   res.HTTPStatus,
		ErrorMessage: res.ErrorMessage,
		DurationMS:   res.DurationMS,
		CreatedAt:    createdAt,
	})
}

func (d *Dispatcher) isDebounced(key debounceKey, now time.Time, window time.Duration) bool {
	d.debounceMu.Lock()
	defer d.debounceMu.Unlock()
	last, ok := d.debounceMap[key]
	if !ok {
		return false
	}
	return now.Sub(last) < window
}

func (d *Dispatcher) markDebounced(key debounceKey, now time.Time) {
	d.debounceMu.Lock()
	d.debounceMap[key] = now
	d.debounceMu.Unlock()
}

func (d *Dispatcher) sweepDebounceMap(now time.Time) {
	maxAge := time.Duration(MaxDebounceSec) * time.Second
	d.debounceMu.Lock()
	for k, ts := range d.debounceMap {
		if now.Sub(ts) > maxAge {
			delete(d.debounceMap, k)
		}
	}
	d.debounceMu.Unlock()
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func newDeliveryID() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%s%d", store.NotificationDeliveryIDPrefix, time.Now().UTC().UnixNano())
	}
	return store.NotificationDeliveryIDPrefix + hex.EncodeToString(buf[:])
}
