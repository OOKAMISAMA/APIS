package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/upgrade"
)

const (
	defaultSSEPingInterval     = 25 * time.Second
	defaultSSEWriteTimeout     = 10 * time.Second
	defaultSSEMaxConnections   = 64
	defaultSSESubscriberBuf    = 128
	defaultSSEReplayBufferSize = 256
	sseEventConnected          = "connected"
	sseEventResyncRequired     = "resync_required"
	sseEventPing               = "ping"
	sseEventNodeStatus              = "node_status"
	sseEventNodeHeartbeat           = "node_heartbeat"
	sseEventNodeUpgradeUpdated      = "node_upgrade_updated"
	sseEventExternalApprovalChanged = "external_approval.changed"
	sseEventSubagentProgress        = string(ai.EventSubagentProgress)
)

var (
	errSSEBrokerClosed       = errors.New("api: sse broker closed")
	errSSETooManyConnections = errors.New("api: too many active SSE connections")
)

// ConnectedEvent is pushed immediately when a client establishes GET /api/v1/events.
type ConnectedEvent struct {
	PendingApprovalsCount         int       `json:"pending_approvals_count"`
	ExternalPendingApprovalsCount int       `json:"external_pending_approvals_count"`
	OfflineNodesCount             int       `json:"offline_nodes_count"`
	RelayLostNodesCount           int       `json:"relay_lost_nodes_count"`
	HasLLMProvider                bool      `json:"has_llm_provider"`
	ServerTime                    time.Time `json:"server_time"`
}

// ExternalApprovalChangedEvent is pushed globally over SSE as
// `event: external_approval.changed` whenever the external L2 pending approval
// queue changes (proposal, approval, rejection, cancellation, expiry, token
// revocation, or node deletion).
type ExternalApprovalChangedEvent struct {
	PendingCount int       `json:"pending_count"`
	ExecID       string    `json:"exec_id,omitempty"`
	ServerTime   time.Time `json:"server_time"`
}

// ResyncRequiredEvent notifies an SSE client that events were dropped due to slow
// consumption or a reconnect history gap, instructing it to safely re-fetch state.
type ResyncRequiredEvent struct {
	Reason     string    `json:"reason"`
	ServerTime time.Time `json:"server_time"`
}

// NodeHeartbeatEvent is pushed over SSE as `event: node_heartbeat`.
type NodeHeartbeatEvent struct {
	NodeID          string                     `json:"node_id"`
	Status          store.NodeStatus           `json:"status"`
	Metrics         *protocol.HeartbeatPayload `json:"metrics,omitempty"`
	LastHeartbeatAt time.Time                  `json:"last_heartbeat_at"`
}

type sseMessage struct {
	id        uint64
	event     string
	sessionID string
	data      []byte
}

type sseSubscriber struct {
	id           uint64
	sessionID    string
	ch           chan sseMessage
	resyncNeeded atomic.Bool
	resyncNotify chan struct{}
}

// SSEBroker fans out real-time AI, node status, and heartbeat events to active
// HTTP SSE clients using non-blocking sends so slow consumers never stall senders.
// It also retains a bounded short-window replay buffer for Last-Event-ID recovery
// and marks slow consumers with resync_required whenever their buffer overflows.
type SSEBroker struct {
	mu             sync.RWMutex
	subs           map[uint64]*sseSubscriber
	maxSubs        int
	history        []sseMessage
	historyEvicted bool
	closed         bool
	closedCh       chan struct{}

	nextSubID atomic.Uint64
	nextMsgID atomic.Uint64
}

// NewSSEBroker creates a new SSEBroker ready for publishing and subscriptions.
func NewSSEBroker() *SSEBroker {
	return &SSEBroker{
		subs:     make(map[uint64]*sseSubscriber),
		maxSubs:  defaultSSEMaxConnections,
		history:  make([]sseMessage, 0, defaultSSEReplayBufferSize),
		closedCh: make(chan struct{}),
	}
}

// SetMaxSubscribers configures the maximum number of simultaneous SSE clients.
func (b *SSEBroker) SetMaxSubscribers(maxSubs int) {
	if b == nil {
		return
	}
	if maxSubs <= 0 {
		maxSubs = defaultSSEMaxConnections
	}
	b.mu.Lock()
	b.maxSubs = maxSubs
	b.mu.Unlock()
}

// Close closes the broker and signals all active SSE streams to terminate cleanly.
func (b *SSEBroker) Close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	close(b.closedCh)
	for id := range b.subs {
		delete(b.subs, id)
	}
	b.mu.Unlock()
}

// SubscriberCount returns the number of currently active SSE subscribers.
func (b *SSEBroker) SubscriberCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subs)
}

func (b *SSEBroker) subscribe(sessionID string) (*sseSubscriber, bool) {
	sub, _, _, _, err := b.subscribeWithReplay(sessionID, 0)
	return sub, err == nil
}

func (b *SSEBroker) subscribeWithReplay(sessionID string, lastEventID uint64) (*sseSubscriber, uint64, []sseMessage, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, 0, nil, false, errSSEBrokerClosed
	}
	maxSubs := b.maxSubs
	if maxSubs <= 0 {
		maxSubs = defaultSSEMaxConnections
	}
	if len(b.subs) >= maxSubs {
		return nil, 0, nil, false, errSSETooManyConnections
	}
	cleanSession := strings.TrimSpace(sessionID)
	sub := &sseSubscriber{
		id:           b.nextSubID.Add(1),
		sessionID:    cleanSession,
		ch:           make(chan sseMessage, defaultSSESubscriberBuf),
		resyncNotify: make(chan struct{}, 1),
	}
	b.subs[sub.id] = sub

	// Allocate connectedID under b.mu so its sequence is strictly ordered with
	// Publish() and replay messages (R-10). When replaying historical events,
	// connected uses id=0 so Last-Event-ID advances monotonically through replayMsgs.
	if lastEventID == 0 {
		connectedID := b.nextMsgID.Add(1)
		return sub, connectedID, nil, false, nil
	}

	if b.historyEvicted && (len(b.history) == 0 || lastEventID < b.history[0].id) {
		connectedID := b.nextMsgID.Add(1)
		return sub, connectedID, nil, true, nil
	}
	var replay []sseMessage
	for _, msg := range b.history {
		if msg.id <= lastEventID {
			continue
		}
		if msg.sessionID != "" && cleanSession != "" && cleanSession != msg.sessionID {
			continue
		}
		replay = append(replay, msg)
	}
	var connectedID uint64
	if len(replay) == 0 {
		connectedID = b.nextMsgID.Add(1)
	}
	return sub, connectedID, replay, false, nil
}

func (b *SSEBroker) unsubscribe(sub *sseSubscriber) {
	if sub == nil {
		return
	}
	b.mu.Lock()
	delete(b.subs, sub.id)
	b.mu.Unlock()
}

// Publish marshals payload to JSON and broadcasts it to all matching subscribers
// without blocking. If sessionID is non-empty, subscribers filtered to a different
// session_id will skip the event; global events pass sessionID="".
func (b *SSEBroker) Publish(eventName, sessionID string, payload any) {
	if b == nil || strings.TrimSpace(eventName) == "" {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	msg := sseMessage{
		id:        b.nextMsgID.Add(1),
		event:     eventName,
		sessionID: strings.TrimSpace(sessionID),
		data:      raw,
	}
	if len(b.history) >= defaultSSEReplayBufferSize {
		copy(b.history, b.history[1:])
		b.history[len(b.history)-1] = msg
		b.historyEvicted = true
	} else {
		b.history = append(b.history, msg)
	}
	for _, sub := range b.subs {
		if msg.sessionID != "" && sub.sessionID != "" && sub.sessionID != msg.sessionID {
			continue
		}
		select {
		case sub.ch <- msg:
		default:
			// Slow consumer: flag resync_required so client knows to rehydrate safely.
			sub.resyncNeeded.Store(true)
			select {
			case sub.resyncNotify <- struct{}{}:
			default:
			}
		}
	}
	b.mu.Unlock()
}

// PublishAIEvent publishes an ai.Event using its EventType as the SSE event name.
// Session title updates are broadcast globally (empty session filter) so sidebar
// lists stay synchronized even if the user switched to another session while
// asynchronous title generation was in flight.
func (b *SSEBroker) PublishAIEvent(ev ai.Event) {
	if b == nil || ev.Type == "" {
		return
	}
	if ev.Type == ai.EventSubagentProgress && strings.TrimSpace(ev.ToolName) == "" {
		ev.ToolName = ai.SpawnReadonlySubagentToolName
	}
	if ev.Type == ai.EventToolResult && ev.ToolName == ai.InspectLogAttachmentToolName {
		// Defense-in-depth: never leak raw log content over SSE tool_result frames.
		ev.Content = ""
		ev.Chunk = ""
	}
	sessionFilter := ev.SessionID
	if ev.Type == ai.EventSessionTitleUpdated {
		sessionFilter = ""
	}
	b.Publish(string(ev.Type), sessionFilter, ev)
}

// PublishNodeStatus publishes a hub.NodeStatusEvent as `event: node_status`.
func (b *SSEBroker) PublishNodeStatus(ev hub.NodeStatusEvent) {
	if b == nil {
		return
	}
	b.Publish(sseEventNodeStatus, "", ev)
}

// PublishNodeHeartbeat publishes a NodeHeartbeatEvent as `event: node_heartbeat`.
func (b *SSEBroker) PublishNodeHeartbeat(ev NodeHeartbeatEvent) {
	if b == nil {
		return
	}
	b.Publish(sseEventNodeHeartbeat, "", ev)
}

// PublishNodeUpgradeUpdated publishes an upgrade.UpgradeEvent globally as
// `event: node_upgrade_updated`.
func (b *SSEBroker) PublishNodeUpgradeUpdated(ev upgrade.UpgradeEvent) {
	if b == nil {
		return
	}
	b.Publish(sseEventNodeUpgradeUpdated, "", ev)
}

// PublishSubagentProgress pushes a real-time subagent progress update as
// `event: subagent.progress` to subscribers attached to ev.SessionID.
func (b *SSEBroker) PublishSubagentProgress(ev ai.Event) {
	if b == nil {
		return
	}
	ev.Type = ai.EventSubagentProgress
	if strings.TrimSpace(ev.ToolName) == "" {
		ev.ToolName = ai.SpawnReadonlySubagentToolName
	}
	b.Publish(sseEventSubagentProgress, ev.SessionID, ev)
}

// PublishExternalApprovalChanged publishes an ExternalApprovalChangedEvent
// globally (empty session filter) as `event: external_approval.changed`.
func (b *SSEBroker) PublishExternalApprovalChanged(pendingCount int, execID string) {
	if b == nil {
		return
	}
	if pendingCount < 0 {
		pendingCount = 0
	}
	b.Publish(sseEventExternalApprovalChanged, "", ExternalApprovalChangedEvent{
		PendingCount: pendingCount,
		ExecID:       strings.TrimSpace(execID),
		ServerTime:   time.Now().UTC(),
	})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAPIError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	var lastEventID uint64
	rawLastID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if rawLastID == "" {
		rawLastID = strings.TrimSpace(r.URL.Query().Get("last_event_id"))
	}
	if rawLastID != "" {
		if parsed, parseErr := strconv.ParseUint(rawLastID, 10, 64); parseErr == nil {
			lastEventID = parsed
		}
	}

	sub, connectedID, replayMsgs, historyGap, subErr := s.sse.subscribeWithReplay(sessionID, lastEventID)
	if subErr != nil {
		if errors.Is(subErr, errSSETooManyConnections) {
			w.Header().Set("Retry-After", "5")
			writeAPIError(w, http.StatusTooManyRequests, "too many active event streams")
			return
		}
		writeAPIError(w, http.StatusServiceUnavailable, "event stream unavailable")
		return
	}
	defer s.sse.unsubscribe(sub)

	connectedPayload := s.buildConnectedEvent(r.Context())
	connectedData, err := json.Marshal(connectedPayload)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to encode initial event")
		return
	}

	writeTimeout := s.cfg.SSEWriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = defaultSSEWriteTimeout
	}
	rc := http.NewResponseController(w)
	setWriteDeadlineSafe := func(dl time.Time) error {
		if derr := rc.SetWriteDeadline(dl); derr != nil && !errors.Is(derr, http.ErrNotSupported) {
			return derr
		}
		return nil
	}
	writeAndFlush := func(id uint64, event string, data []byte) error {
		if derr := setWriteDeadlineSafe(time.Now().Add(writeTimeout)); derr != nil {
			return derr
		}
		if werr := writeSSEFrame(w, id, event, data); werr != nil {
			return werr
		}
		if ferr := rc.Flush(); ferr != nil && !errors.Is(ferr, http.ErrNotSupported) {
			return ferr
		}
		flusher.Flush()
		if derr := setWriteDeadlineSafe(time.Time{}); derr != nil {
			return derr
		}
		return nil
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	if err := writeAndFlush(connectedID, sseEventConnected, connectedData); err != nil {
		return
	}

	if historyGap {
		if resyncData, marshalErr := json.Marshal(ResyncRequiredEvent{
			Reason:     "history_gap",
			ServerTime: s.now(),
		}); marshalErr == nil {
			if err := writeAndFlush(0, sseEventResyncRequired, resyncData); err != nil {
				return
			}
		}
	} else if len(replayMsgs) > 0 {
		// Give each replayed frame its own write deadline so large replay batches
		// never fail spuriously on a shared deadline (R-12).
		for _, msg := range replayMsgs {
			if err := writeAndFlush(msg.id, msg.event, msg.data); err != nil {
				return
			}
		}
	}

	pingInterval := s.cfg.SSEPingInterval
	if pingInterval <= 0 {
		pingInterval = defaultSSEPingInterval
	}
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()

	ctx := r.Context()
	for {
		if sub.resyncNeeded.Swap(false) {
			// Drain all stale pre-overflow queued messages BEFORE emitting
			// resync_required so stale deltas never arrive after resync (R-10).
			drainSSEQueue(sub.ch)
			if resyncData, marshalErr := json.Marshal(ResyncRequiredEvent{
				Reason:     "queue_overflow",
				ServerTime: s.now(),
			}); marshalErr == nil {
				if err := writeAndFlush(0, sseEventResyncRequired, resyncData); err != nil {
					return
				}
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-s.sse.closedCh:
			return
		case <-sub.resyncNotify:
			// Handled at top of loop.
		case msg := <-sub.ch:
			if sub.resyncNeeded.Load() {
				// Queue overflowed while this stale msg was sitting in sub.ch;
				// drop it and let the top-of-loop handler drain + emit resync_required.
				continue
			}
			if err := writeAndFlush(msg.id, msg.event, msg.data); err != nil {
				return
			}
		case <-ticker.C:
			pingData, err := json.Marshal(map[string]any{
				"server_time": s.now(),
			})
			if err != nil {
				continue
			}
			if err := writeAndFlush(0, sseEventPing, pingData); err != nil {
				return
			}
		}
	}
}

func drainSSEQueue(ch chan sseMessage) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func writeSSEFrame(w http.ResponseWriter, id uint64, event string, data []byte) error {
	var b strings.Builder
	if id > 0 {
		b.WriteString("id: ")
		b.WriteString(strconv.FormatUint(id, 10))
		b.WriteByte('\n')
	}
	if event != "" {
		b.WriteString("event: ")
		b.WriteString(event)
		b.WriteByte('\n')
	}
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
	_, err := fmt.Fprint(w, b.String())
	return err
}

func (s *Server) buildConnectedEvent(ctx context.Context) ConnectedEvent {
	ev := ConnectedEvent{
		ServerTime: s.now(),
	}
	if s.orchestrator != nil {
		ev.PendingApprovalsCount = len(s.orchestrator.ListPendingApprovals(""))
	}
	if s.store != nil && s.store.ExternalExecutions() != nil {
		if extPending, err := s.store.ExternalExecutions().CountPendingApprovals(ctx, s.now()); err == nil {
			ev.ExternalPendingApprovalsCount = extPending
		}
	}
	if nodes, err := s.listMergedNodes(ctx); err == nil {
		for _, n := range nodes {
			switch n.Status {
			case store.NodeStatusOffline:
				ev.OfflineNodesCount++
			case store.NodeStatusRelayLost:
				ev.RelayLostNodesCount++
			}
		}
	}
	if providers, err := s.store.LLMProviders().List(ctx); err == nil {
		ev.HasLLMProvider = len(providers) > 0
	}
	return ev
}
