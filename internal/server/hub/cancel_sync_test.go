package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestHub_H02_CancelCommandAndWait_WSSWritesBeforeRevoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st := openTestStore(t)
	seedNode(t, st, "node-wss-h02", "sec-wss-h02", protocol.ConnectModeDirect, "", "")

	h, ts := startTestHubServer(t, st, hub.Config{
		HeartbeatInterval: time.Second,
		OfflineTimeout:    5 * time.Second,
		WriteTimeout:      3 * time.Second,
	})

	conn, ack := dialAndAuthWS(t, ctx, wsURL(ts), "node-wss-h02", "sec-wss-h02", protocol.AgentMeta{
		ConnectMode: protocol.ConnectModeDirect,
	})
	defer conn.CloseNow()
	if !ack.OK {
		t.Fatalf("ws auth failed: %+v", ack)
	}

	gotCancelCh := make(chan string, 1)
	readErrCh := make(chan error, 1)
	go func() {
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				readErrCh <- err
				return
			}
			env, uerr := protocol.UnmarshalEnvelope(raw)
			if uerr != nil {
				continue
			}
			if env.Type == protocol.TypeExecCancel {
				var p protocol.ExecCancelPayload
				if err := env.DecodePayload(&p); err == nil {
					gotCancelCh <- p.TaskID
				}
			}
		}
	}()

	// Synchronously write EXEC_CANCEL, then immediately RevokeNode (which calls CloseNow).
	if err := h.CancelCommandAndWait(ctx, "node-wss-h02", "task_sync_wss_1"); err != nil {
		t.Fatalf("CancelCommandAndWait(WSS) error: %v", err)
	}
	if err := h.RevokeNode(ctx, "node-wss-h02"); err != nil {
		t.Fatalf("RevokeNode(WSS) error: %v", err)
	}

	select {
	case taskID := <-gotCancelCh:
		if taskID != "task_sync_wss_1" {
			t.Fatalf("agent received EXEC_CANCEL task_id=%q, want task_sync_wss_1", taskID)
		}
	case err := <-readErrCh:
		// Reader goroutine may have received EXEC_CANCEL on iteration 1 and then hit
		// close on iteration 2 before main entered select; prioritize gotCancelCh.
		select {
		case taskID := <-gotCancelCh:
			if taskID != "task_sync_wss_1" {
				t.Fatalf("agent received EXEC_CANCEL task_id=%q, want task_sync_wss_1", taskID)
			}
		default:
			t.Fatalf("WSS closed before agent received EXEC_CANCEL: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for agent to read EXEC_CANCEL over WSS")
	}
}

func TestHub_H02_CancelCommandAndWait_LongPollActiveWaiterVsNoWaiter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st := openTestStore(t)
	seedNode(t, st, "node-lp-h02", "sec-lp-h02", protocol.ConnectModeDirect, "", "")

	h, ts := startTestHubServer(t, st, hub.Config{
		HeartbeatInterval: time.Second,
		OfflineTimeout:    5 * time.Second,
		LongPollTimeout:   5 * time.Second,
	})

	// Authenticate node in Long-Poll mode via POST /api/v1/agent/report (AUTH_REQ).
	authEnv, err := protocol.NewEnvelope("lp-auth-1", protocol.TypeAuthReq, time.Now().UnixMilli(), protocol.AuthReqPayload{
		NodeID: "node-lp-h02",
		AgentMeta: &protocol.AgentMeta{
			ConnectMode: protocol.ConnectModeDirect,
		},
	})
	if err != nil {
		t.Fatalf("new auth env: %v", err)
	}
	authBody, _ := protocol.MarshalEnvelope(authEnv)
	authReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/v1/agent/report", bytes.NewReader(authBody))
	signTestHTTPReq(t, authReq, "node-lp-h02", "sec-lp-h02", authBody)
	authResp, err := ts.Client().Do(authReq)
	if err != nil {
		t.Fatalf("longpoll auth report: %v", err)
	}
	authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK {
		t.Fatalf("longpoll auth status=%d, want 200", authResp.StatusCode)
	}

	// Case 1: NO active poll waiter -> CancelCommandAndWait must fail with ErrCancelUndelivered (never report delivered).
	shortCtx, shortCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer shortCancel()
	if err := h.CancelCommandAndWait(shortCtx, "node-lp-h02", "task_lp_no_waiter"); !errors.Is(err, hub.ErrCancelUndelivered) {
		t.Fatalf("expected ErrCancelUndelivered with no active poll waiter, got %v", err)
	}

	// Case 2: Active poll waiter present -> CancelCommandAndWait wakes waiter and writes EXEC_CANCEL synchronously.
	pollDone := make(chan []string, 1)
	pollErrCh := make(chan error, 1)
	go func() {
		pollReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/agent/poll", nil)
		signTestHTTPReq(t, pollReq, "node-lp-h02", "sec-lp-h02", nil)
		resp, err := ts.Client().Do(pollReq)
		if err != nil {
			pollErrCh <- err
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			pollErrCh <- errors.New("unexpected poll status " + resp.Status)
			return
		}
		var body struct {
			Messages []*protocol.Envelope `json:"messages"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			pollErrCh <- err
			return
		}
		var canceled []string
		for _, m := range body.Messages {
			if m.Type == protocol.TypeExecCancel {
				var p protocol.ExecCancelPayload
				if err := m.DecodePayload(&p); err == nil {
					canceled = append(canceled, p.TaskID)
				}
			}
		}
		pollDone <- canceled
	}()

	// Give poll request a moment to register waiter (even if slightly racing, CancelCommandAndWait waits up to 2s).
	time.Sleep(30 * time.Millisecond)

	if err := h.CancelCommandAndWait(ctx, "node-lp-h02", "task_lp_delivered"); err != nil {
		t.Fatalf("CancelCommandAndWait(LongPoll active waiter) failed: %v", err)
	}

	select {
	case canceled := <-pollDone:
		if len(canceled) != 1 || canceled[0] != "task_lp_delivered" {
			t.Fatalf("longpoll delivered cancels = %v, want [task_lp_delivered]", canceled)
		}
	case err := <-pollErrCh:
		t.Fatalf("poll client error: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for long-poll client response")
	}

	// Sanity check node state is still online before revocation.
	stNode, ok := h.GetNodeState("node-lp-h02")
	if !ok || stNode.Status != store.NodeStatusOnline {
		t.Fatalf("expected node-lp-h02 online, got %+v ok=%v", stNode, ok)
	}
}

func TestHub_H02_CancelCommandAndWait_UnblocksOnEarlyWSClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	st := openTestStore(t)
	seedNode(t, st, "node-wss-close", "sec-wss-close", protocol.ConnectModeDirect, "", "")

	h, ts := startTestHubServer(t, st, hub.Config{
		HeartbeatInterval: time.Second,
		OfflineTimeout:    5 * time.Second,
	})

	conn, ack := dialAndAuthWS(t, ctx, wsURL(ts), "node-wss-close", "sec-wss-close", protocol.AgentMeta{
		ConnectMode: protocol.ConnectModeDirect,
	})
	if !ack.OK {
		t.Fatalf("ws auth failed: %+v", ack)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "bye")

	// Wait briefly for disconnect to propagate; CancelCommandAndWait must return promptly with ErrNodeOffline.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stNode, ok := h.GetNodeState("node-wss-close")
		if ok && !stNode.Connected {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	err := h.CancelCommandAndWait(ctx, "node-wss-close", "task_after_close")
	if !errors.Is(err, hub.ErrNodeOffline) {
		t.Fatalf("expected ErrNodeOffline after WS close, got %v", err)
	}
}
