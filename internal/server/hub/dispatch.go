package hub

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type activeTask struct {
	taskID        string
	nodeID        string
	startedAt     time.Time
	handler       TaskHandler
	doneCh        chan TaskResult
	disconnected  bool
	disconnectSeq uint64
	graceTimer    *time.Timer
}

// DispatchCommand sends an EXEC_REQ to nodeID and tracks its streaming output
// and terminal status (including the 15s disconnect grace period).
func (h *Hub) DispatchCommand(
	ctx context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	handler TaskHandler,
) (*TaskHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" || strings.TrimSpace(req.Command) == "" {
		return nil, fmt.Errorf("dispatch command: missing node_id or command: %w", ErrInvalidRequest)
	}
	if err := protocol.ValidateCanonicalField("node_id", nodeID); err != nil {
		return nil, fmt.Errorf("dispatch command: %v: %w", err, ErrInvalidRequest)
	}
	if strings.TrimSpace(req.TaskID) == "" {
		req.TaskID = "task_" + strings.TrimPrefix(newMessageID(), "msg_")
	} else {
		req.TaskID = strings.TrimSpace(req.TaskID)
	}
	if err := protocol.ValidateCanonicalField("task_id", req.TaskID); err != nil {
		return nil, fmt.Errorf("dispatch command: %v: %w", err, ErrInvalidRequest)
	}
	req.TimeoutSec = req.EffectiveTimeoutSec()
	req.MaxOutputBytes = req.EffectiveMaxOutputBytes()

	now := h.cfg.Now()
	nonce, err := protocol.GenerateNonceHex()
	if err != nil {
		return nil, fmt.Errorf("generate EXEC_REQ nonce: %w", err)
	}
	req.IssuedAt = now.UnixMilli()
	req.Nonce = nonce
	sig, err := protocol.SignExecReq(h.signingPrivKey, nodeID, req)
	if err != nil {
		return nil, fmt.Errorf("sign EXEC_REQ: %w", err)
	}
	req.ServerSig = sig

	env, err := protocol.NewEnvelope(newMessageID(), protocol.TypeExecReq, now.UnixMilli(), req)
	if err != nil {
		return nil, fmt.Errorf("build EXEC_REQ envelope: %w", err)
	}

	doneCh := make(chan TaskResult, 1)
	task := &activeTask{
		taskID:    req.TaskID,
		nodeID:    nodeID,
		startedAt: now,
		handler:   handler,
		doneCh:    doneCh,
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrHubClosed
	}
	if _, exists := h.tasks[req.TaskID]; exists {
		h.mu.Unlock()
		return nil, fmt.Errorf("dispatch command %q: %w", req.TaskID, ErrTaskExists)
	}
	sess, ok := h.nodes[nodeID]
	if !ok {
		h.mu.Unlock()
		return nil, fmt.Errorf("dispatch command to %q: %w", nodeID, ErrNodeOffline)
	}
	if sess.revoked {
		h.mu.Unlock()
		return nil, fmt.Errorf("dispatch command to %q: %w", nodeID, ErrNodeRevoked)
	}
	if sess.status != store.NodeStatusOnline || (sess.wsConn == nil && sess.transport != TransportLongPoll) {
		h.mu.Unlock()
		return nil, fmt.Errorf("dispatch command to %q: %w", nodeID, ErrNodeOffline)
	}

	if err := h.enqueueOutboundLocked(sess, env); err != nil {
		h.mu.Unlock()
		return nil, fmt.Errorf("enqueue EXEC_REQ to %q: %w", nodeID, err)
	}

	h.tasks[req.TaskID] = task
	if h.nodeTasks[nodeID] == nil {
		h.nodeTasks[nodeID] = make(map[string]*activeTask)
	}
	h.nodeTasks[nodeID][req.TaskID] = task
	h.mu.Unlock()

	return &TaskHandle{
		TaskID: req.TaskID,
		NodeID: nodeID,
		doneCh: doneCh,
	}, nil
}

const defaultCancelWriteTimeout = 2 * time.Second

// CancelCommand sends an EXEC_CANCEL envelope to nodeID for taskID and waits
// (bounded by ctx and at most 2s) for actual transport write confirmation.
func (h *Hub) CancelCommand(ctx context.Context, nodeID, taskID string) error {
	return h.CancelCommandAndWait(ctx, nodeID, taskID)
}

// CancelCommandAndWait sends an EXEC_CANCEL envelope to nodeID for taskID and
// waits (strictly outside h.mu, bounded by ctx and at most 2s) until:
//   - WSS: wsWriteLoop completes sess.conn.Write(...) (returns error if closed/failed/timed out);
//   - Long-Poll: an active poll handler writes & flushes the HTTP response containing
//     EXEC_CANCEL (returns ErrCancelUndelivered if no waiter receives it before timeout).
func (h *Hub) CancelCommandAndWait(ctx context.Context, nodeID, taskID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	nodeID = strings.TrimSpace(nodeID)
	taskID = strings.TrimSpace(taskID)
	if nodeID == "" || taskID == "" {
		return fmt.Errorf("cancel command: missing node_id or task_id: %w", ErrInvalidRequest)
	}
	if err := protocol.ValidateCanonicalField("node_id", nodeID); err != nil {
		return fmt.Errorf("cancel command: %v: %w", err, ErrInvalidRequest)
	}
	if err := protocol.ValidateCanonicalField("task_id", taskID); err != nil {
		return fmt.Errorf("cancel command: %v: %w", err, ErrInvalidRequest)
	}

	now := h.cfg.Now()
	nonce, err := protocol.GenerateNonceHex()
	if err != nil {
		return fmt.Errorf("generate EXEC_CANCEL nonce: %w", err)
	}
	cancelPayload := protocol.ExecCancelPayload{
		TaskID:   taskID,
		IssuedAt: now.UnixMilli(),
		Nonce:    nonce,
	}
	sig, err := protocol.SignExecCancel(h.signingPrivKey, nodeID, cancelPayload)
	if err != nil {
		return fmt.Errorf("sign EXEC_CANCEL: %w", err)
	}
	cancelPayload.ServerSig = sig

	env, err := protocol.NewEnvelope(newMessageID(), protocol.TypeExecCancel, now.UnixMilli(), cancelPayload)
	if err != nil {
		return fmt.Errorf("build EXEC_CANCEL envelope: %w", err)
	}

	waitCtx := ctx
	var waitCancel context.CancelFunc
	if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > defaultCancelWriteTimeout {
		waitCtx, waitCancel = context.WithTimeout(ctx, defaultCancelWriteTimeout)
		defer waitCancel()
	}

	written := make(chan error, 1)
	var wsConn *wsSession

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return ErrHubClosed
	}
	sess, ok := h.nodes[nodeID]
	if !ok {
		h.mu.Unlock()
		return fmt.Errorf("cancel command on %q: %w", nodeID, ErrNodeOffline)
	}
	if sess.revoked {
		h.mu.Unlock()
		return fmt.Errorf("cancel command on %q: %w", nodeID, ErrNodeRevoked)
	}
	if sess.status != store.NodeStatusOnline || (sess.wsConn == nil && sess.transport != TransportLongPoll) {
		h.mu.Unlock()
		return fmt.Errorf("cancel command on %q: %w", nodeID, ErrNodeOffline)
	}

	if sess.wsConn != nil {
		wsConn = sess.wsConn
		err = wsConn.enqueueWithAck(env, written)
		h.mu.Unlock()
		if err != nil {
			return fmt.Errorf("enqueue EXEC_CANCEL to %q: %w", nodeID, err)
		}

		select {
		case wErr := <-written:
			if wErr != nil {
				return fmt.Errorf("write EXEC_CANCEL to %q: %w", nodeID, wErr)
			}
			return nil
		case <-wsConn.done:
			// Check if wsWriteLoop already finished writing right before close.
			select {
			case wErr := <-written:
				if wErr != nil {
					return fmt.Errorf("write EXEC_CANCEL to %q: %w", nodeID, wErr)
				}
				return nil
			default:
				return fmt.Errorf("write EXEC_CANCEL to %q: %w", nodeID, ErrNodeOffline)
			}
		case <-h.closedCh:
			return ErrHubClosed
		case <-waitCtx.Done():
			return fmt.Errorf("wait EXEC_CANCEL write to %q: %w: %w", nodeID, ErrCancelUndelivered, waitCtx.Err())
		}
	}

	// Long-Poll transport: enqueue with confirmation channel, wake active waiters,
	// release h.mu, and wait for actual HTTP write completion.
	if len(sess.pollQueue) >= h.cfg.MaxPollQueueSize {
		h.mu.Unlock()
		return fmt.Errorf("enqueue EXEC_CANCEL to %q: %w", nodeID, ErrSendQueueFull)
	}
	sess.pollQueue = append(sess.pollQueue, pollOutbound{env: env, written: written})
	for _, ch := range sess.pollWaiters {
		select {
		case ch <- pollWakeup{hasMessages: true}:
		default:
		}
	}
	h.mu.Unlock()

	select {
	case wErr := <-written:
		if wErr != nil {
			return fmt.Errorf("deliver EXEC_CANCEL to long-poll node %q: %w", nodeID, wErr)
		}
		return nil
	case <-h.closedCh:
		return ErrHubClosed
	case <-waitCtx.Done():
		// Remove undelivered frame from pollQueue if no poll handler drained it yet.
		h.mu.Lock()
		if curSess, exists := h.nodes[nodeID]; exists {
			for i := range curSess.pollQueue {
				if curSess.pollQueue[i].written == written {
					curSess.pollQueue = append(curSess.pollQueue[:i], curSess.pollQueue[i+1:]...)
					break
				}
			}
		}
		h.mu.Unlock()
		select {
		case wErr := <-written:
			if wErr != nil {
				return fmt.Errorf("deliver EXEC_CANCEL to long-poll node %q: %w", nodeID, wErr)
			}
			return nil
		default:
			return fmt.Errorf("deliver EXEC_CANCEL to long-poll node %q: %w: %w", nodeID, ErrCancelUndelivered, waitCtx.Err())
		}
	}
}

// DispatchUpgrade signs req with the Hub's Ed25519 private key and enqueues an
// UPGRADE_REQ envelope for nodeID over WSS or LongPoll.
func (h *Hub) DispatchUpgrade(ctx context.Context, nodeID string, req protocol.UpgradeReqPayload) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	nodeID = strings.TrimSpace(nodeID)
	req.UpgradeID = strings.TrimSpace(req.UpgradeID)
	if err := protocol.ValidateCanonicalField("node_id", nodeID); err != nil {
		return fmt.Errorf("dispatch upgrade: %v: %w", err, ErrInvalidRequest)
	}
	if err := protocol.ValidateUpgradeID(req.UpgradeID); err != nil {
		return fmt.Errorf("dispatch upgrade: %v: %w", err, ErrInvalidRequest)
	}
	if req.DownloadPath == "" {
		req.DownloadPath = protocol.ExpectedUpgradeDownloadPath(req.UpgradeID)
	}
	req.BusyPolicy = req.EffectiveBusyPolicy()
	req.DrainTimeoutSec = req.EffectiveDrainTimeoutSec()

	now := h.cfg.Now()
	nowMs := now.UnixMilli()
	if req.IssuedAt <= 0 {
		req.IssuedAt = nowMs
	}
	if req.ExpiresAt <= 0 {
		req.ExpiresAt = req.IssuedAt + int64(protocol.DefaultUpgradeExpireSec)*1000
	}
	if req.ExpiresAt-req.IssuedAt > int64(protocol.MaxUpgradeExpireSec)*1000 {
		req.ExpiresAt = req.IssuedAt + int64(protocol.MaxUpgradeExpireSec)*1000
	}

	nonce, err := protocol.GenerateNonceHex()
	if err != nil {
		return fmt.Errorf("generate UPGRADE_REQ nonce: %w", err)
	}
	req.Nonce = nonce

	// Inspect target node capability before signing so v2 Agents strictly receive
	// apis-upgrade-v2 (covering BusyPolicy & DrainTimeoutSec), while legacy v1.6.0
	// Agents without CapUpgradeSigV2 receive a logged v1 fallback for smooth rollout.
	h.mu.RLock()
	if h.closed {
		h.mu.RUnlock()
		return ErrHubClosed
	}
	sessSnap, ok := h.nodes[nodeID]
	if !ok {
		h.mu.RUnlock()
		return fmt.Errorf("dispatch upgrade to %q: %w", nodeID, ErrNodeOffline)
	}
	if sessSnap.revoked {
		h.mu.RUnlock()
		return fmt.Errorf("dispatch upgrade to %q: %w", nodeID, ErrNodeRevoked)
	}
	if sessSnap.status != store.NodeStatusOnline || (sessSnap.wsConn == nil && sessSnap.transport != TransportLongPoll) {
		h.mu.RUnlock()
		return fmt.Errorf("dispatch upgrade to %q: %w", nodeID, ErrNodeOffline)
	}
	useV2 := sessSnap.supportsUpgradeSigV2
	h.mu.RUnlock()

	signAndWrap := func(v2 bool) (*protocol.Envelope, error) {
		r := req
		var sig string
		var serr error
		if v2 {
			sig, serr = protocol.SignUpgradeReq(h.signingPrivKey, nodeID, r)
		} else {
			if h.cfg.DisableLegacyUpgradeSigV1 {
				h.cfg.Logger.Warn("blocked legacy apis-upgrade-v1 signature fallback because strict v2 mode is enabled (APIS_ALLOW_LEGACY_UPGRADE_SIG_V1=false)",
					"audit_event", "upgrade_req_legacy_v1_sig_rejected",
					"node_id", nodeID,
					"upgrade_id", r.UpgradeID,
				)
				return nil, fmt.Errorf("dispatch upgrade to %q: %w", nodeID, ErrLegacyUpgradeSigDisabled)
			}
			h.cfg.Logger.Warn("dispatching legacy apis-upgrade-v1 signature for pre-v2 agent; set APIS_ALLOW_LEGACY_UPGRADE_SIG_V1=false after upgrading all legacy agents to disable v1 fallback",
				"audit_event", "upgrade_req_legacy_v1_sig_fallback",
				"node_id", nodeID,
				"upgrade_id", r.UpgradeID,
			)
			sig, serr = protocol.SignUpgradeReqV1(h.signingPrivKey, nodeID, r)
		}
		if serr != nil {
			return nil, fmt.Errorf("sign UPGRADE_REQ: %w", serr)
		}
		r.ServerSig = sig
		env, eerr := protocol.NewEnvelope(newMessageID(), protocol.TypeUpgradeReq, nowMs, r)
		if eerr != nil {
			return nil, fmt.Errorf("build UPGRADE_REQ envelope: %w", eerr)
		}
		return env, nil
	}

	env, err := signAndWrap(useV2)
	if err != nil {
		return err
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return ErrHubClosed
	}
	sess, ok := h.nodes[nodeID]
	if !ok {
		h.mu.Unlock()
		return fmt.Errorf("dispatch upgrade to %q: %w", nodeID, ErrNodeOffline)
	}
	if sess.revoked {
		h.mu.Unlock()
		return fmt.Errorf("dispatch upgrade to %q: %w", nodeID, ErrNodeRevoked)
	}
	if sess.status != store.NodeStatusOnline || (sess.wsConn == nil && sess.transport != TransportLongPoll) {
		h.mu.Unlock()
		return fmt.Errorf("dispatch upgrade to %q: %w", nodeID, ErrNodeOffline)
	}
	if sess.supportsUpgradeSigV2 != useV2 {
		useV2 = sess.supportsUpgradeSigV2
		h.mu.Unlock()
		env, err = signAndWrap(useV2)
		if err != nil {
			return err
		}
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return ErrHubClosed
		}
		sess, ok = h.nodes[nodeID]
		if !ok || sess.revoked || sess.status != store.NodeStatusOnline || (sess.wsConn == nil && sess.transport != TransportLongPoll) {
			h.mu.Unlock()
			return fmt.Errorf("dispatch upgrade to %q: %w", nodeID, ErrNodeOffline)
		}
	}
	err = h.enqueueOutboundLocked(sess, env)
	h.mu.Unlock()
	if err != nil {
		return fmt.Errorf("enqueue UPGRADE_REQ to %q: %w", nodeID, err)
	}
	return nil
}

// CancelUpgrade signs and enqueues an UPGRADE_CANCEL envelope for nodeID.
func (h *Hub) CancelUpgrade(ctx context.Context, nodeID, upgradeID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	nodeID = strings.TrimSpace(nodeID)
	upgradeID = strings.TrimSpace(upgradeID)
	if err := protocol.ValidateCanonicalField("node_id", nodeID); err != nil {
		return fmt.Errorf("cancel upgrade: %v: %w", err, ErrInvalidRequest)
	}
	if err := protocol.ValidateUpgradeID(upgradeID); err != nil {
		return fmt.Errorf("cancel upgrade: %v: %w", err, ErrInvalidRequest)
	}

	now := h.cfg.Now()
	nonce, err := protocol.GenerateNonceHex()
	if err != nil {
		return fmt.Errorf("generate UPGRADE_CANCEL nonce: %w", err)
	}
	payload := protocol.UpgradeCancelPayload{
		UpgradeID: upgradeID,
		IssuedAt:  now.UnixMilli(),
		Nonce:     nonce,
	}
	sig, err := protocol.SignUpgradeCancel(h.signingPrivKey, nodeID, payload)
	if err != nil {
		return fmt.Errorf("sign UPGRADE_CANCEL: %w", err)
	}
	payload.ServerSig = sig

	env, err := protocol.NewEnvelope(newMessageID(), protocol.TypeUpgradeCancel, now.UnixMilli(), payload)
	if err != nil {
		return fmt.Errorf("build UPGRADE_CANCEL envelope: %w", err)
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return ErrHubClosed
	}
	sess, ok := h.nodes[nodeID]
	if !ok {
		h.mu.Unlock()
		return fmt.Errorf("cancel upgrade on %q: %w", nodeID, ErrNodeOffline)
	}
	if sess.revoked {
		h.mu.Unlock()
		return fmt.Errorf("cancel upgrade on %q: %w", nodeID, ErrNodeRevoked)
	}
	if sess.status != store.NodeStatusOnline || (sess.wsConn == nil && sess.transport != TransportLongPoll) {
		h.mu.Unlock()
		return fmt.Errorf("cancel upgrade on %q: %w", nodeID, ErrNodeOffline)
	}
	err = h.enqueueOutboundLocked(sess, env)
	h.mu.Unlock()
	if err != nil {
		return fmt.Errorf("enqueue UPGRADE_CANCEL to %q: %w", nodeID, err)
	}
	return nil
}

func (h *Hub) handleUpgradeStatus(nodeID string, status protocol.UpgradeStatusPayload) {
	if !status.Stage.Valid() || strings.TrimSpace(status.UpgradeID) == "" {
		return
	}
	if cb := h.getUpgradeCallbacks().OnUpgradeStatus; cb != nil {
		cb(nodeID, status)
	}
}

func (h *Hub) enqueueOutboundLocked(sess *nodeSession, env *protocol.Envelope) error {
	if sess.wsConn != nil {
		return sess.wsConn.enqueue(env)
	}
	if len(sess.pollQueue) >= h.cfg.MaxPollQueueSize {
		return ErrSendQueueFull
	}
	sess.pollQueue = append(sess.pollQueue, pollOutbound{env: env})
	for _, ch := range sess.pollWaiters {
		select {
		case ch <- pollWakeup{hasMessages: true}:
		default:
		}
	}
	return nil
}

func (h *Hub) handleExecStream(nodeID string, stream protocol.ExecStreamPayload) {
	var onStream func(protocol.ExecStreamPayload)

	h.mu.Lock()
	task, ok := h.tasks[stream.TaskID]
	if !ok || task.nodeID != nodeID {
		h.mu.Unlock()
		return
	}
	if task.disconnected {
		if task.graceTimer != nil {
			task.graceTimer.Stop()
			task.graceTimer = nil
		}
		task.disconnected = false
	}
	onStream = task.handler.OnStream
	h.mu.Unlock()

	if onStream != nil {
		onStream(stream)
	}
}

func (h *Hub) handleExecDone(nodeID string, done protocol.ExecDonePayload) {
	var (
		task *activeTask
		ok   bool
	)

	h.mu.Lock()
	task, ok = h.tasks[done.TaskID]
	if !ok || task.nodeID != nodeID {
		h.mu.Unlock()
		return
	}
	if task.graceTimer != nil {
		task.graceTimer.Stop()
		task.graceTimer = nil
	}
	h.removeTaskLocked(task)
	h.mu.Unlock()

	res := TaskResult{
		TaskID:     done.TaskID,
		NodeID:     nodeID,
		ExitCode:   done.ExitCode,
		Status:     string(done.Status),
		Truncated:  done.Truncated,
		DurationMS: done.DurationMS,
		ErrorMsg:   done.ErrorMsg,
	}
	task.doneCh <- res
	close(task.doneCh)
	if task.handler.OnDone != nil {
		task.handler.OnDone(res)
	}
}

func (h *Hub) startDisconnectGraceLocked(nodeID string) {
	tasks := h.nodeTasks[nodeID]
	if len(tasks) == 0 {
		return
	}
	for _, task := range tasks {
		if task.disconnected {
			continue
		}
		task.disconnected = true
		task.disconnectSeq++
		gen := task.disconnectSeq
		taskID := task.taskID
		task.graceTimer = time.AfterFunc(h.cfg.ExecDisconnectGrace, func() {
			h.onExecGraceExpired(nodeID, taskID, gen)
		})
	}
}

func (h *Hub) reconcileRunningTasksLocked(nodeID string, runningTasks []string) []*activeTask {
	tasks := h.nodeTasks[nodeID]
	if len(tasks) == 0 {
		return nil
	}

	running := make(map[string]struct{}, len(runningTasks))
	for _, id := range runningTasks {
		running[id] = struct{}{}
	}

	var lost []*activeTask
	for _, task := range tasks {
		if !task.disconnected {
			continue
		}
		if _, stillRunning := running[task.taskID]; stillRunning {
			if task.graceTimer != nil {
				task.graceTimer.Stop()
				task.graceTimer = nil
			}
			task.disconnected = false
		} else {
			if task.graceTimer != nil {
				task.graceTimer.Stop()
				task.graceTimer = nil
			}
			lost = append(lost, task)
		}
	}

	for _, task := range lost {
		h.removeTaskLocked(task)
	}
	return lost
}

func (h *Hub) onExecGraceExpired(nodeID, taskID string, gen uint64) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	task, ok := h.tasks[taskID]
	if !ok || task.nodeID != nodeID || !task.disconnected || task.disconnectSeq != gen {
		h.mu.Unlock()
		return
	}
	task.graceTimer = nil
	h.removeTaskLocked(task)
	h.mu.Unlock()

	h.finalizeLostTasks([]*activeTask{task}, h.cfg.Now())
}

func (h *Hub) finalizeLostTasks(tasks []*activeTask, now time.Time) {
	for _, task := range tasks {
		durationMS := now.Sub(task.startedAt).Milliseconds()
		if durationMS < 0 {
			durationMS = 0
		}
		res := TaskResult{
			TaskID:     task.taskID,
			NodeID:     task.nodeID,
			ExitCode:   -1,
			Status:     protocol.TaskStatusConnectionLost,
			DurationMS: durationMS,
			ErrorMsg:   ConnectionLostWarning,
		}
		task.doneCh <- res
		close(task.doneCh)
		if task.handler.OnDone != nil {
			task.handler.OnDone(res)
		}
	}
}

func (h *Hub) removeTaskLocked(task *activeTask) {
	delete(h.tasks, task.taskID)
	if nodeMap := h.nodeTasks[task.nodeID]; nodeMap != nil {
		delete(nodeMap, task.taskID)
		if len(nodeMap) == 0 {
			delete(h.nodeTasks, task.nodeID)
		}
	}
}
