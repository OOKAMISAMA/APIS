package hub

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const maxRelayTopologyDepth = 64

type pollOutbound struct {
	env     *protocol.Envelope
	written chan error // optional buffered(1) channel notified once HTTP poll response is written
}

type pollWakeup struct {
	hasMessages bool
	revoked     bool
	messages    []pollOutbound
}

type nodeSession struct {
	nodeID          string
	status          store.NodeStatus
	transport       TransportKind
	connectMode     protocol.ConnectMode
	viaRelayNodeID  string
	relayListenAddr string
	lastHeartbeatAt      time.Time
	metrics              *protocol.HeartbeatPayload
	revoked              bool
	supportsUpgradeSigV2 bool

	wsConn *wsSession

	pollQueue   []pollOutbound
	pollWaiters map[uint64]chan pollWakeup
}

// Hub manages agent WebSocket and HTTPS long-polling sessions, heartbeat
// liveness detection, relay topology status linkage, and concurrent command dispatch.
type Hub struct {
	store store.Store
	cfg   Config

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu              sync.RWMutex
	closed          bool
	closedCh        chan struct{}
	nextWaiterID    uint64
	nodes           map[string]*nodeSession
	relayDownstream map[string]map[string]struct{} // relayNodeID -> set of downstream nodeIDs
	tasks           map[string]*activeTask         // taskID -> activeTask
	nodeTasks       map[string]map[string]*activeTask

	// statusPersistMu serializes SQLite status writes so that a lagging offline
	// write for a downstream node can never clobber a newer relay_lost write.
	// Never acquire h.mu before statusPersistMu; acquire statusPersistMu first,
	// snapshot current status under h.mu, release h.mu, then write to SQLite.
	statusPersistMu sync.Mutex

	// replayCache enforces the Nonce anti-replay window for signed LongPoll HTTP requests.
	replayCache *nonceReplayCache

	// Ed25519 command & revocation signing keypair (immutable after New; never exposed externally).
	signingPrivKey   ed25519.PrivateKey
	signingPubKey    ed25519.PublicKey
	signingPubKeyB64 string

	// Upgrade callbacks & release catalog (protected by h.mu; always snapshotted before invocation).
	upgradeCB UpgradeCallbacks
}

// New constructs and starts a new Agent Hub backed by st.
func New(st store.Store, cfg Config) (*Hub, error) {
	if st == nil {
		return nil, fmt.Errorf("new hub: nil store: %w", ErrInvalidRequest)
	}
	cfg = cfg.withDefaults()

	var (
		privKey ed25519.PrivateKey
		pubKey  ed25519.PublicKey
	)
	if len(cfg.SigningPrivateKey) == 0 {
		var err error
		pubKey, privKey, err = ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, fmt.Errorf("new hub: generate ephemeral ed25519 key: %w", err)
		}
	} else {
		if len(cfg.SigningPrivateKey) != ed25519.PrivateKeySize {
			return nil, fmt.Errorf("new hub: invalid signing private key length %d: %w", len(cfg.SigningPrivateKey), protocol.ErrInvalidPrivateKey)
		}
		privKey = make(ed25519.PrivateKey, ed25519.PrivateKeySize)
		copy(privKey, cfg.SigningPrivateKey)
		pubKey = make(ed25519.PublicKey, ed25519.PublicKeySize)
		copy(pubKey, privKey.Public().(ed25519.PublicKey))
	}
	// Scrub private key reference from stored Config copy; retain only in signingPrivKey.
	cfg.SigningPrivateKey = nil

	pubKeyB64, err := protocol.EncodeServerPublicKey(pubKey)
	if err != nil {
		return nil, fmt.Errorf("new hub: encode signing public key: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	h := &Hub{
		store:            st,
		cfg:              cfg,
		ctx:              ctx,
		cancel:           cancel,
		closedCh:         make(chan struct{}),
		nodes:            make(map[string]*nodeSession),
		relayDownstream:  make(map[string]map[string]struct{}),
		tasks:            make(map[string]*activeTask),
		nodeTasks:        make(map[string]map[string]*activeTask),
		replayCache:      newNonceReplayCacheWithPerNode(cfg.NonceReplayWindow, cfg.MaxReplayEntries, cfg.MaxReplayEntriesPerNode),
		signingPrivKey:   privKey,
		signingPubKey:    pubKey,
		signingPubKeyB64: pubKeyB64,
		upgradeCB:        cfg.UpgradeCallbacks,
	}

	h.hydrateFromStore()

	h.wg.Add(1)
	go h.sweepLoop()

	return h, nil
}

// ServerPublicKey returns a copy of the Hub's Ed25519 signing public key.
func (h *Hub) ServerPublicKey() ed25519.PublicKey {
	cp := make(ed25519.PublicKey, len(h.signingPubKey))
	copy(cp, h.signingPubKey)
	return cp
}

// ServerPublicKeyBase64 returns the Hub's Ed25519 signing public key encoded in
// canonical standard Base64.
func (h *Hub) ServerPublicKeyBase64() string {
	return h.signingPubKeyB64
}

// hydrateFromStore seeds in-memory topology mappings from existing node records,
// rejecting self-loops, non-relay targets, or cycles persisted in SQLite.
func (h *Hub) hydrateFromStore() {
	initCtx, cancel := context.WithTimeout(h.ctx, 5*time.Second)
	defer cancel()

	nodes, err := h.store.Nodes().List(initCtx, store.NodeFilter{})
	if err != nil {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	for _, n := range nodes {
		sess := h.ensureNodeSessionLocked(n.ID)
		sess.status = n.Status
		sess.connectMode = n.ConnectMode
		sess.relayListenAddr = n.RelayListenAddr
		sess.revoked = n.SecretHash == RevokedSecretHash
		sess.supportsUpgradeSigV2 = hasCapabilityJSON(n.CapabilitiesJSON, protocol.CapUpgradeSigV2)
		if n.LastHeartbeatAt != nil {
			sess.lastHeartbeatAt = *n.LastHeartbeatAt
		}
	}
	for _, n := range nodes {
		if n.ViaRelayNodeID == nil {
			continue
		}
		via := strings.TrimSpace(*n.ViaRelayNodeID)
		if via == "" {
			continue
		}
		if reason := h.validateViaRelayInMemoryLocked(n.ID, via); reason != "" {
			h.cfg.Logger.Warn("SECURITY AUDIT: ignored invalid persisted via_relay_node_id during hub hydrate",
				"audit_event", "corrupted_persisted_via_relay_ignored",
				"node_id", n.ID,
				"via_relay_node_id", via,
				"reason", reason,
			)
			continue
		}
		sess := h.nodes[n.ID]
		h.setNodeRelayLocked(sess, via)
	}
}

// SetUpgradeCallbacks atomically updates the upgrade event callbacks, download
// authorizer, and release catalog used by Hub upgrade routes.
func (h *Hub) SetUpgradeCallbacks(cb UpgradeCallbacks) {
	h.mu.Lock()
	h.upgradeCB = cb
	h.mu.Unlock()
}

func (h *Hub) getUpgradeCallbacks() UpgradeCallbacks {
	h.mu.RLock()
	cb := h.upgradeCB
	h.mu.RUnlock()
	return cb
}

// ActiveTaskCount returns the number of currently tracked active command tasks
// on nodeID (used to guard Relay node upgrades when downstream nodes are busy).
func (h *Hub) ActiveTaskCount(nodeID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.nodeTasks[nodeID])
}

// RegisterRoutes registers the Hub's WSS, HTTPS long-polling, and signed
// Agent upgrade binary download routes on mux.
func (h *Hub) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/agent/ws", h.handleWS)
	mux.HandleFunc("GET /api/v1/agent/poll", h.handlePoll)
	mux.HandleFunc("POST /api/v1/agent/report", h.handleReport)
	mux.HandleFunc("GET /api/v1/agent/upgrades/{upgradeId}/binary", h.handleUpgradeDownload)
}

// Close shuts down the Hub's background sweeper, active connections, long-poll
// waiters, and pending execution grace timers.
func (h *Hub) Close() error {
	var wsConns []*wsSession
	var timers []*time.Timer

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	close(h.closedCh)

	for _, sess := range h.nodes {
		if sess.wsConn != nil {
			wsConns = append(wsConns, sess.wsConn)
			sess.wsConn = nil
		}
		for _, item := range sess.pollQueue {
			notifyOutbound(item.written, ErrHubClosed)
		}
		sess.pollQueue = nil
		for id, ch := range sess.pollWaiters {
			delete(sess.pollWaiters, id)
			close(ch)
		}
	}
	for _, task := range h.tasks {
		if task.graceTimer != nil {
			timers = append(timers, task.graceTimer)
			task.graceTimer = nil
		}
	}
	h.mu.Unlock()

	for _, t := range timers {
		t.Stop()
	}
	for _, conn := range wsConns {
		conn.close(websocket.StatusGoingAway, "hub shutting down")
	}

	h.cancel()
	h.wg.Wait()
	return nil
}

// GetNodeState returns a snapshot of a node's live Hub state, if known.
func (h *Hub) GetNodeState(nodeID string) (NodeState, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	sess, ok := h.nodes[nodeID]
	if !ok {
		return NodeState{}, false
	}
	return snapshotNodeSession(sess), true
}

// ListNodeStates returns snapshots of all nodes tracked in Hub memory.
func (h *Hub) ListNodeStates() []NodeState {
	h.mu.RLock()
	defer h.mu.RUnlock()

	out := make([]NodeState, 0, len(h.nodes))
	for _, sess := range h.nodes {
		out = append(out, snapshotNodeSession(sess))
	}
	return out
}

// DownstreamNodes returns the list of downstream node IDs currently routed
// through relayNodeID.
func (h *Hub) DownstreamNodes(relayNodeID string) []string {
	h.mu.RLock()
	defer h.mu.RUnlock()

	set := h.relayDownstream[relayNodeID]
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	return out
}

func snapshotNodeSession(sess *nodeSession) NodeState {
	var metricsCopy *protocol.HeartbeatPayload
	if sess.metrics != nil {
		cp := *sess.metrics
		if len(sess.metrics.RunningTasks) > 0 {
			cp.RunningTasks = append([]string(nil), sess.metrics.RunningTasks...)
		}
		metricsCopy = &cp
	}
	return NodeState{
		NodeID:          sess.nodeID,
		Status:          sess.status,
		Transport:       sess.transport,
		ConnectMode:     sess.connectMode,
		ViaRelayNodeID:  sess.viaRelayNodeID,
		RelayListenAddr: sess.relayListenAddr,
		LastHeartbeatAt: sess.lastHeartbeatAt,
		Metrics:         metricsCopy,
		Connected:       sess.wsConn != nil || (sess.transport == TransportLongPoll && sess.status == store.NodeStatusOnline),
		Revoked:         sess.revoked,
	}
}

// RevokeNode updates the node's stored secret_hash to RevokedSecretHash and
// immediately terminates any active WSS or long-polling sessions for nodeID.
func (h *Hub) RevokeNode(ctx context.Context, nodeID string) error {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return fmt.Errorf("revoke node: empty node_id: %w", ErrInvalidRequest)
	}

	var (
		oldConn        *wsSession
		events         []NodeStatusEvent
		affectedRelays []string
	)
	now := h.cfg.Now()

	// Serialize secret_hash revocation + in-memory revoked flag with
	// activateAuthenticatedNode under statusPersistMu (lock order: statusPersistMu -> h.mu).
	// Never hold h.mu across SQLite or network I/O.
	h.statusPersistMu.Lock()
	if err := h.store.Nodes().UpdateSecretHash(ctx, nodeID, RevokedSecretHash); err != nil {
		h.statusPersistMu.Unlock()
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("revoke node %q: %w", nodeID, ErrNodeNotFound)
		}
		return fmt.Errorf("revoke node %q update secret hash: %w", nodeID, err)
	}

	h.mu.Lock()
	sess := h.ensureNodeSessionLocked(nodeID)
	sess.revoked = true
	oldConn = sess.wsConn
	sess.wsConn = nil
	sess.transport = TransportNone

	// H-02: Before clearing pollQueue, hand any queued EXEC_CANCEL envelopes to
	// an active pollWaiter so long-poll agents receive cancel signals before
	// revocation drops the queue; fail any remaining undelivered waiters promptly.
	var pendingCancels []pollOutbound
	var droppedPoll []pollOutbound
	for _, item := range sess.pollQueue {
		if item.env != nil && item.env.Type == protocol.TypeExecCancel {
			pendingCancels = append(pendingCancels, item)
		} else {
			droppedPoll = append(droppedPoll, item)
		}
	}
	sess.pollQueue = nil

	deliveredCancelsToWaiter := false
	for id, ch := range sess.pollWaiters {
		delete(sess.pollWaiters, id)
		if len(pendingCancels) > 0 && !deliveredCancelsToWaiter {
			select {
			case ch <- pollWakeup{hasMessages: true, messages: pendingCancels}:
				deliveredCancelsToWaiter = true
				continue
			default:
			}
		}
		select {
		case ch <- pollWakeup{revoked: true}:
		default:
		}
	}
	if !deliveredCancelsToWaiter {
		droppedPoll = append(droppedPoll, pendingCancels...)
	}
	for _, item := range droppedPoll {
		notifyOutbound(item.written, ErrNodeRevoked)
	}

	targetStatus := h.offlineStatusForNodeLocked(sess)
	if sess.status != targetStatus {
		events = append(events, NodeStatusEvent{
			NodeID:         nodeID,
			OldStatus:      sess.status,
			NewStatus:      targetStatus,
			ViaRelayNodeID: sess.viaRelayNodeID,
			Reason:         "revoked",
			Timestamp:      now,
		})
		sess.status = targetStatus
	}

	h.startDisconnectGraceLocked(nodeID)

	downstreamEvents, relays := h.markDownstreamRelayLostLocked(nodeID, "relay_revoked", now)
	if len(h.relayDownstream[nodeID]) > 0 {
		affectedRelays = append(affectedRelays, nodeID)
	}
	affectedRelays = append(affectedRelays, relays...)
	events = append(events, downstreamEvents...)
	h.mu.Unlock()

	persistErr := h.persistNodeStatusLocked(ctx, nodeID)
	var relayPersistErr error
	if len(affectedRelays) > 0 {
		relayPersistErr = h.persistDownstreamRelayLostLocked(ctx, affectedRelays)
	}
	h.statusPersistMu.Unlock()

	if oldConn != nil {
		oldConn.close(websocket.StatusPolicyViolation, string(protocol.ErrCodeRevoked))
	}
	h.emitStatusEvents(events)

	if persistErr != nil && !errors.Is(persistErr, store.ErrNotFound) {
		return fmt.Errorf("revoke node %q persist status: %w", nodeID, persistErr)
	}
	if relayPersistErr != nil {
		return fmt.Errorf("revoke node %q persist relay_lost: %w", nodeID, relayPersistErr)
	}
	return nil
}

// lookupNodeAuthKey fetches the node record from SQLite and decodes its stored
// SHA-256 secret_hash into the 32-byte symmetric root key K (zero DB migration).
// Returns ErrNodeRevoked, ErrAuthFailed, or a wrapped store error.
func (h *Hub) lookupNodeAuthKey(ctx context.Context, nodeID string) (*store.Node, [protocol.AuthKeyBytes]byte, error) {
	var zero [protocol.AuthKeyBytes]byte
	nodeID = strings.TrimSpace(nodeID)
	if protocol.ValidateCanonicalField("node_id", nodeID) != nil {
		return nil, zero, ErrAuthFailed
	}

	node, err := h.store.Nodes().GetByID(ctx, nodeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, zero, ErrAuthFailed
		}
		return nil, zero, fmt.Errorf("lookup node %q: %w", nodeID, err)
	}

	if node.SecretHash == RevokedSecretHash {
		return nil, zero, ErrNodeRevoked
	}
	key, err := protocol.DecodeAuthKeyHex(node.SecretHash)
	if err != nil {
		return nil, zero, ErrAuthFailed
	}
	return node, key, nil
}

// activateAuthenticatedNode updates node metadata in SQLite and registers the
// active session (WSS or long-poll) in Hub memory.
func (h *Hub) activateAuthenticatedNode(
	ctx context.Context,
	node *store.Node,
	meta protocol.AgentMeta,
	transport TransportKind,
	wsConn *wsSession,
) error {
	var (
		superseded *wsSession
		events     []NodeStatusEvent
	)

	// Serialize DB revocation recheck + metadata update + in-memory registration
	// under statusPersistMu so RevokeNode cannot interleave and be resurrected.
	// Lock order is strictly statusPersistMu -> h.mu; h.mu is never held across I/O.
	h.statusPersistMu.Lock()
	now := h.cfg.Now()
	latest, err := h.store.Nodes().GetByID(ctx, node.ID)
	if err != nil {
		h.statusPersistMu.Unlock()
		return fmt.Errorf("recheck node %q: %w", node.ID, err)
	}
	if latest.SecretHash == RevokedSecretHash {
		h.statusPersistMu.Unlock()
		return ErrNodeRevoked
	}

	// Derive updated metadata from latest DB record (never touches secret_hash).
	updated := *latest
	updated.Status = store.NodeStatusOnline
	updated.LastHeartbeatAt = &now
	if meta.ConnectMode.Valid() {
		updated.ConnectMode = meta.ConnectMode
	}
	if meta.OSInfo != "" {
		updated.OSInfo = meta.OSInfo
	}
	if v := buildinfo.NormalizeVersion(meta.AgentVersion); v != "" {
		if v != latest.AgentVersion && strings.TrimSpace(meta.GitCommit) == "" {
			updated.AgentCommit = ""
		}
		updated.AgentVersion = v
	}
	if c := strings.TrimSpace(meta.GitCommit); c != "" {
		updated.AgentCommit = c
	}
	if osName := strings.ToLower(strings.TrimSpace(meta.OS)); osName != "" {
		updated.OSName = osName
	}
	if arch := strings.ToLower(strings.TrimSpace(meta.Arch)); arch != "" {
		updated.Arch = arch
	}
	updated.CapabilitiesJSON = encodeCapabilitiesJSON(meta.Capabilities)
	updated.SelfUpdateJSON = encodeSelfUpdateJSON(meta.SelfUpdate)
	if meta.InternalIP != "" {
		updated.InternalIP = meta.InternalIP
	}
	if meta.RelayListenAddr != "" {
		if err := ValidateRelayListenAddr(meta.RelayListenAddr); err != nil {
			h.cfg.Logger.Warn("SECURITY AUDIT: rejected invalid relay_listen_addr reported by agent; clearing persisted value",
				"audit_event", "invalid_agent_relay_listen_addr_cleared",
				"node_id", node.ID,
				"reported_relay_listen_addr", meta.RelayListenAddr,
				"err", err,
			)
			updated.RelayListenAddr = ""
		} else {
			updated.RelayListenAddr = meta.RelayListenAddr
		}
	} else if meta.ConnectMode.Valid() {
		updated.RelayListenAddr = ""
	}
	var candidateVia string
	if strings.TrimSpace(meta.ViaRelayNodeID) != "" {
		candidateVia = strings.TrimSpace(meta.ViaRelayNodeID)
	} else if meta.ConnectMode == protocol.ConnectModeDirect || meta.ConnectMode == protocol.ConnectModeProxy {
		updated.ViaRelayNodeID = nil
	} else if updated.ViaRelayNodeID != nil {
		candidateVia = strings.TrimSpace(*updated.ViaRelayNodeID)
	}
	if candidateVia != "" {
		validVia, rejectReason := h.validateViaRelayCandidate(ctx, node.ID, candidateVia)
		if rejectReason != "" {
			h.cfg.Logger.Warn("SECURITY AUDIT: rejected invalid via_relay_node_id reported by agent; clearing persisted value",
				"audit_event", "invalid_agent_via_relay_cleared",
				"node_id", node.ID,
				"reported_via_relay_node_id", candidateVia,
				"reason", rejectReason,
			)
			updated.ViaRelayNodeID = nil
		} else {
			via := validVia
			updated.ViaRelayNodeID = &via
		}
	}

	if err := h.store.Nodes().Update(ctx, &updated); err != nil {
		h.statusPersistMu.Unlock()
		return fmt.Errorf("update node %q on auth: %w", node.ID, err)
	}

	viaRelay := ""
	if updated.ViaRelayNodeID != nil {
		viaRelay = *updated.ViaRelayNodeID
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		h.statusPersistMu.Unlock()
		return ErrHubClosed
	}
	sess := h.ensureNodeSessionLocked(node.ID)
	sess.revoked = false
	oldStatus := sess.status
	sess.status = store.NodeStatusOnline
	sess.transport = transport
	sess.connectMode = updated.ConnectMode
	sess.relayListenAddr = updated.RelayListenAddr
	sess.lastHeartbeatAt = now
	sess.supportsUpgradeSigV2 = hasCapability(meta.Capabilities, protocol.CapUpgradeSigV2)
	if viaRelay != "" && h.wouldCreateRelayCycleLocked(node.ID, viaRelay) {
		h.cfg.Logger.Warn("SECURITY AUDIT: blocked in-memory relay cycle while activating node",
			"audit_event", "in_memory_relay_cycle_blocked",
			"node_id", node.ID,
			"via_relay_node_id", viaRelay,
		)
		viaRelay = ""
	}
	h.setNodeRelayLocked(sess, viaRelay)

	if sess.wsConn != nil && sess.wsConn != wsConn {
		superseded = sess.wsConn
	}
	if transport == TransportWSS {
		sess.wsConn = wsConn
		// Flush any queued long-poll envelopes directly into the new WSS session.
		if wsConn != nil && len(sess.pollQueue) > 0 {
			for _, item := range sess.pollQueue {
				if err := wsConn.enqueueWithAck(item.env, item.written); err != nil {
					notifyOutbound(item.written, err)
				}
			}
			sess.pollQueue = nil
		}
		// Wake any idle long-poll waiters so they exit cleanly.
		for id, ch := range sess.pollWaiters {
			delete(sess.pollWaiters, id)
			select {
			case ch <- pollWakeup{}:
			default:
			}
		}
	} else {
		sess.wsConn = nil
	}

	metaChanged := updated.AgentVersion != latest.AgentVersion ||
		updated.AgentCommit != latest.AgentCommit ||
		updated.OSName != latest.OSName ||
		updated.Arch != latest.Arch ||
		updated.CapabilitiesJSON != latest.CapabilitiesJSON ||
		updated.SelfUpdateJSON != latest.SelfUpdateJSON

	if oldStatus != store.NodeStatusOnline || metaChanged {
		var capsCopy []string
		if len(meta.Capabilities) > 0 {
			capsCopy = cleanCapabilities(meta.Capabilities)
		}
		var selfUpdateCopy *protocol.SelfUpdateCapability
		if meta.SelfUpdate != nil {
			cp := *meta.SelfUpdate
			selfUpdateCopy = &cp
		}
		events = append(events, NodeStatusEvent{
			NodeID:         node.ID,
			OldStatus:      oldStatus,
			NewStatus:      store.NodeStatusOnline,
			ViaRelayNodeID: viaRelay,
			Reason:         "authenticated",
			AgentVersion:   updated.AgentVersion,
			AgentCommit:    updated.AgentCommit,
			OSName:         updated.OSName,
			Arch:           updated.Arch,
			Capabilities:   capsCopy,
			SelfUpdate:     selfUpdateCopy,
			Timestamp:      now,
		})
	}
	h.mu.Unlock()
	h.statusPersistMu.Unlock()

	if superseded != nil {
		superseded.close(websocket.StatusNormalClosure, "superseded by new connection")
	}
	h.emitStatusEvents(events)
	if onAuth := h.getUpgradeCallbacks().OnNodeAuthenticated; onAuth != nil {
		onAuth(node.ID, meta)
	}
	return nil
}

// handleHeartbeat updates a node's liveness timestamp, metrics, status, and
// reconciles any active tasks waiting in disconnect grace period.
func (h *Hub) handleHeartbeat(ctx context.Context, nodeID string, hb protocol.HeartbeatPayload, transport TransportKind) error {
	now := h.cfg.Now()
	metricsBytes, err := json.Marshal(hb)
	if err != nil {
		return fmt.Errorf("marshal heartbeat metrics: %w", err)
	}
	metricsJSON := string(metricsBytes)

	var (
		events       []NodeStatusEvent
		lostTasks    []*activeTask
		targetStatus store.NodeStatus
	)

	h.mu.Lock()
	sess := h.ensureNodeSessionLocked(nodeID)
	if sess.revoked {
		h.mu.Unlock()
		return ErrNodeRevoked
	}

	sess.lastHeartbeatAt = now
	hbCopy := hb
	if len(hb.RunningTasks) > 0 {
		hbCopy.RunningTasks = append([]string(nil), hb.RunningTasks...)
	}
	sess.metrics = &hbCopy
	if transport == TransportLongPoll && sess.wsConn == nil {
		sess.transport = TransportLongPoll
	}

	// Preserve relay_lost if the upstream relay is still offline/relay_lost.
	if sess.status == store.NodeStatusRelayLost && h.isUpstreamRelayUnavailableLocked(sess) {
		targetStatus = store.NodeStatusRelayLost
	} else {
		targetStatus = store.NodeStatusOnline
	}

	if sess.status != targetStatus {
		events = append(events, NodeStatusEvent{
			NodeID:         nodeID,
			OldStatus:      sess.status,
			NewStatus:      targetStatus,
			ViaRelayNodeID: sess.viaRelayNodeID,
			Reason:         "heartbeat",
			Timestamp:      now,
		})
		sess.status = targetStatus
	}

	lostTasks = h.reconcileRunningTasksLocked(nodeID, hb.RunningTasks)
	h.mu.Unlock()

	// Persist heartbeat metrics and current status outside h.mu.
	h.statusPersistMu.Lock()
	h.mu.RLock()
	persistedStatus := targetStatus
	if s, ok := h.nodes[nodeID]; ok {
		persistedStatus = s.status
	}
	h.mu.RUnlock()
	err = h.store.Nodes().UpdateHeartbeat(ctx, nodeID, persistedStatus, metricsJSON, now)
	h.statusPersistMu.Unlock()

	h.finalizeLostTasks(lostTasks, now)
	h.emitStatusEvents(events)

	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("update heartbeat for %q: %w", nodeID, err)
	}
	return nil
}

// handleWSDisconnect transitions a node offline (or preserves relay_lost) when
// its active WebSocket connection closes.
func (h *Hub) handleWSDisconnect(nodeID string, conn *wsSession) {
	now := h.cfg.Now()
	var (
		events         []NodeStatusEvent
		affectedRelays []string
		changed        bool
	)

	h.mu.Lock()
	sess, ok := h.nodes[nodeID]
	if !ok || sess.wsConn != conn {
		// Already superseded by a newer connection or removed.
		h.mu.Unlock()
		return
	}
	sess.wsConn = nil
	sess.transport = TransportNone

	targetStatus := h.offlineStatusForNodeLocked(sess)
	if sess.status != targetStatus {
		events = append(events, NodeStatusEvent{
			NodeID:         nodeID,
			OldStatus:      sess.status,
			NewStatus:      targetStatus,
			ViaRelayNodeID: sess.viaRelayNodeID,
			Reason:         "disconnected",
			Timestamp:      now,
		})
		sess.status = targetStatus
		changed = true
	}

	h.startDisconnectGraceLocked(nodeID)

	downstreamEvents, relays := h.markDownstreamRelayLostLocked(nodeID, "relay_disconnected", now)
	if len(h.relayDownstream[nodeID]) > 0 {
		affectedRelays = append(affectedRelays, nodeID)
	}
	affectedRelays = append(affectedRelays, relays...)
	events = append(events, downstreamEvents...)
	h.mu.Unlock()

	dbCtx, cancel := context.WithTimeout(h.ctx, 5*time.Second)
	defer cancel()

	if changed {
		_ = h.persistNodeStatus(dbCtx, nodeID)
	}
	if len(affectedRelays) > 0 {
		_ = h.persistDownstreamRelayLost(dbCtx, affectedRelays)
	}
	h.emitStatusEvents(events)
}

func (h *Hub) sweepLoop() {
	defer h.wg.Done()

	ticker := time.NewTicker(h.cfg.SweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-h.ctx.Done():
			return
		case <-ticker.C:
			h.sweepOnce()
		}
	}
}

func (h *Hub) sweepOnce() {
	now := h.cfg.Now()
	if h.replayCache != nil {
		h.replayCache.Sweep(now)
	}
	type expiredNode struct {
		nodeID         string
		wsConn         *wsSession
		affectedRelays []string
	}

	var (
		expired []expiredNode
		events  []NodeStatusEvent
	)

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}

	// Pass 1: find all online nodes whose heartbeat has timed out.
	var timedOutIDs []string
	for id, sess := range h.nodes {
		if sess.status != store.NodeStatusOnline {
			continue
		}
		if sess.lastHeartbeatAt.IsZero() {
			continue
		}
		if now.Sub(sess.lastHeartbeatAt) > h.cfg.OfflineTimeout {
			timedOutIDs = append(timedOutIDs, id)
		}
	}

	// Pass 2: mark timed-out relay nodes first so downstream nodes that timed out
	// in the same sweep receive relay_lost rather than offline.
	processTimeout := func(id string) {
		sess := h.nodes[id]
		if sess == nil || sess.status != store.NodeStatusOnline {
			return
		}
		wsConn := sess.wsConn
		sess.wsConn = nil
		sess.transport = TransportNone

		targetStatus := h.offlineStatusForNodeLocked(sess)
		events = append(events, NodeStatusEvent{
			NodeID:         id,
			OldStatus:      sess.status,
			NewStatus:      targetStatus,
			ViaRelayNodeID: sess.viaRelayNodeID,
			Reason:         "heartbeat_timeout",
			Timestamp:      now,
		})
		sess.status = targetStatus

		h.startDisconnectGraceLocked(id)

		downstreamEvents, relays := h.markDownstreamRelayLostLocked(id, "relay_heartbeat_timeout", now)
		var affectedRelays []string
		if len(h.relayDownstream[id]) > 0 {
			affectedRelays = append(affectedRelays, id)
		}
		affectedRelays = append(affectedRelays, relays...)
		events = append(events, downstreamEvents...)

		expired = append(expired, expiredNode{
			nodeID:         id,
			wsConn:         wsConn,
			affectedRelays: affectedRelays,
		})
	}

	// Process relays first, then remaining nodes.
	for _, id := range timedOutIDs {
		if len(h.relayDownstream[id]) > 0 {
			processTimeout(id)
		}
	}
	for _, id := range timedOutIDs {
		processTimeout(id)
	}
	h.mu.Unlock()

	if len(expired) == 0 && len(events) == 0 {
		return
	}

	dbCtx, cancel := context.WithTimeout(h.ctx, 5*time.Second)
	defer cancel()

	for _, ex := range expired {
		if ex.wsConn != nil {
			ex.wsConn.close(websocket.StatusGoingAway, "heartbeat timeout")
		}
		_ = h.persistNodeStatus(dbCtx, ex.nodeID)
		if len(ex.affectedRelays) > 0 {
			_ = h.persistDownstreamRelayLost(dbCtx, ex.affectedRelays)
		}
	}

	h.emitStatusEvents(events)
}

func (h *Hub) ensureNodeSessionLocked(nodeID string) *nodeSession {
	sess, ok := h.nodes[nodeID]
	if !ok {
		sess = &nodeSession{
			nodeID:      nodeID,
			status:      store.NodeStatusOffline,
			pollWaiters: make(map[uint64]chan pollWakeup),
		}
		h.nodes[nodeID] = sess
	}
	return sess
}

func (h *Hub) setNodeRelayLocked(sess *nodeSession, newRelayID string) {
	if sess.viaRelayNodeID == newRelayID {
		if newRelayID != "" {
			if h.relayDownstream[newRelayID] == nil {
				h.relayDownstream[newRelayID] = make(map[string]struct{})
			}
			h.relayDownstream[newRelayID][sess.nodeID] = struct{}{}
		}
		return
	}
	if sess.viaRelayNodeID != "" {
		if set := h.relayDownstream[sess.viaRelayNodeID]; set != nil {
			delete(set, sess.nodeID)
			if len(set) == 0 {
				delete(h.relayDownstream, sess.viaRelayNodeID)
			}
		}
	}
	sess.viaRelayNodeID = newRelayID
	if newRelayID != "" {
		if h.relayDownstream[newRelayID] == nil {
			h.relayDownstream[newRelayID] = make(map[string]struct{})
		}
		h.relayDownstream[newRelayID][sess.nodeID] = struct{}{}
	}
}

// isUpstreamRelayUnavailableLocked reports whether sess has an upstream relay
// that is currently offline, relay_lost, or revoked.
func (h *Hub) isUpstreamRelayUnavailableLocked(sess *nodeSession) bool {
	if sess.viaRelayNodeID == "" {
		return false
	}
	relay, ok := h.nodes[sess.viaRelayNodeID]
	if !ok {
		return false
	}
	return relay.revoked || relay.status == store.NodeStatusOffline || relay.status == store.NodeStatusRelayLost
}

// offlineStatusForNodeLocked computes the correct non-online status for sess,
// guarding against overwriting relay_lost with offline when the upstream relay
// is unavailable.
func (h *Hub) offlineStatusForNodeLocked(sess *nodeSession) store.NodeStatus {
	if sess.status == store.NodeStatusRelayLost && sess.viaRelayNodeID != "" {
		if h.isUpstreamRelayUnavailableLocked(sess) {
			return store.NodeStatusRelayLost
		}
	}
	if h.isUpstreamRelayUnavailableLocked(sess) {
		return store.NodeStatusRelayLost
	}
	return store.NodeStatusOffline
}

func (h *Hub) validateViaRelayCandidate(ctx context.Context, nodeID, candidate string) (string, string) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return "", ""
	}
	if candidate == nodeID {
		return "", "self_loop"
	}

	target, err := h.store.Nodes().GetByID(ctx, candidate)
	if err != nil {
		return "", "target_not_found"
	}
	if target.SecretHash == RevokedSecretHash {
		return "", "target_revoked"
	}
	if strings.TrimSpace(target.RelayListenAddr) == "" || ValidateRelayListenAddr(target.RelayListenAddr) != nil {
		return "", "target_not_relay"
	}

	visited := map[string]struct{}{
		nodeID:    {},
		candidate: {},
	}
	cur := target
	for depth := 0; depth < maxRelayTopologyDepth; depth++ {
		if cur.ViaRelayNodeID == nil {
			return candidate, ""
		}
		nextID := strings.TrimSpace(*cur.ViaRelayNodeID)
		if nextID == "" {
			return candidate, ""
		}
		if _, seen := visited[nextID]; seen {
			return "", "cycle_detected"
		}
		visited[nextID] = struct{}{}
		nextNode, nerr := h.store.Nodes().GetByID(ctx, nextID)
		if nerr != nil {
			return "", "broken_upstream_chain"
		}
		cur = nextNode
	}
	return "", "chain_depth_exceeded"
}

func (h *Hub) validateViaRelayInMemoryLocked(nodeID, candidate string) string {
	if candidate == "" {
		return ""
	}
	if candidate == nodeID {
		return "self_loop"
	}
	target, ok := h.nodes[candidate]
	if !ok {
		return "target_not_found"
	}
	if target.revoked {
		return "target_revoked"
	}
	if strings.TrimSpace(target.relayListenAddr) == "" || ValidateRelayListenAddr(target.relayListenAddr) != nil {
		return "target_not_relay"
	}
	if h.wouldCreateRelayCycleLocked(nodeID, candidate) {
		return "cycle_detected"
	}
	return ""
}

func (h *Hub) wouldCreateRelayCycleLocked(nodeID, candidate string) bool {
	if candidate == "" {
		return false
	}
	if candidate == nodeID {
		return true
	}
	visited := map[string]struct{}{
		nodeID:    {},
		candidate: {},
	}
	curID := candidate
	for depth := 0; depth < maxRelayTopologyDepth; depth++ {
		sess, ok := h.nodes[curID]
		if !ok || sess.viaRelayNodeID == "" {
			return false
		}
		nextID := sess.viaRelayNodeID
		if _, seen := visited[nextID]; seen {
			return true
		}
		visited[nextID] = struct{}{}
		curID = nextID
	}
	return true
}

func (h *Hub) markDownstreamRelayLostLocked(relayID, reason string, now time.Time) ([]NodeStatusEvent, []string) {
	if len(h.relayDownstream[relayID]) == 0 {
		return nil, nil
	}

	type relayHop struct {
		relayID string
		depth   int
	}

	queue := []relayHop{{relayID: relayID, depth: 0}}
	visitedRelays := map[string]struct{}{relayID: {}}
	visitedDownstream := map[string]struct{}{relayID: {}}

	var events []NodeStatusEvent
	var subRelays []string

	for len(queue) > 0 {
		hop := queue[0]
		queue = queue[1:]

		if hop.depth >= maxRelayTopologyDepth {
			h.cfg.Logger.Warn("SECURITY AUDIT: relay_lost downstream traversal hit max depth cap; stopping",
				"audit_event", "relay_downstream_depth_capped",
				"root_relay_id", relayID,
				"current_relay_id", hop.relayID,
				"depth", hop.depth,
			)
			continue
		}

		downstream := h.relayDownstream[hop.relayID]
		for downID := range downstream {
			if _, seen := visitedDownstream[downID]; seen {
				h.cfg.Logger.Warn("SECURITY AUDIT: cycle detected during relay_lost downstream traversal; skipping edge",
					"audit_event", "relay_downstream_cycle_skipped",
					"root_relay_id", relayID,
					"from_relay_id", hop.relayID,
					"downstream_id", downID,
				)
				continue
			}
			visitedDownstream[downID] = struct{}{}

			downSess, ok := h.nodes[downID]
			if !ok {
				continue
			}
			if downSess.status != store.NodeStatusRelayLost {
				events = append(events, NodeStatusEvent{
					NodeID:         downID,
					OldStatus:      downSess.status,
					NewStatus:      store.NodeStatusRelayLost,
					ViaRelayNodeID: hop.relayID,
					Reason:         reason,
					Timestamp:      now,
				})
				downSess.status = store.NodeStatusRelayLost
			}
			if len(h.relayDownstream[downID]) > 0 {
				if _, seenRelay := visitedRelays[downID]; !seenRelay {
					visitedRelays[downID] = struct{}{}
					subRelays = append(subRelays, downID)
					queue = append(queue, relayHop{relayID: downID, depth: hop.depth + 1})
				}
			}
		}
	}
	return events, subRelays
}

func (h *Hub) persistNodeStatus(ctx context.Context, nodeID string) error {
	h.statusPersistMu.Lock()
	defer h.statusPersistMu.Unlock()
	return h.persistNodeStatusLocked(ctx, nodeID)
}

func (h *Hub) persistNodeStatusLocked(ctx context.Context, nodeID string) error {
	h.mu.RLock()
	sess, ok := h.nodes[nodeID]
	if !ok {
		h.mu.RUnlock()
		return nil
	}
	status := sess.status
	h.mu.RUnlock()

	node, err := h.store.Nodes().GetByID(ctx, nodeID)
	if err != nil {
		return err
	}
	if node.Status == status {
		return nil
	}
	node.Status = status
	return h.store.Nodes().Update(ctx, node)
}

func (h *Hub) persistDownstreamRelayLost(ctx context.Context, relayIDs []string) error {
	h.statusPersistMu.Lock()
	defer h.statusPersistMu.Unlock()
	return h.persistDownstreamRelayLostLocked(ctx, relayIDs)
}

func (h *Hub) persistDownstreamRelayLostLocked(ctx context.Context, relayIDs []string) error {
	for _, relayID := range relayIDs {
		if relayID == "" {
			continue
		}
		// Re-check under h.mu.RLock() that the relay is still unavailable so a
		// lagging write can never clobber a relay & downstream that reconnected.
		h.mu.RLock()
		relay, ok := h.nodes[relayID]
		stillUnavailable := ok && (relay.revoked || relay.status == store.NodeStatusOffline || relay.status == store.NodeStatusRelayLost)
		h.mu.RUnlock()
		if !stillUnavailable {
			continue
		}
		if _, err := h.store.Nodes().UpdateStatusByRelay(ctx, relayID, store.NodeStatusRelayLost); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hub) emitStatusEvents(events []NodeStatusEvent) {
	if h.cfg.OnNodeStatus == nil || len(events) == 0 {
		return
	}
	for _, ev := range events {
		h.cfg.OnNodeStatus(ev)
	}
}

func (h *Hub) heartbeatIntervalSec() int {
	sec := int(h.cfg.HeartbeatInterval / time.Second)
	return sec
}

func cleanCapabilities(caps []string) []string {
	if len(caps) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(caps))
	cleaned := make([]string, 0, len(caps))
	for _, raw := range caps {
		c := strings.TrimSpace(raw)
		if c == "" {
			continue
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		cleaned = append(cleaned, c)
	}
	if len(cleaned) == 0 {
		return nil
	}
	return cleaned
}

func encodeCapabilitiesJSON(caps []string) string {
	cleaned := cleanCapabilities(caps)
	if len(cleaned) == 0 {
		return "[]"
	}
	b, err := json.Marshal(cleaned)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func hasCapability(caps []string, target string) bool {
	for _, raw := range caps {
		if strings.TrimSpace(raw) == target {
			return true
		}
	}
	return false
}

func hasCapabilityJSON(rawJSON, target string) bool {
	if strings.TrimSpace(rawJSON) == "" {
		return false
	}
	var caps []string
	if err := json.Unmarshal([]byte(rawJSON), &caps); err != nil {
		return false
	}
	return hasCapability(caps, target)
}

func encodeSelfUpdateJSON(cap *protocol.SelfUpdateCapability) string {
	if cap == nil {
		return "{}"
	}
	b, err := json.Marshal(cap)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func newMessageID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("msg_%d", time.Now().UnixNano())
	}
	return "msg_" + hex.EncodeToString(b[:])
}
