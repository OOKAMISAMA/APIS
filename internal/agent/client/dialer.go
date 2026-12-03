package client

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// buildHTTPClients constructs HTTP clients for WSS dialing and HTTPS long
// polling that share the same proxy / relay-via / TLS transport configuration.
func buildHTTPClients(cfg *Config, serverURL *url.URL) (wsClient *http.Client, lpClient *http.Client, err error) {
	var baseTransport *http.Transport
	var customRoundTripper http.RoundTripper

	if cfg.HTTPClient != nil {
		if cfg.HTTPClient.Transport == nil {
			baseTransport = defaultTransport()
		} else if t, ok := cfg.HTTPClient.Transport.(*http.Transport); ok {
			baseTransport = t.Clone()
		} else {
			customRoundTripper = cfg.HTTPClient.Transport
		}
	} else {
		baseTransport = defaultTransport()
	}

	rejectRedirect := func(req *http.Request, via []*http.Request) error {
		if cfg.Logger != nil {
			var statusCode int
			if req != nil && req.Response != nil {
				statusCode = req.Response.StatusCode
			}
			var sourceURL string
			if len(via) > 0 && via[len(via)-1] != nil && via[len(via)-1].URL != nil {
				sourceURL = via[len(via)-1].URL.String()
			}
			var targetURL string
			if req != nil && req.URL != nil {
				targetURL = req.URL.String()
			}
			cfg.Logger.Warn("SECURITY WARNING: blocked HTTP redirect on agent client transport",
				"audit_event", "http_redirect_blocked",
				"node_id", cfg.NodeID,
				"status_code", statusCode,
				"source_url", sourceURL,
				"redirect_location", targetURL,
			)
		}
		return http.ErrUseLastResponse
	}

	if customRoundTripper != nil {
		if cfg.ProxyURL != "" || cfg.RelayViaAddr != "" || cfg.TLSConfig != nil {
			return nil, nil, fmt.Errorf("agent client: custom HTTPClient.Transport is not *http.Transport and cannot be combined with ProxyURL, RelayViaAddr, or TLSConfig")
		}
		wsClient = &http.Client{Transport: customRoundTripper, CheckRedirect: rejectRedirect}
		lpClient = &http.Client{Transport: customRoundTripper, CheckRedirect: rejectRedirect}
		return wsClient, lpClient, nil
	}

	// Apply custom TLS config if provided, cloning to avoid mutating caller state.
	if cfg.TLSConfig != nil {
		baseTransport.TLSClientConfig = cfg.TLSConfig.Clone()
	}

	// Ensure HTTP/1.1 is used for WebSocket upgrade compatibility over TLS.
	// Long polling also works cleanly over HTTP/1.1 on the shared transport.
	baseTransport.ForceAttemptHTTP2 = false
	baseTransport.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)

	baseDialer := &net.Dialer{
		Timeout:   cfg.DialTimeout,
		KeepAlive: 30 * time.Second,
	}

	switch {
	case cfg.RelayViaAddr != "":
		// L4 blind relay: dial the relay TCP address while keeping ServerURL's
		// hostname for TLS SNI and HTTP Host header.
		relayAddr := cfg.RelayViaAddr
		baseTransport.Proxy = nil
		baseTransport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return baseDialer.DialContext(ctx, network, relayAddr)
		}
		if baseTransport.TLSClientConfig == nil {
			baseTransport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		if baseTransport.TLSClientConfig.ServerName == "" {
			baseTransport.TLSClientConfig.ServerName = serverURL.Hostname()
		}

	case cfg.ProxyURL != "":
		if err := configureProxy(baseTransport, baseDialer, cfg.ProxyURL); err != nil {
			return nil, nil, err
		}

	default:
		// If the caller didn't pass a custom HTTPClient with a custom DialContext,
		// use our baseDialer with DialTimeout.
		if cfg.HTTPClient == nil || baseTransport.DialContext == nil {
			baseTransport.DialContext = baseDialer.DialContext
		}
	}

	// Both clients intentionally leave Timeout=0 because per-operation contexts
	// enforce exact timeouts (DialTimeout, AuthTimeout, LongPollTimeout, ReportTimeout).
	// Both strictly refuse HTTP 3xx redirects to prevent credential leakage and
	// cross-origin command hijacking.
	wsClient = &http.Client{Transport: baseTransport, CheckRedirect: rejectRedirect}
	lpClient = &http.Client{Transport: baseTransport, CheckRedirect: rejectRedirect}
	return wsClient, lpClient, nil
}

func defaultTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil, // Explicitly disable HTTP_PROXY/HTTPS_PROXY; only use proxy_url when configured.
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
}

func configureProxy(transport *http.Transport, baseDialer *net.Dialer, rawProxyURL string) error {
	parsed, err := url.Parse(rawProxyURL)
	if err != nil {
		return fmt.Errorf("agent client: invalid ProxyURL %q: %w", rawProxyURL, err)
	}
	if parsed.Host == "" {
		return fmt.Errorf("agent client: ProxyURL %q missing host", rawProxyURL)
	}

	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "http", "https":
		transport.Proxy = http.ProxyURL(parsed)
		transport.DialContext = baseDialer.DialContext
		return nil

	case "socks5", "socks5h":
		proxyDialer, err := proxy.FromURL(parsed, baseDialer)
		if err != nil {
			return fmt.Errorf("agent client: create SOCKS5 dialer for %q: %w", rawProxyURL, err)
		}
		transport.Proxy = nil
		if cd, ok := proxyDialer.(proxy.ContextDialer); ok {
			transport.DialContext = cd.DialContext
		} else {
			transport.DialContext = dialContextAdapter(proxyDialer)
		}
		return nil

	default:
		return fmt.Errorf("agent client: unsupported ProxyURL scheme %q", parsed.Scheme)
	}
}

func dialContextAdapter(d proxy.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		type dialResult struct {
			conn net.Conn
			err  error
		}
		ch := make(chan dialResult, 1)
		go func() {
			conn, err := d.Dial(network, addr)
			ch <- dialResult{conn: conn, err: err}
		}()

		select {
		case <-ctx.Done():
			go func() {
				if res := <-ch; res.conn != nil {
					_ = res.conn.Close()
				}
			}()
			return nil, ctx.Err()
		case res := <-ch:
			return res.conn, res.err
		}
	}
}
