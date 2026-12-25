package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// Sender executes outbound webhook HTTP POSTs strictly through netguard.SafeRoundTripper.
type Sender struct {
	HTTPTimeout     time.Duration
	MaxBodyBytes    int64
	Resolver        netguard.Resolver
	ProxyFunc       func(*http.Request) (*url.URL, error)
	TLSClientConfig *tls.Config
}

// NewSender creates a Sender with hardened Phase 3A defaults (10s timeout, 4 KiB body cap).
func NewSender() *Sender {
	return &Sender{
		HTTPTimeout:  DefaultHTTPTimeout,
		MaxBodyBytes: MaxResponseBodyBytes,
	}
}

// SendOutcome describes the result of a single outbound HTTP delivery attempt.
type SendOutcome struct {
	Success      bool
	Retryable    bool
	HTTPStatus   int
	ErrorMessage string
	Err          error
	DurationMS   int64
}

// Send performs one outbound HTTP attempt with PolicyStrict, ProviderTypeOpenAI,
// RequireHTTPS=false, DisableRedirects, 10s per-attempt timeout, and a 4 KiB
// response body read cap. HTTP 3xx responses are treated as explicit SSRF redirect
// block failures and are never retried.
func (s *Sender) Send(
	ctx context.Context,
	req *RenderedRequest,
	allowedPrivateCIDRs []string,
) SendOutcome {
	start := time.Now()
	if req == nil {
		return SendOutcome{
			Success:      false,
			Retryable:    false,
			ErrorMessage: "nil rendered request",
			Err:          ErrInvalidChannelConfig,
		}
	}

	timeout := s.HTTPTimeout
	if timeout <= 0 {
		timeout = DefaultHTTPTimeout
	}
	maxBody := s.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = MaxResponseBodyBytes
	}

	var allowlist *netguard.Allowlist
	if len(allowedPrivateCIDRs) > 0 {
		var err error
		allowlist, err = netguard.ParseAllowedPrivateHosts(allowedPrivateCIDRs...)
		if err != nil {
			return SendOutcome{
				Success:      false,
				Retryable:    false,
				ErrorMessage: RedactError(err, req.RedactSecrets...),
				Err:          err,
				DurationMS:   time.Since(start).Milliseconds(),
			}
		}
	}

	// M-01: Disable implicit environment proxies (HTTP_PROXY/HTTPS_PROXY) so every
	// outbound webhook delivery uses netguard's IP-pinned directTransport and cannot
	// suffer proxy-side DNS rebinding TOCTOU.
	disableProxy := func(*http.Request) (*url.URL, error) { return nil, nil }

	rt, err := netguard.NewSafeRoundTripper(netguard.ClientOptions{
		Policy:                netguard.PolicyStrict,
		ProviderType:          store.ProviderTypeOpenAI,
		Allowlist:             allowlist,
		RequireHTTPS:          false,
		Timeout:               timeout,
		DialTimeout:           timeout,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		Resolver:              s.Resolver,
		ProxyFunc:             disableProxy,
		TLSClientConfig:       s.TLSClientConfig,
	})
	if err != nil {
		return SendOutcome{
			Success:      false,
			Retryable:    false,
			ErrorMessage: RedactError(err, req.RedactSecrets...),
			Err:          err,
			DurationMS:   time.Since(start).Milliseconds(),
		}
	}
	defer rt.CloseIdleConnections()

	client := &http.Client{
		Transport:     rt,
		Timeout:       timeout,
		CheckRedirect: netguard.DisableRedirects,
	}

	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(attemptCtx, req.Method, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return SendOutcome{
			Success:      false,
			Retryable:    false,
			ErrorMessage: RedactError(err, req.RedactSecrets...),
			Err:          err,
			DurationMS:   time.Since(start).Milliseconds(),
		}
	}
	for k, vals := range req.Headers {
		for _, v := range vals {
			httpReq.Header.Add(k, v)
		}
	}

	resp, err := client.Do(httpReq)
	durationMS := time.Since(start).Milliseconds()
	if err != nil {
		retryable := ctx.Err() == nil && !isNonRetryableNetguardErr(err)
		return SendOutcome{
			Success:      false,
			Retryable:    retryable,
			ErrorMessage: RedactError(err, req.RedactSecrets...),
			Err:          err,
			DurationMS:   durationMS,
		}
	}
	defer func() { _ = resp.Body.Close() }()

	// Read at most 4 KiB from response body to prevent memory amplification.
	bodyBytes, _, _ := netguard.ReadLimitedBody(resp.Body, maxBody)

	// netguard.DisableRedirects returns http.ErrUseLastResponse so client.Do returns
	// the 3xx response with err == nil. Explicitly reject 3xx as an SSRF redirect block
	// and never retry (nor leak the Location header).
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return SendOutcome{
			Success:      false,
			Retryable:    false,
			HTTPStatus:   resp.StatusCode,
			ErrorMessage: fmt.Sprintf("redirect blocked by ssrf policy (http %d)", resp.StatusCode),
			Err:          fmt.Errorf("http %d: %w", resp.StatusCode, ErrRedirectBlocked),
			DurationMS:   durationMS,
		}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return SendOutcome{
			Success:    true,
			Retryable:  false,
			HTTPStatus: resp.StatusCode,
			DurationMS: durationMS,
		}
	}

	snippet := strings.TrimSpace(string(bodyBytes))
	errMsg := fmt.Sprintf("http %d", resp.StatusCode)
	if snippet != "" {
		errMsg = fmt.Sprintf("http %d: %s", resp.StatusCode, snippet)
	}
	errMsg = netguard.TruncateUTF8(RedactText(errMsg, req.RedactSecrets...), MaxErrorMessageBytes)

	retryable := isRetryableHTTPStatus(resp.StatusCode)
	return SendOutcome{
		Success:      false,
		Retryable:    retryable,
		HTTPStatus:   resp.StatusCode,
		ErrorMessage: errMsg,
		Err:          fmt.Errorf("webhook delivery failed with %s", errMsg),
		DurationMS:   durationMS,
	}
}

func isRetryableHTTPStatus(code int) bool {
	if code == http.StatusRequestTimeout || code == http.StatusTooManyRequests {
		return true
	}
	return code >= 500
}

func isNonRetryableNetguardErr(err error) bool {
	if err == nil {
		return false
	}
	for _, target := range []error{
		netguard.ErrBlockedIP,
		netguard.ErrBlockedHost,
		netguard.ErrPrivateNetworkNotAllowed,
		netguard.ErrBlockedScheme,
		netguard.ErrUserinfoNotAllowed,
		netguard.ErrInvalidTargetURL,
		netguard.ErrHTTPSRequired,
		netguard.ErrBlockedProxy,
		netguard.ErrInvalidPolicy,
		netguard.ErrInvalidAllowlistEntry,
		ErrRedirectBlocked,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}
