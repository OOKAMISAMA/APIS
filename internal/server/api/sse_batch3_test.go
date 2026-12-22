package api

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch3_BUG07_SSEConnectionLimitEnforced(t *testing.T) {
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	srv, err := NewServer(ServerConfig{
		Store:             st,
		SSEMaxConnections: 2,
		SSEPingInterval:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	token, _, err := srv.auth.issueToken()
	if err != nil {
		t.Fatalf("issueToken: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	openSSE := func() (*http.Response, context.CancelFunc, error) {
		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/events", nil)
		if err != nil {
			cancel()
			return nil, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := ts.Client().Do(req)
		if err != nil {
			cancel()
			return nil, nil, err
		}
		return resp, cancel, nil
	}

	resp1, cancel1, err := openSSE()
	if err != nil {
		t.Fatalf("open SSE #1: %v", err)
	}
	defer func() {
		cancel1()
		_ = resp1.Body.Close()
	}()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("SSE #1 status = %d, want 200", resp1.StatusCode)
	}

	resp2, cancel2, err := openSSE()
	if err != nil {
		t.Fatalf("open SSE #2: %v", err)
	}
	defer func() {
		cancel2()
		_ = resp2.Body.Close()
	}()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("SSE #2 status = %d, want 200", resp2.StatusCode)
	}

	// Wait until both streams have read their initial connected frame.
	for _, r := range []*http.Response{resp1, resp2} {
		line, err := bufio.NewReader(r.Body).ReadString('\n')
		if err != nil || !strings.HasPrefix(line, "id:") {
			t.Fatalf("expected initial SSE frame, got %q err=%v", line, err)
		}
	}

	// 3rd concurrent SSE connection MUST be rejected with 429 Too Many Requests!
	resp3, cancel3, err := openSSE()
	if err != nil {
		t.Fatalf("open SSE #3: %v", err)
	}
	defer func() {
		cancel3()
		_ = resp3.Body.Close()
	}()
	if resp3.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("BUG-07 FAILURE: expected 429 when exceeding SSEMaxConnections=2, got %d", resp3.StatusCode)
	}

	// Closing one connection frees the slot so a new connection succeeds.
	cancel1()
	_ = resp1.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for srv.SSEBroker().SubscriberCount() >= 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	resp4, cancel4, err := openSSE()
	if err != nil {
		t.Fatalf("open SSE #4 after release: %v", err)
	}
	defer func() {
		cancel4()
		_ = resp4.Body.Close()
	}()
	if resp4.StatusCode != http.StatusOK {
		t.Fatalf("SSE #4 after slot release status = %d, want 200", resp4.StatusCode)
	}
}

type stallingDeadlineResponseWriter struct {
	mu          sync.Mutex
	header      http.Header
	status      int
	deadline    time.Time
	blockWrites bool
	writes      int
}

func (w *stallingDeadlineResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *stallingDeadlineResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	w.status = code
	w.mu.Unlock()
}

func (w *stallingDeadlineResponseWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	w.deadline = t
	w.mu.Unlock()
	return nil
}

func (w *stallingDeadlineResponseWriter) Flush() {}

func (w *stallingDeadlineResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes++
	shouldBlock := w.blockWrites && w.writes > 1
	dl := w.deadline
	w.mu.Unlock()

	if !shouldBlock {
		return len(p), nil
	}
	if dl.IsZero() {
		// No write deadline set -> simulate hang (test catches this as failure).
		time.Sleep(5 * time.Second)
		return 0, errors.New("stalled without write deadline")
	}
	wait := time.Until(dl)
	if wait > 0 {
		time.Sleep(wait)
	}
	return 0, context.DeadlineExceeded
}

func TestBatch3_BUG07_SSEWriteDeadlineDropsStalledClientAndUnsubscribes(t *testing.T) {
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	srv, err := NewServer(ServerConfig{
		Store:           st,
		SSEWriteTimeout: 60 * time.Millisecond,
		SSEPingInterval: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	rw := &stallingDeadlineResponseWriter{blockWrites: true}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.handleEvents(rw, req)
	}()

	// Wait for subscriber to register.
	deadline := time.Now().Add(2 * time.Second)
	for srv.SSEBroker().SubscriberCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.SSEBroker().SubscriberCount() != 1 {
		t.Fatalf("expected 1 subscriber, got %d", srv.SSEBroker().SubscriberCount())
	}

	// Publish an event to trigger a write on the stalled client.
	srv.SSEBroker().Publish("test_event", "", map[string]string{"msg": "hello"})

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("BUG-07 FAILURE: handleEvents did not exit promptly after write deadline on stalled client")
	}

	if got := srv.SSEBroker().SubscriberCount(); got != 0 {
		t.Fatalf("expected subscriber to be unsubscribed after write timeout, got %d", got)
	}
}
