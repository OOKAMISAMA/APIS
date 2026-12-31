package notify

import (
	"context"
	"sync"
	"time"
)

type offlineNodeState struct {
	gen            uint64
	pending        bool
	alertedOffline bool
	timer          *time.Timer
	payload        NodeStatusAlertPayload
}

// offlineGraceDebouncer tracks per-node offline grace timers and alerted-offline
// states with mutex + monotonic generation tokens to prevent timer/reconnect races
// and ensure graceful shutdown never triggers an offline alert storm.
type offlineGraceDebouncer struct {
	mu     sync.Mutex
	closed bool
	states map[string]*offlineNodeState
}

func newOfflineGraceDebouncer() *offlineGraceDebouncer {
	return &offlineGraceDebouncer{
		states: make(map[string]*offlineNodeState),
	}
}

// closeAll stops and removes all pending timers and marks the debouncer closed
// so in-flight or future timer callbacks cannot emit alerts during shutdown.
func (g *offlineGraceDebouncer) closeAll() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.closed = true
	for id, st := range g.states {
		if st != nil {
			st.gen++
			st.pending = false
			if st.timer != nil {
				st.timer.Stop()
				st.timer = nil
			}
		}
		delete(g.states, id)
	}
	g.mu.Unlock()
}

func (g *offlineGraceDebouncer) isClosed() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	closed := g.closed
	g.mu.Unlock()
	return closed
}

// recordImmediateOffline marks nodeID as alerted-offline immediately (grace == 0)
// and stops any previous pending timer. Returns the generation token and true,
// or (0, false) if the debouncer is closed.
func (g *offlineGraceDebouncer) recordImmediateOffline(nodeID string, payload NodeStatusAlertPayload) (uint64, bool) {
	if g == nil {
		return 0, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return 0, false
	}
	st := g.states[nodeID]
	if st == nil {
		st = &offlineNodeState{}
		g.states[nodeID] = st
	}
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	st.gen++
	st.pending = false
	st.alertedOffline = true
	st.payload = payload
	return st.gen, true
}

// scheduleOffline starts or resets nodeID's delayed offline timer and invokes
// onExpire(nodeID, gen) when grace elapses. Returns false if closed.
func (g *offlineGraceDebouncer) scheduleOffline(
	nodeID string,
	payload NodeStatusAlertPayload,
	grace time.Duration,
	onExpire func(nodeID string, gen uint64),
) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	st := g.states[nodeID]
	if st == nil {
		st = &offlineNodeState{}
		g.states[nodeID] = st
	}
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	st.gen++
	gen := st.gen
	st.pending = true
	st.payload = payload
	st.timer = time.AfterFunc(grace, func() {
		onExpire(nodeID, gen)
	})
	return true
}

// recordOnline cancels any pending offline timer for nodeID and clears the
// alerted-offline flag. Returns true ONLY when an offline alert had already been
// dispatched (so the caller should emit a recovery notification).
func (g *offlineGraceDebouncer) recordOnline(nodeID string) (shouldNotifyRecovery bool) {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	st := g.states[nodeID]
	if st == nil {
		return false
	}
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	st.gen++
	st.pending = false
	wasAlerted := st.alertedOffline
	st.alertedOffline = false
	delete(g.states, nodeID)
	return wasAlerted
}

func (g *offlineGraceDebouncer) isPendingGen(nodeID string, gen uint64) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	st := g.states[nodeID]
	return st != nil && st.pending && st.gen == gen
}

func (g *offlineGraceDebouncer) cancelIfMatchingGen(nodeID string, gen uint64) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.states[nodeID]
	if st == nil || !st.pending || st.gen != gen {
		return
	}
	st.pending = false
	st.timer = nil
	if !st.alertedOffline {
		delete(g.states, nodeID)
	}
}

func (g *offlineGraceDebouncer) commitExpiredOffline(nodeID string, gen uint64) (NodeStatusAlertPayload, uint64, bool) {
	if g == nil {
		return NodeStatusAlertPayload{}, 0, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return NodeStatusAlertPayload{}, 0, false
	}
	st := g.states[nodeID]
	if st == nil || !st.pending || st.gen != gen {
		return NodeStatusAlertPayload{}, 0, false
	}
	st.pending = false
	st.timer = nil
	st.alertedOffline = true
	return st.payload, st.gen, true
}

// rollbackFailedOfflineEnqueue reverts alertedOffline when a lock-free queue
// enqueue fails (e.g. queue full) for the exact same generation token, ensuring
// a dropped offline alert does not later emit an orphaned recovery notification.
func (g *offlineGraceDebouncer) rollbackFailedOfflineEnqueue(nodeID string, gen uint64) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.states[nodeID]
	if st == nil || st.gen != gen {
		return
	}
	st.alertedOffline = false
	if !st.pending {
		delete(g.states, nodeID)
	}
}

func (d *Dispatcher) resolveOfflineGrace(ctx context.Context) time.Duration {
	if d.offlineGraceResolver != nil {
		grace := d.offlineGraceResolver(ctx)
		if grace < 0 {
			return 0
		}
		return grace
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sec := LoadNodeOfflineNotifyGraceSeconds(ctx, d.store)
	return time.Duration(sec) * time.Second
}

func (d *Dispatcher) onOfflineGraceExpired(nodeID string, gen uint64) {
	if d == nil || d.offlineGrace == nil {
		return
	}
	if !d.offlineGrace.isPendingGen(nodeID, gen) {
		return
	}

	// Secondary live online confirmation strictly outside all mutexes.
	if d.isNodeOnline != nil && d.isNodeOnline(nodeID) {
		d.offlineGrace.cancelIfMatchingGen(nodeID, gen)
		return
	}

	payload, committedGen, ok := d.offlineGrace.commitExpiredOffline(nodeID, gen)
	if !ok {
		return
	}

	lookupBase := d.persistCtx
	if lookupBase == nil {
		lookupBase = context.Background()
	}
	lookupCtx, cancel := context.WithTimeout(lookupBase, 500*time.Millisecond)
	defer cancel()
	if enqueued := d.enqueueNodeStatusAlert(lookupCtx, payload); !enqueued {
		d.offlineGrace.rollbackFailedOfflineEnqueue(nodeID, committedGen)
	}
}
