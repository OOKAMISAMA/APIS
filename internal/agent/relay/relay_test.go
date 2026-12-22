package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConfigValidation(t *testing.T) {
	t.Run("disabled relay fails closed", func(t *testing.T) {
		err := (Config{
			Enabled:    false,
			ListenAddr: "127.0.0.1:0",
			ServerAddr: "apis.example.com:443",
		}).Validate()
		if !errors.Is(err, ErrRelayDisabled) {
			t.Fatalf("Validate() err = %v, want ErrRelayDisabled", err)
		}
	})

	invalidListenCases := []struct {
		name          string
		listenAddr    string
		wantNonPublic bool
	}{
		{name: "empty", listenAddr: ""},
		{name: "leading space", listenAddr: " 127.0.0.1:9443"},
		{name: "trailing newline", listenAddr: "127.0.0.1:9443\n"},
		{name: "missing host", listenAddr: ":9443"},
		{name: "ipv4 wildcard", listenAddr: "0.0.0.0:9443"},
		{name: "ipv6 wildcard", listenAddr: "[::]:9443"},
		{name: "ipv6 full zero wildcard", listenAddr: "[0:0:0:0:0:0:0:0]:9443"},
		{name: "ipv4-mapped ipv6 wildcard", listenAddr: "[::ffff:0.0.0.0]:9443"},
		{name: "zoned ipv6 wildcard", listenAddr: "[::%eth0]:9443"},
		{name: "asterisk wildcard", listenAddr: "*:9443"},
		{name: "hostname localhost", listenAddr: "localhost:9443"},
		{name: "hostname fqdn", listenAddr: "gw-01.internal:9443"},
		{name: "public ipv4 8.8.8.8", listenAddr: "8.8.8.8:9443", wantNonPublic: true},
		{name: "public ipv4-mapped ipv6", listenAddr: "[::ffff:8.8.8.8]:9443", wantNonPublic: true},
		{name: "public ipv6", listenAddr: "[2001:4860:4860::8888]:9443", wantNonPublic: true},
		{name: "below cgnat boundary", listenAddr: "100.63.255.255:9443", wantNonPublic: true},
		{name: "above cgnat boundary", listenAddr: "100.128.0.0:9443", wantNonPublic: true},
		{name: "ipv4 multicast", listenAddr: "224.0.0.1:9443"},
		{name: "ipv6 multicast", listenAddr: "[ff02::1]:9443"},
		{name: "ipv4 broadcast", listenAddr: "255.255.255.255:9443"},
		{name: "zone on loopback", listenAddr: "[::1%lo]:9443"},
		{name: "zone on ula", listenAddr: "[fc00::1%eth0]:9443"},
		{name: "zone on ipv4-mapped", listenAddr: "[::ffff:127.0.0.1%eth0]:9443"},
		{name: "zone with path delimiter", listenAddr: "[fe80::1%eth0/x]:9443"},
		{name: "bracketed ipv4", listenAddr: "[127.0.0.1]:9443"},
		{name: "port with plus sign", listenAddr: "127.0.0.1:+9443"},
		{name: "port with leading zero", listenAddr: "127.0.0.1:09443"},
		{name: "port double zero", listenAddr: "127.0.0.1:00"},
		{name: "port overflow", listenAddr: "127.0.0.1:65536"},
		{name: "negative port", listenAddr: "127.0.0.1:-1"},
		{name: "named port", listenAddr: "127.0.0.1:https"},
	}

	for _, tc := range invalidListenCases {
		t.Run("reject listen_addr/"+tc.name, func(t *testing.T) {
			err := (Config{
				Enabled:    true,
				ListenAddr: tc.listenAddr,
				ServerAddr: "apis.example.com:443",
			}).Validate()
			if !errors.Is(err, ErrInvalidListenAddr) {
				t.Fatalf("ListenAddr=%q: err = %v, want ErrInvalidListenAddr", tc.listenAddr, err)
			}
			if tc.wantNonPublic && !errors.Is(err, ErrNonInternalListenAddr) {
				t.Fatalf("ListenAddr=%q: err = %v, want ErrNonInternalListenAddr", tc.listenAddr, err)
			}
		})
	}

	validListenCases := []string{
		"10.0.0.5:9443",
		"172.16.0.1:9443",
		"192.168.1.10:9443",
		"127.0.0.1:9443",
		"127.0.0.1:0",
		"[::1]:9443",
		"[::1]:0",
		"[fc00::1]:9443",
		"[fd12:3456::1]:9443",
		"169.254.10.20:9443",
		"[fe80::1]:9443",
		"[fe80::1%eth0]:9443",
		"100.64.0.1:9443",
		"100.127.255.254:9443",
		"[::ffff:10.0.0.5]:9443",
	}

	for _, addr := range validListenCases {
		t.Run("accept listen_addr/"+addr, func(t *testing.T) {
			err := (Config{
				Enabled:    true,
				ListenAddr: addr,
				ServerAddr: "apis.example.com:443",
			}).Validate()
			if err != nil {
				t.Fatalf("ListenAddr=%q: unexpected error: %v", addr, err)
			}
		})
	}

	invalidServerCases := []struct {
		name       string
		listenAddr string
		serverAddr string
	}{
		{name: "empty", listenAddr: "127.0.0.1:0", serverAddr: ""},
		{name: "whitespace", listenAddr: "127.0.0.1:0", serverAddr: " apis.example.com:443"},
		{name: "wss scheme", listenAddr: "127.0.0.1:0", serverAddr: "wss://apis.example.com:443"},
		{name: "https scheme", listenAddr: "127.0.0.1:0", serverAddr: "https://apis.example.com:443"},
		{name: "path separator", listenAddr: "127.0.0.1:0", serverAddr: "apis.example.com/ws:443"},
		{name: "query separator", listenAddr: "127.0.0.1:0", serverAddr: "apis.example.com?x=1:443"},
		{name: "fragment separator", listenAddr: "127.0.0.1:0", serverAddr: "apis.example.com#a:443"},
		{name: "userinfo separator", listenAddr: "127.0.0.1:0", serverAddr: "user@apis.example.com:443"},
		{name: "backslash", listenAddr: "127.0.0.1:0", serverAddr: `apis.example.com\ws:443`},
		{name: "unspecified ipv4", listenAddr: "127.0.0.1:0", serverAddr: "0.0.0.0:443"},
		{name: "unspecified ipv6", listenAddr: "127.0.0.1:0", serverAddr: "[::]:443"},
		{name: "unspecified ipv4-mapped", listenAddr: "127.0.0.1:0", serverAddr: "[::ffff:0.0.0.0]:443"},
		{name: "unspecified zoned ipv6", listenAddr: "127.0.0.1:0", serverAddr: "[::%eth0]:443"},
		{name: "multicast target", listenAddr: "127.0.0.1:0", serverAddr: "224.0.0.1:443"},
		{name: "broadcast target", listenAddr: "127.0.0.1:0", serverAddr: "255.255.255.255:443"},
		{name: "port zero", listenAddr: "127.0.0.1:0", serverAddr: "apis.example.com:0"},
		{name: "port plus", listenAddr: "127.0.0.1:0", serverAddr: "apis.example.com:+443"},
		{name: "port leading zero", listenAddr: "127.0.0.1:0", serverAddr: "apis.example.com:0443"},
		{name: "port overflow", listenAddr: "127.0.0.1:0", serverAddr: "apis.example.com:65536"},
		{name: "octal ipv4 bypass", listenAddr: "127.0.0.1:0", serverAddr: "00.0.0.0:443"},
		{name: "decimal ipv4 bypass", listenAddr: "127.0.0.1:0", serverAddr: "2130706433:443"},
		{name: "single zero bypass", listenAddr: "127.0.0.1:0", serverAddr: "0:443"},
		{name: "hex ipv4 bypass", listenAddr: "127.0.0.1:0", serverAddr: "0x0:443"},
		{name: "dotted hex ipv4 bypass", listenAddr: "127.0.0.1:0", serverAddr: "0x0.0x0.0x0.0x0:443"},
		{name: "leading hyphen label", listenAddr: "127.0.0.1:0", serverAddr: "-apis.example.com:443"},
		{name: "trailing hyphen label", listenAddr: "127.0.0.1:0", serverAddr: "apis-.example.com:443"},
		{name: "empty label", listenAddr: "127.0.0.1:0", serverAddr: "apis..example.com:443"},
		{name: "dot only", listenAddr: "127.0.0.1:0", serverAddr: ".:443"},
		{name: "bracketed ipv4", listenAddr: "127.0.0.1:0", serverAddr: "[127.0.0.1]:443"},
		{name: "bracketed hostname", listenAddr: "127.0.0.1:0", serverAddr: "[apis.example.com]:443"},
		{name: "self-loop exact ipv4", listenAddr: "127.0.0.1:9443", serverAddr: "127.0.0.1:9443"},
		{name: "self-loop ipv4 vs localhost", listenAddr: "127.0.0.1:9443", serverAddr: "localhost:9443"},
		{name: "self-loop ipv4 vs subdomain localhost", listenAddr: "127.0.0.1:9443", serverAddr: "sub.localhost:9443"},
		{name: "self-loop ipv6 vs localhost fqdn", listenAddr: "[::1]:9443", serverAddr: "LOCALHOST.:9443"},
		{name: "self-loop ipv6 vs subdomain localhost", listenAddr: "[::1]:9443", serverAddr: "api.LOCALHOST.:9443"},
		{name: "self-loop mapped ipv6 vs ipv4", listenAddr: "[::ffff:127.0.0.1]:9443", serverAddr: "127.0.0.1:9443"},
		{name: "self-loop private ip", listenAddr: "10.0.0.5:9443", serverAddr: "10.0.0.5:9443"},
	}

	for _, tc := range invalidServerCases {
		t.Run("reject server_addr/"+tc.name, func(t *testing.T) {
			err := (Config{
				Enabled:    true,
				ListenAddr: tc.listenAddr,
				ServerAddr: tc.serverAddr,
			}).Validate()
			if !errors.Is(err, ErrInvalidServerAddr) {
				t.Fatalf("ServerAddr=%q (listen=%q): err = %v, want ErrInvalidServerAddr", tc.serverAddr, tc.listenAddr, err)
			}
		})
	}

	t.Run("post-bind dynamic self-loop check", func(t *testing.T) {
		r, err := New(Config{
			Enabled:    true,
			ListenAddr: "127.0.0.1:0",
			ServerAddr: "localhost:19443",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, _, err := r.checkBoundSelfLoop(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 19443}); !errors.Is(err, ErrInvalidServerAddr) {
			t.Fatalf("checkBoundSelfLoop(matching port) = %v, want ErrInvalidServerAddr", err)
		}
		if _, _, err := r.checkBoundSelfLoop(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 19444}); err != nil {
			t.Fatalf("checkBoundSelfLoop(different port) = %v, want nil", err)
		}
	})

	t.Run("max_connections bounds and timeouts", func(t *testing.T) {
		for _, bad := range []int{-100, -1, MaxAllowedConnections + 1, 99999} {
			err := (Config{
				Enabled:        true,
				ListenAddr:     "127.0.0.1:0",
				ServerAddr:     "apis.example.com:443",
				MaxConnections: bad,
			}).Validate()
			if !errors.Is(err, ErrInvalidMaxConnections) {
				t.Fatalf("MaxConnections=%d: err = %v, want ErrInvalidMaxConnections", bad, err)
			}
		}

		for _, good := range []int{0, 1, 32, MaxAllowedConnections} {
			err := (Config{
				Enabled:        true,
				ListenAddr:     "127.0.0.1:0",
				ServerAddr:     "apis.example.com:443",
				MaxConnections: good,
			}).Validate()
			if err != nil {
				t.Fatalf("MaxConnections=%d: unexpected error: %v", good, err)
			}
		}

		if err := (Config{
			Enabled:     true,
			ListenAddr:  "127.0.0.1:0",
			ServerAddr:  "apis.example.com:443",
			DialTimeout: -time.Second,
		}).Validate(); !errors.Is(err, ErrInvalidTimeout) {
			t.Fatalf("negative DialTimeout: err = %v, want ErrInvalidTimeout", err)
		}

		if err := (Config{
			Enabled:       true,
			ListenAddr:    "127.0.0.1:0",
			ServerAddr:    "apis.example.com:443",
			HalfCloseWait: -time.Millisecond,
		}).Validate(); !errors.Is(err, ErrInvalidTimeout) {
			t.Fatalf("negative HalfCloseWait: err = %v, want ErrInvalidTimeout", err)
		}

		// Negative KeepAlive is explicitly permitted to disable TCP keep-alive.
		if err := (Config{
			Enabled:    true,
			ListenAddr: "127.0.0.1:0",
			ServerAddr: "apis.example.com:443",
			KeepAlive:  -1,
		}).Validate(); err != nil {
			t.Fatalf("negative KeepAlive should be allowed, got: %v", err)
		}
	})
}

func TestBlindForwarding_DoesNotParseProxyHeaders(t *testing.T) {
	// Payloads attempting HTTP CONNECT, SOCKS5, and HAProxy PROXY Protocol hijacking.
	payloads := []struct {
		name string
		data []byte
	}{
		{
			name: "HTTP CONNECT SSRF attempt",
			data: []byte("CONNECT evil.attacker.invalid:443 HTTP/1.1\r\nHost: evil.attacker.invalid:443\r\n\r\n"),
		},
		{
			name: "SOCKS5 handshake + connect attempt",
			data: []byte{0x05, 0x01, 0x00, 0x05, 0x01, 0x00, 0x03, 0x10, 'e', 'v', 'i', 'l', '.', 'e', 'x', 'a', 'm', 'p', 'l', 'e', '.', 'c', 'o', 'm', 0x01, 0xbb},
		},
		{
			name: "HAProxy PROXY Protocol v1 header",
			data: []byte("PROXY TCP4 198.51.100.1 203.0.113.2 54321 443\r\nRAW_PAYLOAD"),
		},
	}

	const upstreamReply = "UPSTREAM_HARDCODED_SERVER_ACK"

	for _, p := range payloads {
		t.Run(p.name, func(t *testing.T) {
			upLn, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen upstream: %v", err)
			}
			defer upLn.Close()

			receivedCh := make(chan []byte, 1)
			upErrCh := make(chan error, 1)
			go func() {
				c, err := upLn.Accept()
				if err != nil {
					upErrCh <- fmt.Errorf("accept: %w", err)
					return
				}
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(8 * time.Second))
				buf := make([]byte, len(p.data))
				if _, err := io.ReadFull(c, buf); err != nil {
					upErrCh <- fmt.Errorf("readfull: %w", err)
					return
				}
				receivedCh <- buf
				if _, err := c.Write([]byte(upstreamReply)); err != nil {
					upErrCh <- fmt.Errorf("write reply: %w", err)
					return
				}
				_, _ = io.Copy(io.Discard, c)
			}()

			r, err := New(Config{
				Enabled:        true,
				ListenAddr:     "127.0.0.1:0",
				ServerAddr:     upLn.Addr().String(),
				MaxConnections: 8,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if err := r.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer r.Close()

			conn, err := net.DialTimeout("tcp", r.Addr().String(), 5*time.Second)
			if err != nil {
				t.Fatalf("dial relay: %v", err)
			}
			defer conn.Close()

			_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
			if _, err := conn.Write(p.data); err != nil {
				t.Fatalf("write payload: %v", err)
			}

			reply := make([]byte, len(upstreamReply))
			if _, err := io.ReadFull(conn, reply); err != nil {
				var upErr error
				select {
				case upErr = <-upErrCh:
				default:
				}
				t.Fatalf("read reply: %v (relay stats=%+v, upErr=%v)", err, r.Stats(), upErr)
			}
			if string(reply) != upstreamReply {
				t.Fatalf("reply = %q, want %q (relay must not synthesize proxy response)", string(reply), upstreamReply)
			}

			select {
			case got := <-receivedCh:
				if !bytes.Equal(got, p.data) {
					t.Fatalf("upstream received %x, want exact raw bytes %x", got, p.data)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for upstream to receive raw bytes")
			}
		})
	}
}

func TestMaxConnectionsLimit_AndRecovery(t *testing.T) {
	var upstreamAccepted atomic.Int64
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upLn.Close()

	go func() {
		for {
			c, err := upLn.Accept()
			if err != nil {
				return
			}
			upstreamAccepted.Add(1)
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	const maxConns = 3
	r, err := New(Config{
		Enabled:        true,
		ListenAddr:     "127.0.0.1:0",
		ServerAddr:     upLn.Addr().String(),
		MaxConnections: maxConns,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer r.Close()

	active := make([]net.Conn, 0, maxConns)
	defer func() {
		for _, c := range active {
			_ = c.Close()
		}
	}()

	for i := 0; i < maxConns; i++ {
		c, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial conn %d: %v", i, err)
		}
		active = append(active, c)

		msg := fmt.Sprintf("hello-%d", i)
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatalf("write conn %d: %v", i, err)
		}
		buf := make([]byte, len(msg))
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(c, buf); err != nil {
			t.Fatalf("read echo conn %d: %v", i, err)
		}
		if string(buf) != msg {
			t.Fatalf("echo = %q, want %q", string(buf), msg)
		}
	}

	if got := r.Stats().ActiveConnections; got != maxConns {
		t.Fatalf("ActiveConnections = %d, want %d", got, maxConns)
	}

	// 4th and 5th connections must be rejected immediately without dialing upstream.
	for i := 0; i < 2; i++ {
		c, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
		if err != nil {
			continue
		}
		_ = c.SetReadDeadline(time.Now().Add(1 * time.Second))
		buf := make([]byte, 16)
		n, readErr := c.Read(buf)
		_ = c.Close()
		if n != 0 || readErr == nil {
			t.Fatalf("overflow conn %d should be closed immediately, got n=%d err=%v", i, n, readErr)
		}
	}

	waitForCondition(t, 2*time.Second, "TotalRejected == 2", func() bool {
		return r.Stats().TotalRejected == 2
	})
	if got := upstreamAccepted.Load(); got != maxConns {
		t.Fatalf("upstreamAccepted = %d, want %d (rejected connections must never dial upstream)", got, maxConns)
	}

	// Close one active connection; a new connection should succeed immediately.
	_ = active[0].Close()
	waitForCondition(t, 2*time.Second, "ActiveConnections drops to 2", func() bool {
		return r.Stats().ActiveConnections == maxConns-1
	})

	cNew, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial replacement conn: %v", err)
	}
	defer cNew.Close()

	const replacementMsg = "after-slot-freed"
	if _, err := cNew.Write([]byte(replacementMsg)); err != nil {
		t.Fatalf("write replacement: %v", err)
	}
	buf := make([]byte, len(replacementMsg))
	_ = cNew.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(cNew, buf); err != nil {
		t.Fatalf("read replacement: %v", err)
	}
	if string(buf) != replacementMsg {
		t.Fatalf("replacement echo = %q, want %q", string(buf), replacementMsg)
	}

	st := r.Stats()
	if st.ActiveConnections != maxConns || st.TotalAccepted != maxConns+1 || st.TotalRejected != 2 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestMaxConnections_DefaultIs32(t *testing.T) {
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upLn.Close()

	go func() {
		for {
			c, err := upLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	r, err := New(Config{
		Enabled:        true,
		ListenAddr:     "127.0.0.1:0",
		ServerAddr:     upLn.Addr().String(),
		MaxConnections: 0, // must default to DefaultMaxConnections (32)
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer r.Close()

	conns := make([]net.Conn, 0, DefaultMaxConnections)
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()

	for i := 0; i < DefaultMaxConnections; i++ {
		c, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		conns = append(conns, c)
		if _, err := c.Write([]byte("p")); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		var b [1]byte
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(c, b[:]); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
	}

	// 33rd connection must be rejected.
	c33, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
	if err == nil {
		_ = c33.SetReadDeadline(time.Now().Add(1 * time.Second))
		var b [1]byte
		_, _ = c33.Read(b[:])
		_ = c33.Close()
	}

	waitForCondition(t, 2*time.Second, "33rd connection rejected at default cap 32", func() bool {
		st := r.Stats()
		return st.ActiveConnections == DefaultMaxConnections && st.TotalRejected >= 1
	})
}

func TestConcurrentConnectionStorm_NeverExceedsCap(t *testing.T) {
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upLn.Close()

	go func() {
		for {
			c, err := upLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	const (
		maxConns = 5
		stormN   = 30
	)
	r, err := New(Config{
		Enabled:        true,
		ListenAddr:     "127.0.0.1:0",
		ServerAddr:     upLn.Addr().String(),
		MaxConnections: maxConns,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer r.Close()

	var (
		capViolated atomic.Bool
		stopMonitor = make(chan struct{})
		monWG       sync.WaitGroup
	)
	monWG.Add(1)
	go func() {
		defer monWG.Done()
		for {
			select {
			case <-stopMonitor:
				return
			default:
				if r.Stats().ActiveConnections > maxConns {
					capViolated.Store(true)
				}
				time.Sleep(time.Millisecond)
			}
		}
	}()

	var wg sync.WaitGroup
	startCh := make(chan struct{})
	for i := 0; i < stormN; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-startCh
			c, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
			if err != nil {
				return
			}
			defer c.Close()

			payload := fmt.Sprintf("storm-%02d", id)
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := c.Write([]byte(payload)); err != nil {
				return
			}
			buf := make([]byte, len(payload))
			_, _ = io.ReadFull(c, buf)
			time.Sleep(40 * time.Millisecond)
		}(i)
	}

	close(startCh)
	wg.Wait()
	close(stopMonitor)
	monWG.Wait()

	if capViolated.Load() {
		t.Fatalf("ActiveConnections exceeded MaxConnections=%d during storm", maxConns)
	}

	waitForCondition(t, 8*time.Second, "ActiveConnections returns to 0 after storm", func() bool {
		return r.Stats().ActiveConnections == 0
	})

	st := r.Stats()
	if st.TotalAccepted+st.TotalRejected == 0 {
		t.Fatalf("expected non-zero accepted/rejected counts, got %+v", st)
	}
}

func TestHalfClose_GracefulAndMaliciousHangReclamation(t *testing.T) {
	t.Run("graceful CloseWrite propagates FIN and preserves delayed response", func(t *testing.T) {
		r, err := New(Config{
			Enabled:       true,
			ListenAddr:    "127.0.0.1:0",
			ServerAddr:    "apis.example.com:443",
			HalfCloseWait: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		clientEnd, relayIn := newHalfCloseConnPair()
		relayOut, serverEnd := newHalfCloseConnPair()

		const (
			wantReq  = "CLIENT_REQUEST"
			wantResp = "FINAL_SERVER_RESPONSE_AFTER_CLIENT_FIN"
		)

		pipeDone := make(chan struct{})
		go func() {
			defer close(pipeDone)
			r.pipeConns(relayIn, relayOut)
		}()

		serverErrCh := make(chan error, 1)
		go func() {
			req, err := io.ReadAll(serverEnd)
			if err != nil {
				serverErrCh <- fmt.Errorf("server ReadAll: %w", err)
				return
			}
			if string(req) != wantReq {
				serverErrCh <- fmt.Errorf("server req = %q, want %q", string(req), wantReq)
				return
			}
			// Delay response after receiving client FIN to ensure CloseWrite keeps
			// the reverse path open for HalfCloseWait.
			time.Sleep(40 * time.Millisecond)
			if _, err := serverEnd.Write([]byte(wantResp)); err != nil {
				serverErrCh <- fmt.Errorf("server Write: %w", err)
				return
			}
			_ = serverEnd.Close()
			serverErrCh <- nil
		}()

		if _, err := clientEnd.Write([]byte(wantReq)); err != nil {
			t.Fatalf("client Write: %v", err)
		}
		if err := clientEnd.CloseWrite(); err != nil {
			t.Fatalf("client CloseWrite: %v", err)
		}

		gotResp, err := io.ReadAll(clientEnd)
		if err != nil {
			t.Fatalf("client ReadAll: %v", err)
		}
		if string(gotResp) != wantResp {
			t.Fatalf("client response = %q, want %q", string(gotResp), wantResp)
		}
		_ = clientEnd.Close()

		select {
		case err := <-serverErrCh:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for server goroutine")
		}

		select {
		case <-pipeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for pipeConns exit")
		}

		st := r.Stats()
		if st.BytesUpstream != int64(len(wantReq)) || st.BytesDownstream != int64(len(wantResp)) {
			t.Fatalf("byte stats = %+v, want upstream=%d downstream=%d", st, len(wantReq), len(wantResp))
		}
	})

	t.Run("malicious client ignoring server FIN is reclaimed after HalfCloseWait", func(t *testing.T) {
		const halfCloseWait = 120 * time.Millisecond
		r, err := New(Config{
			Enabled:       true,
			ListenAddr:    "127.0.0.1:0",
			ServerAddr:    "apis.example.com:443",
			HalfCloseWait: halfCloseWait,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		evilClient, relayIn := newHalfCloseConnPair()
		relayOut, serverEnd := newHalfCloseConnPair()
		defer evilClient.Close()

		start := time.Now()
		pipeDone := make(chan struct{})
		go func() {
			defer close(pipeDone)
			r.pipeConns(relayIn, relayOut)
		}()

		// Server sends greeting and closes cleanly (FIN), while evilClient refuses to close its write side.
		if _, err := serverEnd.Write([]byte("bye")); err != nil {
			t.Fatalf("server Write: %v", err)
		}
		_ = serverEnd.Close()

		got, err := io.ReadAll(evilClient)
		if err != nil || string(got) != "bye" {
			t.Fatalf("evilClient ReadAll = %q err=%v, want \"bye\"", string(got), err)
		}

		select {
		case <-pipeDone:
			elapsed := time.Since(start)
			if elapsed < halfCloseWait-25*time.Millisecond {
				t.Fatalf("pipeConns returned too early (%v < %v); HalfCloseWait did not govern reclamation", elapsed, halfCloseWait)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("pipeConns leaked on malicious half-closed client")
		}
	})

	t.Run("stalled upstream ignoring client FIN is reclaimed after HalfCloseWait", func(t *testing.T) {
		const halfCloseWait = 120 * time.Millisecond
		r, err := New(Config{
			Enabled:       true,
			ListenAddr:    "127.0.0.1:0",
			ServerAddr:    "apis.example.com:443",
			HalfCloseWait: halfCloseWait,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		clientEnd, relayIn := newHalfCloseConnPair()
		relayOut, stalledServer := newHalfCloseConnPair()
		defer stalledServer.Close()

		start := time.Now()
		pipeDone := make(chan struct{})
		go func() {
			defer close(pipeDone)
			r.pipeConns(relayIn, relayOut)
		}()

		if _, err := clientEnd.Write([]byte("hi")); err != nil {
			t.Fatalf("client Write: %v", err)
		}
		if err := clientEnd.CloseWrite(); err != nil {
			t.Fatalf("client CloseWrite: %v", err)
		}

		gotReq, err := io.ReadAll(stalledServer)
		if err != nil || string(gotReq) != "hi" {
			t.Fatalf("stalledServer ReadAll = %q err=%v, want \"hi\"", string(gotReq), err)
		}

		select {
		case <-pipeDone:
			elapsed := time.Since(start)
			if elapsed < halfCloseWait-25*time.Millisecond {
				t.Fatalf("pipeConns returned too early (%v < %v)", elapsed, halfCloseWait)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("pipeConns leaked on stalled upstream")
		}
		_ = clientEnd.Close()
	})

	t.Run("half-closed client that stops reading (zero-window write stall) is reclaimed after HalfCloseWait", func(t *testing.T) {
		const halfCloseWait = 120 * time.Millisecond
		r, err := New(Config{
			Enabled:       true,
			ListenAddr:    "127.0.0.1:0",
			ServerAddr:    "apis.example.com:443",
			HalfCloseWait: halfCloseWait,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		// Bounded 8-byte receive window on client simulates TCP window=0 when client stops reading.
		clientEnd, relayIn := newBoundedHalfCloseConnPair(8)
		relayOut, serverEnd := newHalfCloseConnPair()
		defer clientEnd.Close()
		defer serverEnd.Close()

		pipeDone := make(chan struct{})
		go func() {
			defer close(pipeDone)
			r.pipeConns(relayIn, relayOut)
		}()

		// Client sends request and half-closes, then NEVER reads from clientEnd.
		if _, err := clientEnd.Write([]byte("req")); err != nil {
			t.Fatalf("client Write: %v", err)
		}
		if err := clientEnd.CloseWrite(); err != nil {
			t.Fatalf("client CloseWrite: %v", err)
		}

		// Server receives request + FIN, then writes a payload larger than the
		// client's receive buffer so relay's inConn.Write blocks indefinitely
		// unless SetWriteDeadline is applied.
		req, err := io.ReadAll(serverEnd)
		if err != nil || string(req) != "req" {
			t.Fatalf("server ReadAll = %q err=%v, want \"req\"", string(req), err)
		}
		start := time.Now()
		_, _ = serverEnd.Write(bytes.Repeat([]byte("X"), 64))

		select {
		case <-pipeDone:
			elapsed := time.Since(start)
			if elapsed > 1500*time.Millisecond {
				t.Fatalf("pipeConns took too long to reclaim blocked write (%v)", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("pipeConns hung indefinitely when half-closed client stopped reading (missing SetWriteDeadline)")
		}
	})

	t.Run("half-closed server that stops reading (zero-window write stall) is reclaimed after HalfCloseWait", func(t *testing.T) {
		const halfCloseWait = 120 * time.Millisecond
		r, err := New(Config{
			Enabled:       true,
			ListenAddr:    "127.0.0.1:0",
			ServerAddr:    "apis.example.com:443",
			HalfCloseWait: halfCloseWait,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		clientEnd, relayIn := newHalfCloseConnPair()
		relayOut, serverEnd := newBoundedHalfCloseConnPair(8)
		defer clientEnd.Close()
		defer serverEnd.Close()

		pipeDone := make(chan struct{})
		go func() {
			defer close(pipeDone)
			r.pipeConns(relayIn, relayOut)
		}()

		// Server half-closes its write side and stops reading.
		if err := serverEnd.CloseWrite(); err != nil {
			t.Fatalf("server CloseWrite: %v", err)
		}
		if _, err := io.ReadAll(clientEnd); err != nil {
			t.Fatalf("client ReadAll: %v", err)
		}
		start := time.Now()
		_, _ = clientEnd.Write(bytes.Repeat([]byte("Y"), 64))

		select {
		case <-pipeDone:
			elapsed := time.Since(start)
			if elapsed > 1500*time.Millisecond {
				t.Fatalf("pipeConns took too long to reclaim blocked upstream write (%v)", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("pipeConns hung indefinitely when half-closed upstream stopped reading (missing SetWriteDeadline)")
		}
	})
}

func TestUpstreamDialError_ReleasesSlot(t *testing.T) {
	tmpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen temp: %v", err)
	}
	closedAddr := tmpLn.Addr().String()
	_ = tmpLn.Close()

	r, err := New(Config{
		Enabled:        true,
		ListenAddr:     "127.0.0.1:0",
		ServerAddr:     closedAddr,
		MaxConnections: 1,
		DialTimeout:    500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer r.Close()

	for attempt := 0; attempt < 2; attempt++ {
		c, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatalf("attempt %d dial relay: %v", attempt, err)
		}
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		var b [1]byte
		_, _ = c.Read(b[:])
		_ = c.Close()

		wantErrs := int64(attempt + 1)
		waitForCondition(t, 2*time.Second, "dial error recorded and slot released", func() bool {
			st := r.Stats()
			return st.TotalDialErrors == wantErrs && st.ActiveConnections == 0
		})
	}
}

func TestAcceptLoop_TransientBackoffAndFatalError(t *testing.T) {
	t.Run("Run propagates fatal accept error after transient retries", func(t *testing.T) {
		r, err := New(Config{
			Enabled:    true,
			ListenAddr: "127.0.0.1:0",
			ServerAddr: "apis.example.com:443",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		fatalErr := errors.New("simulated fatal accept failure")
		ln := &scriptedListener{
			errs: []error{
				tempAcceptErr{},
				tempAcceptErr{},
				fatalErr,
			},
		}
		r.listenFn = func(context.Context, string, string) (net.Listener, error) {
			return ln, nil
		}

		errCh := make(chan error, 1)
		go func() { errCh <- r.Run(context.Background()) }()

		select {
		case gotErr := <-errCh:
			if !errors.Is(gotErr, fatalErr) {
				t.Fatalf("Run() err = %v, want %v", gotErr, fatalErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Run() did not return after fatal accept error")
		}

		if calls := ln.calls.Load(); calls != 3 {
			t.Fatalf("Accept() calls = %d, want 3 (2 transient retries + 1 fatal)", calls)
		}
	})
}

func TestValidateDialTarget_BlocksResolvedUnspecifiedMulticastAndSelfLoop(t *testing.T) {
	r, err := New(Config{
		Enabled:    true,
		ListenAddr: "127.0.0.1:0",
		ServerAddr: "apis.example.com:443",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	boundIP, boundPort, err := r.checkBoundSelfLoop(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 19443})
	if err != nil {
		t.Fatalf("checkBoundSelfLoop: %v", err)
	}
	r.boundIP = boundIP
	r.boundPort = boundPort

	blocked := []string{
		"0.0.0.0:443",
		"[::]:443",
		"[::ffff:0.0.0.0]:443",
		"224.0.0.1:443",
		"[ff02::1]:443",
		"255.255.255.255:443",
		"127.0.0.1:19443",
		"[::ffff:127.0.0.1]:19443",
	}
	for _, addr := range blocked {
		if err := r.validateDialTarget(addr); !errors.Is(err, ErrInvalidServerAddr) {
			t.Fatalf("validateDialTarget(%q) = %v, want ErrInvalidServerAddr", addr, err)
		}
	}

	allowed := []string{
		"127.0.0.1:19444",
		"[::1]:19443",
		"10.0.0.10:443",
		"93.184.216.34:443",
	}
	for _, addr := range allowed {
		if err := r.validateDialTarget(addr); err != nil {
			t.Fatalf("validateDialTarget(%q) unexpected error: %v", addr, err)
		}
	}
}

func TestSlowDial_HoldsSlotsRejectsOverflowAndCancelsCleanlyOnClose(t *testing.T) {
	t.Run("in-flight slow dials hold max_connections slots and cancel promptly on Close", func(t *testing.T) {
		const maxConns = 2
		var (
			dialCalls    atomic.Int64
			dialCanceled atomic.Int64
		)

		r, err := New(Config{
			Enabled:        true,
			ListenAddr:     "127.0.0.1:0",
			ServerAddr:     "apis.example.com:443",
			MaxConnections: maxConns,
			DialTimeout:    10 * time.Second,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		r.dialFn = func(ctx context.Context, _, _ string) (net.Conn, error) {
			dialCalls.Add(1)
			<-ctx.Done()
			dialCanceled.Add(1)
			return nil, ctx.Err()
		}

		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}

		holders := make([]net.Conn, 0, maxConns)
		defer func() {
			for _, c := range holders {
				_ = c.Close()
			}
		}()

		for i := 0; i < maxConns; i++ {
			c, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
			if err != nil {
				t.Fatalf("dial holder %d: %v", i, err)
			}
			holders = append(holders, c)
		}

		waitForCondition(t, 2*time.Second, "both slow dials in flight holding slots", func() bool {
			return dialCalls.Load() == maxConns && r.Stats().ActiveConnections == maxConns
		})

		// Flood 3 overflow connections while the first 2 are still blocked mid-dial.
		for i := 0; i < 3; i++ {
			c, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
			if err != nil {
				continue
			}
			_ = c.SetReadDeadline(time.Now().Add(1 * time.Second))
			var b [1]byte
			_, _ = c.Read(b[:])
			_ = c.Close()
		}

		waitForCondition(t, 2*time.Second, "all 3 overflow connections rejected during slow dial", func() bool {
			return r.Stats().TotalRejected == 3
		})
		if got := dialCalls.Load(); got != maxConns {
			t.Fatalf("dialCalls = %d, want %d (overflow connections must never reach dialer)", got, maxConns)
		}

		// Closing the relay must abort both in-flight dials promptly rather than waiting for 10s DialTimeout.
		closeStart := time.Now()
		if err := r.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if elapsed := time.Since(closeStart); elapsed > 2*time.Second {
			t.Fatalf("Close() took %v, expected prompt cancellation of in-flight dials", elapsed)
		}
		if got := dialCanceled.Load(); got != maxConns {
			t.Fatalf("dialCanceled = %d, want %d", got, maxConns)
		}
		st := r.Stats()
		if st.ActiveConnections != 0 {
			t.Fatalf("ActiveConnections after Close = %d, want 0", st.ActiveConnections)
		}
		if st.TotalDialErrors != 0 {
			t.Fatalf("TotalDialErrors on clean shutdown cancel = %d, want 0", st.TotalDialErrors)
		}
	})

	t.Run("slow dial exceeding DialTimeout releases slot and records dial error", func(t *testing.T) {
		upLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen upstream: %v", err)
		}
		defer upLn.Close()
		go func() {
			for {
				c, err := upLn.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer conn.Close()
					_, _ = io.Copy(conn, conn)
				}(c)
			}
		}()

		var attempt atomic.Int64
		r, err := New(Config{
			Enabled:        true,
			ListenAddr:     "127.0.0.1:0",
			ServerAddr:     upLn.Addr().String(),
			MaxConnections: 1,
			DialTimeout:    80 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		realDialer := &net.Dialer{Timeout: 2 * time.Second}
		r.dialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if attempt.Add(1) == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return realDialer.DialContext(ctx, network, addr)
		}
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer r.Close()

		c1, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial c1: %v", err)
		}
		_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
		var b [1]byte
		_, _ = c1.Read(b[:])
		_ = c1.Close()

		waitForCondition(t, 2*time.Second, "dial timeout recorded and slot freed", func() bool {
			st := r.Stats()
			return st.TotalDialErrors == 1 && st.ActiveConnections == 0
		})

		// Next connection must reuse the freed slot and echo cleanly.
		c2, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial c2: %v", err)
		}
		defer c2.Close()
		if _, err := c2.Write([]byte("ok")); err != nil {
			t.Fatalf("write c2: %v", err)
		}
		var resp [2]byte
		_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(c2, resp[:]); err != nil {
			t.Fatalf("read c2: %v", err)
		}
		if string(resp[:]) != "ok" {
			t.Fatalf("c2 echo = %q, want \"ok\"", string(resp[:]))
		}
	})
}

func TestIPv6LoopbackForwarding(t *testing.T) {
	upLn, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable on host: %v", err)
	}
	defer upLn.Close()

	go func() {
		for {
			c, err := upLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	r, err := New(Config{
		Enabled:        true,
		ListenAddr:     "[::1]:0",
		ServerAddr:     upLn.Addr().String(),
		MaxConnections: 4,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer r.Close()

	conn, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial IPv6 relay: %v", err)
	}
	defer conn.Close()

	const payload = "ipv6-blind-relay-roundtrip"
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte(payload)); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != payload {
		t.Fatalf("echo = %q, want %q", string(buf), payload)
	}
}

func TestLifecycle_CanceledContext_DoubleStart_AndConcurrentClose(t *testing.T) {
	t.Run("Start with nil or canceled context does not bind listener", func(t *testing.T) {
		r, err := New(Config{
			Enabled:    true,
			ListenAddr: "127.0.0.1:0",
			ServerAddr: "apis.example.com:443",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := r.Start(nil); err == nil {
			t.Fatal("Start(nil) expected error, got nil")
		}
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := r.Start(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Start(canceledCtx) = %v, want context.Canceled", err)
		}
		if r.Addr() != nil {
			t.Fatalf("Addr() = %v after failed Start, want nil", r.Addr())
		}
	})

	t.Run("double Start returns ErrAlreadyStarted and Start after Close returns ErrClosed", func(t *testing.T) {
		r, err := New(Config{
			Enabled:    true,
			ListenAddr: "127.0.0.1:0",
			ServerAddr: "apis.example.com:443",
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("first Start: %v", err)
		}
		if err := r.Start(context.Background()); !errors.Is(err, ErrAlreadyStarted) {
			t.Fatalf("second Start = %v, want ErrAlreadyStarted", err)
		}
		if err := r.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := r.Start(context.Background()); !errors.Is(err, ErrClosed) {
			t.Fatalf("Start after Close = %v, want ErrClosed", err)
		}
	})

	t.Run("Run returns context.Canceled on ctx cancel and nil on explicit Close", func(t *testing.T) {
		r1, err := New(Config{
			Enabled:    true,
			ListenAddr: "127.0.0.1:0",
			ServerAddr: "apis.example.com:443",
		})
		if err != nil {
			t.Fatalf("New r1: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- r1.Run(ctx) }()

		waitForCondition(t, 2*time.Second, "r1 bound", func() bool { return r1.Addr() != nil })
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Run(ctx) err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Run(ctx) did not return after cancel")
		}

		r2, err := New(Config{
			Enabled:    true,
			ListenAddr: "127.0.0.1:0",
			ServerAddr: "apis.example.com:443",
		})
		if err != nil {
			t.Fatalf("New r2: %v", err)
		}
		errCh2 := make(chan error, 1)
		go func() { errCh2 <- r2.Run(context.Background()) }()

		waitForCondition(t, 2*time.Second, "r2 bound", func() bool { return r2.Addr() != nil })
		_ = r2.Close()
		select {
		case err := <-errCh2:
			if err != nil {
				t.Fatalf("Run after explicit Close err = %v, want nil", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not return after explicit Close")
		}
	})

	t.Run("concurrent Close and ctx cancellation with live connections", func(t *testing.T) {
		upLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen upstream: %v", err)
		}
		defer upLn.Close()
		go func() {
			for {
				c, err := upLn.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer conn.Close()
					_, _ = io.Copy(conn, conn)
				}(c)
			}
		}()

		r, err := New(Config{
			Enabled:    true,
			ListenAddr: "127.0.0.1:0",
			ServerAddr: upLn.Addr().String(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		if err := r.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}

		var clientConns []net.Conn
		for i := 0; i < 4; i++ {
			c, err := net.DialTimeout("tcp", r.Addr().String(), 2*time.Second)
			if err != nil {
				t.Fatalf("dial %d: %v", i, err)
			}
			clientConns = append(clientConns, c)
			_, _ = c.Write([]byte("ping"))
			var b [4]byte
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, _ = io.ReadFull(c, b[:])
		}
		defer func() {
			for _, c := range clientConns {
				_ = c.Close()
			}
		}()

		var closeWG sync.WaitGroup
		closeWG.Add(5)
		go func() {
			defer closeWG.Done()
			cancel()
		}()
		for i := 0; i < 4; i++ {
			go func() {
				defer closeWG.Done()
				_ = r.Close()
			}()
		}
		closeWG.Wait()

		if got := r.Stats().ActiveConnections; got != 0 {
			t.Fatalf("ActiveConnections after Close = %d, want 0", got)
		}
	})
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

// --- Test doubles for deterministic half-close and acceptLoop testing ---

type halfCloseTimeoutErr struct{}

func (halfCloseTimeoutErr) Error() string   { return "i/o timeout" }
func (halfCloseTimeoutErr) Timeout() bool   { return true }
func (halfCloseTimeoutErr) Temporary() bool { return true }

type uniHalf struct {
	mu            sync.Mutex
	buf           []byte
	maxBuf        int // 0 means unbounded
	closed        bool
	readDeadline  time.Time
	writeDeadline time.Time
	changed       chan struct{}
}

func newUniHalf(maxBuf int) *uniHalf {
	return &uniHalf{maxBuf: maxBuf, changed: make(chan struct{})}
}

func (h *uniHalf) broadcastLocked() {
	close(h.changed)
	h.changed = make(chan struct{})
}

func (h *uniHalf) Read(p []byte) (int, error) {
	for {
		h.mu.Lock()
		if len(h.buf) > 0 {
			n := copy(p, h.buf)
			h.buf = h.buf[n:]
			h.broadcastLocked()
			h.mu.Unlock()
			return n, nil
		}
		if h.closed {
			h.mu.Unlock()
			return 0, io.EOF
		}
		dl := h.readDeadline
		ch := h.changed
		h.mu.Unlock()

		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, halfCloseTimeoutErr{}
			}
			timer := time.NewTimer(rem)
			select {
			case <-ch:
				timer.Stop()
			case <-timer.C:
				return 0, halfCloseTimeoutErr{}
			}
		} else {
			<-ch
		}
	}
}

func (h *uniHalf) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return total, net.ErrClosed
		}
		if h.maxBuf <= 0 {
			h.buf = append(h.buf, p...)
			total += len(p)
			p = nil
			h.broadcastLocked()
			h.mu.Unlock()
			return total, nil
		}
		space := h.maxBuf - len(h.buf)
		if space > 0 {
			chunk := len(p)
			if chunk > space {
				chunk = space
			}
			h.buf = append(h.buf, p[:chunk]...)
			total += chunk
			p = p[chunk:]
			h.broadcastLocked()
			h.mu.Unlock()
			continue
		}
		dl := h.writeDeadline
		ch := h.changed
		h.mu.Unlock()

		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return total, halfCloseTimeoutErr{}
			}
			timer := time.NewTimer(rem)
			select {
			case <-ch:
				timer.Stop()
			case <-timer.C:
				return total, halfCloseTimeoutErr{}
			}
		} else {
			<-ch
		}
	}
	return total, nil
}

func (h *uniHalf) Close() {
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		h.broadcastLocked()
	}
	h.mu.Unlock()
}

func (h *uniHalf) SetReadDeadline(t time.Time) {
	h.mu.Lock()
	h.readDeadline = t
	h.broadcastLocked()
	h.mu.Unlock()
}

func (h *uniHalf) SetWriteDeadline(t time.Time) {
	h.mu.Lock()
	h.writeDeadline = t
	h.broadcastLocked()
	h.mu.Unlock()
}

type halfCloseConn struct {
	rd *uniHalf
	wr *uniHalf
}

func newHalfCloseConnPair() (*halfCloseConn, *halfCloseConn) {
	return newBoundedHalfCloseConnPair(0)
}

func newBoundedHalfCloseConnPair(maxBuf int) (*halfCloseConn, *halfCloseConn) {
	aToB := newUniHalf(maxBuf)
	bToA := newUniHalf(maxBuf)
	return &halfCloseConn{rd: bToA, wr: aToB}, &halfCloseConn{rd: aToB, wr: bToA}
}

func (c *halfCloseConn) Read(p []byte) (int, error)  { return c.rd.Read(p) }
func (c *halfCloseConn) Write(p []byte) (int, error) { return c.wr.Write(p) }
func (c *halfCloseConn) CloseWrite() error           { c.wr.Close(); return nil }
func (c *halfCloseConn) Close() error                { c.rd.Close(); c.wr.Close(); return nil }
func (c *halfCloseConn) LocalAddr() net.Addr         { return dummyAddr("mem-local") }
func (c *halfCloseConn) RemoteAddr() net.Addr        { return dummyAddr("mem-remote") }
func (c *halfCloseConn) SetDeadline(t time.Time) error {
	c.rd.SetReadDeadline(t)
	c.wr.SetWriteDeadline(t)
	return nil
}
func (c *halfCloseConn) SetReadDeadline(t time.Time) error  { c.rd.SetReadDeadline(t); return nil }
func (c *halfCloseConn) SetWriteDeadline(t time.Time) error { c.wr.SetWriteDeadline(t); return nil }

type dummyAddr string

func (a dummyAddr) Network() string { return "tcp" }
func (a dummyAddr) String() string  { return string(a) }

type tempAcceptErr struct{}

func (tempAcceptErr) Error() string   { return "temporary accept error" }
func (tempAcceptErr) Timeout() bool   { return false }
func (tempAcceptErr) Temporary() bool { return true }

type scriptedListener struct {
	mu    sync.Mutex
	errs  []error
	idx   int
	calls atomic.Int64
}

func (l *scriptedListener) Accept() (net.Conn, error) {
	l.calls.Add(1)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.idx < len(l.errs) {
		err := l.errs[l.idx]
		l.idx++
		return nil, err
	}
	return nil, net.ErrClosed
}

func (l *scriptedListener) Close() error   { return nil }
func (l *scriptedListener) Addr() net.Addr { return dummyAddr("127.0.0.1:0") }
