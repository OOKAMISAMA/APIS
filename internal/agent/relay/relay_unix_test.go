//go:build unix

package relay

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

func TestUnixTCPHalfClose_GracefulAndMaliciousReclamation(t *testing.T) {
	t.Run("real TCPConn CloseWrite propagates FIN and delivers delayed upstream response", func(t *testing.T) {
		const (
			wantReq  = "UNIX_TCP_CLIENT_REQUEST"
			wantResp = "UNIX_TCP_DELAYED_UPSTREAM_RESPONSE"
		)

		upLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen upstream: %v", err)
		}
		defer upLn.Close()

		serverErrCh := make(chan error, 1)
		go func() {
			sc, err := upLn.Accept()
			if err != nil {
				serverErrCh <- err
				return
			}
			defer sc.Close()
			_ = sc.SetDeadline(time.Now().Add(3 * time.Second))
			req, err := io.ReadAll(sc)
			if err != nil {
				serverErrCh <- fmt.Errorf("upstream ReadAll: %w", err)
				return
			}
			if string(req) != wantReq {
				serverErrCh <- fmt.Errorf("upstream req = %q, want %q", string(req), wantReq)
				return
			}
			time.Sleep(40 * time.Millisecond)
			if _, err := sc.Write([]byte(wantResp)); err != nil {
				serverErrCh <- fmt.Errorf("upstream Write: %w", err)
				return
			}
			serverErrCh <- nil
		}()

		r, err := New(Config{
			Enabled:       true,
			ListenAddr:    "127.0.0.1:0",
			ServerAddr:    upLn.Addr().String(),
			HalfCloseWait: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer r.Close()

		cc, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial relay: %v", err)
		}
		defer cc.Close()
		_ = cc.SetDeadline(time.Now().Add(3 * time.Second))

		if _, err := cc.Write([]byte(wantReq)); err != nil {
			t.Fatalf("client Write: %v", err)
		}
		if err := cc.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatalf("client CloseWrite: %v", err)
		}

		resp, err := io.ReadAll(cc)
		if err != nil {
			t.Fatalf("client ReadAll: %v", err)
		}
		if string(resp) != wantResp {
			t.Fatalf("client resp = %q, want %q", string(resp), wantResp)
		}

		select {
		case err := <-serverErrCh:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for upstream server")
		}

		waitForCondition(t, 2*time.Second, "ActiveConnections returns to 0 after graceful TCP half-close", func() bool {
			return r.Stats().ActiveConnections == 0
		})
	})

	t.Run("real TCPConn malicious half-close frees slot after HalfCloseWait", func(t *testing.T) {
		const halfCloseWait = 150 * time.Millisecond

		upLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen upstream: %v", err)
		}
		defer upLn.Close()

		go func() {
			sc, err := upLn.Accept()
			if err != nil {
				return
			}
			_, _ = sc.Write([]byte("bye"))
			_ = sc.Close()
		}()

		r, err := New(Config{
			Enabled:        true,
			ListenAddr:     "127.0.0.1:0",
			ServerAddr:     upLn.Addr().String(),
			MaxConnections: 1,
			HalfCloseWait:  halfCloseWait,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer r.Close()

		// Evil client reads server's FIN but keeps its own write side open forever.
		cc, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial relay: %v", err)
		}
		defer cc.Close()

		got, err := io.ReadAll(cc)
		if err != nil || string(got) != "bye" {
			t.Fatalf("evil client ReadAll = %q err=%v, want \"bye\"", string(got), err)
		}

		waitForCondition(t, 2*time.Second, "malicious half-closed TCPConn reclaimed after HalfCloseWait", func() bool {
			return r.Stats().ActiveConnections == 0
		})
	})
}
