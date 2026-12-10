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

// CancelCommand sends an EXEC_CANCEL envelope to nodeID for taskID.
func (h *Hub) CancelCommand(ctx context.Context, nodeID, taskID string) error {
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
	err = h.enqueueOutboundLocked(sess, env)
	h.mu.Unlock()
	if err != nil {
		return fmt.Errorf("enqueue EXEC_CANCEL to %q: %w", nodeID, err)
	}
	return nil
}

func (h *Hub) enqueueOutboundLocked(sess *nodeSession, env *protocol.Envelope) error {
	if sess.wsConn != nil {
		return sess.wsConn.enqueue(env)
	}
	if len(sess.pollQueue) >= h.cfg.MaxPollQueueSize {
		return ErrSendQueueFull
	}
	sess.pollQueue = append(sess.pollQueue, env)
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
