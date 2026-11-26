package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	acceptBackoffInitial = 5 * time.Millisecond
	acceptBackoffMax     = 1 * time.Second
)

// Stats holds a thread-safe point-in-time snapshot of relay counters.
//
// BytesUpstream and BytesDownstream are incremented when each direction's
// io.Copy finishes so the forwarding path passes raw *net.TCPConn values
// directly to io.Copy (preserving Linux splice(2) zero-copy behavior).
type Stats struct {
	ActiveConnections int64
	TotalAccepted     int64
	TotalRejected     int64
	TotalDialErrors   int64
	BytesUpstream     int64
	BytesDownstream   int64
}

// Relay is a directional L4 TCP/TLS blind-forwarding relay.
//
// It binds strictly to a configured internal IP address, enforces a bounded
// concurrent connection limit, and forwards raw TCP byte streams exclusively
// to the hardcoded server.addr without inspecting client bytes or terminating
// TLS.
type Relay struct {
	cfg        Config
	targetAddr string
	target     serverTarget
	sem        chan struct{}

	// Optional unexported hooks used solely by package-internal tests.
	listenFn func(ctx context.Context, network, address string) (net.Listener, error)
	dialFn   func(ctx context.Context, network, address string) (net.Conn, error)

	mu          sync.Mutex
	starting    bool
	started     bool
	closed      bool
	ln          net.Listener
	listenAddr  net.Addr
	boundIP     netip.Addr // canonical (zone stripped and unmapped), set before acceptLoop starts
	boundPort   uint16     // bound listener port, set before acceptLoop starts
	runCancel   context.CancelFunc
	stopAfter   func() bool
	doneCh      chan struct{}
	acceptErr   error
	activeConns map[net.Conn]struct{}

	wg sync.WaitGroup

	activeConnections atomic.Int64
	totalAccepted     atomic.Int64
	totalRejected     atomic.Int64
	totalDialErrors   atomic.Int64
	bytesUpstream     atomic.Int64
	bytesDownstream   atomic.Int64
}

// New validates cfg and constructs an unstarted Relay whose forwarding target
// is immutably bound to cfg.ServerAddr.
func New(cfg Config) (*Relay, error) {
	norm, _, target, err := cfg.validateAndNormalize()
	if err != nil {
		return nil, err
	}

	return &Relay{
		cfg:         norm,
		targetAddr:  target.raw,
		target:      target,
		sem:         make(chan struct{}, norm.MaxConnections),
		activeConns: make(map[net.Conn]struct{}),
	}, nil
}

// TargetAddr returns the immutable server.addr forwarding target.
func (r *Relay) TargetAddr() string {
	return r.targetAddr
}

// Addr returns the bound listener address after Start succeeds, or nil if the
// relay has not started. It remains readable after Close.
func (r *Relay) Addr() net.Addr {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listenAddr
}

// Stats returns a point-in-time snapshot of relay counters.
func (r *Relay) Stats() Stats {
	return Stats{
		ActiveConnections: r.activeConnections.Load(),
		TotalAccepted:     r.totalAccepted.Load(),
		TotalRejected:     r.totalRejected.Load(),
		TotalDialErrors:   r.totalDialErrors.Load(),
		BytesUpstream:     r.bytesUpstream.Load(),
		BytesDownstream:   r.bytesDownstream.Load(),
	}
}

// Start binds the configured internal TCP listener and starts the background
// accept loop. Canceling ctx triggers shutdown; callers should still call Close
// to wait synchronously for all relay goroutines and connections to exit.
func (r *Relay) Start(ctx context.Context) error {
	if ctx == nil {
		return errors.New("relay: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return ErrClosed
	}
	if r.started || r.starting {
		r.mu.Unlock()
		return ErrAlreadyStarted
	}
	r.starting = true
	r.mu.Unlock()

	listenFn := r.listenFn
	if listenFn == nil {
		lc := net.ListenConfig{KeepAlive: r.cfg.KeepAlive}
		listenFn = lc.Listen
	}
	ln, err := listenFn(ctx, "tcp", r.cfg.ListenAddr)
	if err != nil {
		r.clearStarting()
		return fmt.Errorf("relay: listen on %q: %w", r.cfg.ListenAddr, err)
	}

	boundIP, boundPort, err := r.checkBoundSelfLoop(ln.Addr())
	if err != nil {
		r.clearStarting()
		_ = ln.Close()
		return err
	}

	r.mu.Lock()
	if r.closed {
		r.starting = false
		r.mu.Unlock()
		_ = ln.Close()
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		r.starting = false
		r.mu.Unlock()
		_ = ln.Close()
		return err
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	r.starting = false
	r.started = true
	r.ln = ln
	r.listenAddr = ln.Addr()
	r.boundIP = boundIP
	r.boundPort = boundPort
	r.runCancel = runCancel
	r.doneCh = make(chan struct{})
	// context.AfterFunc runs its callback in a separate goroutine, so registering
	// it under r.mu cannot deadlock while guaranteeing closeInternal sees r.ln
	// and r.wg.Add(1) before it can proceed.
	r.stopAfter = context.AfterFunc(ctx, func() {
		r.closeInternal(true)
	})
	r.wg.Add(1)
	r.mu.Unlock()

	r.cfg.Logger.Info("relay started",
		"listen_addr", ln.Addr().String(),
		"target_addr", r.targetAddr,
		"max_connections", r.cfg.MaxConnections,
	)

	go r.acceptLoop(runCtx, ln)
	return nil
}

// Run starts the relay and blocks until ctx is canceled, Close is called, or
// the listener encounters a fatal error. Before returning, Run waits for all
// active relayed connections and goroutines to terminate cleanly.
func (r *Relay) Run(ctx context.Context) error {
	if err := r.Start(ctx); err != nil {
		return err
	}

	<-r.doneCh
	_ = r.Close()

	// Check fatal acceptErr before ctx.Err() because acceptErr is only ever
	// recorded when a non-shutdown listener error caused acceptLoop to abort;
	// a subsequent ctx cancellation during drain must not mask it.
	r.mu.Lock()
	acceptErr := r.acceptErr
	r.mu.Unlock()
	if acceptErr != nil {
		return acceptErr
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// Close shuts down the listener and all active relayed connections, then waits
// synchronously until all relay goroutines have exited. Close is idempotent and
// safe to call concurrently.
func (r *Relay) Close() error {
	r.closeInternal(false)
	r.wg.Wait()
	return nil
}

func (r *Relay) clearStarting() {
	r.mu.Lock()
	r.starting = false
	r.mu.Unlock()
}

func (r *Relay) isClosed() bool {
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	return closed
}

func (r *Relay) closeInternal(fromAfterFunc bool) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	ln := r.ln
	r.ln = nil
	runCancel := r.runCancel
	r.runCancel = nil
	stopAfter := r.stopAfter
	r.stopAfter = nil

	var conns []net.Conn
	if len(r.activeConns) > 0 {
		conns = make([]net.Conn, 0, len(r.activeConns))
		for c := range r.activeConns {
			conns = append(conns, c)
		}
		clear(r.activeConns)
	}
	r.mu.Unlock()

	if !fromAfterFunc && stopAfter != nil {
		stopAfter()
	}
	if runCancel != nil {
		runCancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
	for _, c := range conns {
		_ = c.Close()
	}
}

func (r *Relay) checkBoundSelfLoop(bound net.Addr) (netip.Addr, uint16, error) {
	if bound == nil {
		return netip.Addr{}, 0, nil
	}
	host, portStr, err := net.SplitHostPort(bound.String())
	if err != nil {
		return netip.Addr{}, 0, nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, 0, nil
	}
	port, err := parseStrictPort(portStr, false)
	if err != nil {
		return netip.Addr{}, 0, nil
	}
	if isSelfLoop(r.target, ip, port) {
		return netip.Addr{}, 0, fmt.Errorf("%w: bound listen_addr %q loops back to server.addr %q", ErrInvalidServerAddr, bound.String(), r.targetAddr)
	}
	return ip.WithZone("").Unmap(), port, nil
}

// validateDialTarget checks the resolved ip:port right before connect() via
// net.Dialer.Control so DNS rebinding or /etc/hosts aliases cannot redirect
// outbound dials to unspecified, multicast/broadcast, or the relay's own listener.
func (r *Relay) validateDialTarget(address string) error {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid resolved target %q: %v", ErrInvalidServerAddr, address, err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: invalid resolved target IP %q: %v", ErrInvalidServerAddr, host, err)
	}
	canonical := ip.WithZone("").Unmap()
	if canonical.IsUnspecified() {
		return fmt.Errorf("%w: resolved target IP %q is unspecified", ErrInvalidServerAddr, host)
	}
	if isMulticastOrBroadcast(canonical) {
		return fmt.Errorf("%w: resolved target IP %q is multicast or broadcast", ErrInvalidServerAddr, host)
	}
	port, err := parseStrictPort(portStr, false)
	if err != nil {
		return fmt.Errorf("%w: invalid resolved target port %q: %v", ErrInvalidServerAddr, portStr, err)
	}
	if r.boundPort != 0 && port == r.boundPort && r.boundIP.IsValid() && canonical == r.boundIP {
		return fmt.Errorf("%w: resolved target %q loops back to relay listen_addr", ErrInvalidServerAddr, address)
	}
	return nil
}

func (r *Relay) trackConn(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	r.activeConns[c] = struct{}{}
	return true
}

func (r *Relay) untrackConn(c net.Conn) {
	r.mu.Lock()
	delete(r.activeConns, c)
	r.mu.Unlock()
}

func (r *Relay) acceptLoop(runCtx context.Context, ln net.Listener) {
	defer r.wg.Done()
	defer close(r.doneCh)

	var tempDelay time.Duration

	for {
		inConn, err := ln.Accept()
		if err != nil {
			if r.isClosed() || runCtx.Err() != nil {
				return
			}
			if isTemporaryAcceptError(err) {
				if tempDelay == 0 {
					tempDelay = acceptBackoffInitial
				} else {
					tempDelay *= 2
					if tempDelay > acceptBackoffMax {
						tempDelay = acceptBackoffMax
					}
				}
				r.cfg.Logger.Warn("relay accept transient error; backing off",
					"delay", tempDelay,
					"err", err,
				)
				timer := time.NewTimer(tempDelay)
				select {
				case <-runCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				continue
			}

			r.mu.Lock()
			if !r.closed && r.acceptErr == nil {
				r.acceptErr = err
			}
			r.mu.Unlock()

			r.cfg.Logger.Error("relay listener fatal accept error", "err", err)
			r.closeInternal(false)
			return
		}
		tempDelay = 0

		// Acquire a bounded concurrency slot BEFORE spawning a goroutine or
		// dialing server.addr to protect against connection floods and slow dials.
		select {
		case r.sem <- struct{}{}:
		default:
			r.totalRejected.Add(1)
			r.cfg.Logger.Warn("relay connection rejected: max_connections reached",
				"remote_addr", addrString(inConn.RemoteAddr()),
				"max_connections", r.cfg.MaxConnections,
			)
			_ = inConn.Close()
			continue
		}

		if !r.trackConn(inConn) {
			<-r.sem
			_ = inConn.Close()
			return
		}

		r.totalAccepted.Add(1)
		r.activeConnections.Add(1)
		r.wg.Add(1)
		go r.handleConn(runCtx, inConn)
	}
}

func (r *Relay) handleConn(runCtx context.Context, inConn net.Conn) {
	defer func() {
		r.untrackConn(inConn)
		_ = inConn.Close()
		r.activeConnections.Add(-1)
		<-r.sem
		r.wg.Done()
	}()

	configureTCPConn(inConn, r.cfg.KeepAlive)

	// Immediately dial the hardcoded server.addr without reading a single byte
	// from inConn. This makes proxy header parsing / SSRF impossible by design.
	dialFn := r.dialFn
	if dialFn == nil {
		dialer := &net.Dialer{
			Timeout:   r.cfg.DialTimeout,
			KeepAlive: r.cfg.KeepAlive,
			Control: func(_, address string, _ syscall.RawConn) error {
				return r.validateDialTarget(address)
			},
		}
		dialFn = dialer.DialContext
	}
	dialCtx, dialCancel := context.WithTimeout(runCtx, r.cfg.DialTimeout)
	outConn, err := dialFn(dialCtx, "tcp", r.targetAddr)
	dialCancel()
	if err != nil {
		if runCtx.Err() == nil {
			r.totalDialErrors.Add(1)
			r.cfg.Logger.Warn("relay failed to dial hardcoded server.addr",
				"target_addr", r.targetAddr,
				"remote_addr", addrString(inConn.RemoteAddr()),
				"err", err,
			)
		}
		return
	}

	if !r.trackConn(outConn) {
		_ = outConn.Close()
		return
	}
	defer func() {
		r.untrackConn(outConn)
		_ = outConn.Close()
	}()

	configureTCPConn(outConn, r.cfg.KeepAlive)

	// Pure L4 bidirectional raw byte-stream forwarding via io.Copy directly on
	// the underlying net.Conn instances (no TLS, no HTTP, no wrappers).
	r.pipeConns(inConn, outConn)
}

func (r *Relay) pipeConns(inConn, outConn net.Conn) {
	var copyWG sync.WaitGroup
	copyWG.Add(2)

	// Downstream -> Server (upstream direction)
	go func() {
		defer copyWG.Done()
		n, copyErr := io.Copy(outConn, inConn)
		if n > 0 {
			r.bytesUpstream.Add(n)
		}
		if copyErr == nil {
			if !closeWrite(outConn) {
				_ = outConn.Close()
			}
			deadline := time.Now().Add(r.cfg.HalfCloseWait)
			// Bound BOTH the reverse read (server -> relay) AND the reverse
			// write (relay -> client) so a half-closed peer that stops reading
			// (TCP zero-window) cannot pin a max_connections slot indefinitely.
			_ = outConn.SetReadDeadline(deadline)
			_ = inConn.SetWriteDeadline(deadline)
		} else {
			_ = outConn.Close()
			_ = inConn.Close()
		}
	}()

	// Server -> Downstream (downstream direction)
	go func() {
		defer copyWG.Done()
		n, copyErr := io.Copy(inConn, outConn)
		if n > 0 {
			r.bytesDownstream.Add(n)
		}
		if copyErr == nil {
			if !closeWrite(inConn) {
				_ = inConn.Close()
			}
			deadline := time.Now().Add(r.cfg.HalfCloseWait)
			_ = inConn.SetReadDeadline(deadline)
			_ = outConn.SetWriteDeadline(deadline)
		} else {
			_ = inConn.Close()
			_ = outConn.Close()
		}
	}()

	copyWG.Wait()
}

type closeWriter interface {
	CloseWrite() error
}

func closeWrite(c net.Conn) bool {
	cw, ok := c.(closeWriter)
	if !ok {
		return false
	}
	return cw.CloseWrite() == nil
}

func configureTCPConn(conn net.Conn, keepAlive time.Duration) {
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		return
	}
	if keepAlive < 0 {
		_ = tc.SetKeepAlive(false)
		return
	}
	if keepAlive > 0 {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(keepAlive)
	}
}

type temporaryError interface {
	Temporary() bool
}

func isTemporaryAcceptError(err error) bool {
	var te temporaryError
	return errors.As(err, &te) && te.Temporary()
}

func addrString(a net.Addr) string {
	if a == nil {
		return "<nil>"
	}
	return a.String()
}
