package updater

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/agent/client"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

const downloadCopyBufferBytes = 32 * 1024 // O(32 KiB) constant memory streaming buffer

var defaultDownloadBackoffs = []time.Duration{
	2 * time.Second,
	5 * time.Second,
}

type downloadHTTPErrorBody struct {
	Code  string `json:"code"`
	Error string `json:"error"`
}

// ProgressFunc receives throttled download progress snapshots.
type ProgressFunc func(bytesDownloaded, totalBytes int64, pct int)

// DownloadBinary streams the upgrade binary from downloader into destPath with
// O(32 KiB) memory, strict FileSize+1 bounding, constant-time SHA-256 checking,
// and up to 2 backoff retries strictly for transient network / 502-504 errors.
// Deterministic errors (including HTTP 409 asset_changed, 3xx redirects, 4xx,
// size overflow, and SHA-256 mismatch) abort immediately without retrying.
func DownloadBinary(
	ctx context.Context,
	downloader Downloader,
	req protocol.UpgradeReqPayload,
	destPath string,
	attemptTimeout time.Duration,
	backoffs []time.Duration,
	nowFn func() time.Time,
	onProgress ProgressFunc,
) (string, int64, *CodedError) {
	if downloader == nil {
		return "", 0, newCodedError(ErrCodeDownloadFailed, "nil downloader", nil)
	}
	if attemptTimeout <= 0 {
		attemptTimeout = DefaultDownloadAttemptTimeout
	}
	if len(backoffs) == 0 {
		backoffs = defaultDownloadBackoffs
	}
	if nowFn == nil {
		nowFn = time.Now
	}

	maxRetries := protocol.DefaultUpgradeDownloadRetry
	if len(backoffs) < maxRetries {
		maxRetries = len(backoffs)
	}

	expiresAt := time.UnixMilli(req.ExpiresAt)
	var lastErr *CodedError

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if ctx.Err() != nil {
			_ = os.Remove(destPath)
			return "", 0, newCodedError(ErrCodeDownloadFailed, "download canceled", ctx.Err())
		}
		remaining := expiresAt.Sub(nowFn())
		if remaining <= 0 {
			_ = os.Remove(destPath)
			return "", 0, newCodedError(ErrCodeUpgradeExpired, "upgrade ticket expired before download completed", nil)
		}

		perAttempt := attemptTimeout
		if remaining < perAttempt {
			perAttempt = remaining
		}

		actualSHA, written, retryable, cerr := downloadAttempt(ctx, downloader, req, destPath, perAttempt, nowFn, onProgress)
		if cerr == nil {
			return actualSHA, written, nil
		}
		lastErr = cerr
		_ = os.Remove(destPath)

		if !retryable || attempt >= maxRetries || ctx.Err() != nil {
			return "", 0, lastErr
		}

		wait := backoffs[attempt]
		if rem := expiresAt.Sub(nowFn()); rem <= wait {
			return "", 0, lastErr
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", 0, newCodedError(ErrCodeDownloadFailed, "download canceled during retry backoff", ctx.Err())
		case <-timer.C:
		}
	}

	return "", 0, lastErr
}

func downloadAttempt(
	parentCtx context.Context,
	downloader Downloader,
	req protocol.UpgradeReqPayload,
	destPath string,
	timeout time.Duration,
	nowFn func() time.Time,
	onProgress ProgressFunc,
) (actualSHA string, written int64, retryable bool, cerr *CodedError) {
	reqCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	resp, err := downloader.DoSignedAgentGET(reqCtx, req.DownloadPath)
	if err != nil {
		if errors.Is(err, client.ErrRedirectBlocked) {
			return "", 0, false, newCodedError(ErrCodeRedirectBlocked, fmt.Sprintf("HTTP redirect blocked: %v", err), err)
		}
		if parentCtx.Err() != nil {
			return "", 0, false, newCodedError(ErrCodeDownloadFailed, "download canceled", parentCtx.Err())
		}
		if errors.Is(err, client.ErrInsecureTransport) || errors.Is(err, client.ErrAuthFailed) || errors.Is(err, protocol.ErrRevoked) {
			return "", 0, false, newCodedError(ErrCodeDownloadFailed, fmt.Sprintf("download rejected: %v", err), err)
		}
		// Transient dial/network/per-attempt timeout error is eligible for retry.
		return "", 0, true, newCodedError(ErrCodeDownloadFailed, fmt.Sprintf("download request failed: %v", err), err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return "", 0, false, newCodedError(ErrCodeRedirectBlocked, fmt.Sprintf("unexpected HTTP %d redirect blocked", resp.StatusCode), client.ErrRedirectBlocked)
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, MaxErrorBodyBytes))
		var errResp downloadHTTPErrorBody
		_ = json.Unmarshal(body, &errResp)

		switch resp.StatusCode {
		case http.StatusConflict:
			if strings.EqualFold(strings.TrimSpace(errResp.Code), ErrCodeAssetChanged) {
				msg := strings.TrimSpace(errResp.Error)
				if msg == "" {
					msg = "release asset changed on disk since upgrade was dispatched"
				}
				return "", 0, false, newCodedError(ErrCodeAssetChanged, msg, ErrAssetChanged)
			}
			msg := strings.TrimSpace(errResp.Error)
			if msg == "" {
				msg = "upgrade download rejected with HTTP 409"
			}
			return "", 0, false, newCodedError(ErrCodeDownloadFailed, msg, nil)

		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return "", 0, true, newCodedError(ErrCodeDownloadFailed, fmt.Sprintf("transient HTTP %d from server", resp.StatusCode), nil)

		default:
			msg := strings.TrimSpace(errResp.Error)
			if msg == "" {
				msg = fmt.Sprintf("download failed with HTTP %d", resp.StatusCode)
			}
			return "", 0, false, newCodedError(ErrCodeDownloadFailed, msg, nil)
		}
	}

	// Remove any stale file at destPath and recreate exclusively with 0700.
	_ = os.Remove(destPath)
	f, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return "", 0, false, newCodedError(ErrCodeApplyFailed, fmt.Sprintf("create temp binary %q: %v", destPath, err), err)
	}
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()

	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, req.FileSize+1)
	buf := make([]byte, downloadCopyBufferBytes)

	var (
		lastPct  = -1
		lastEmit = time.Time{}
	)
	for {
		n, readErr := limited.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > req.FileSize {
				return "", written, false, newCodedError(ErrCodeSizeMismatch, fmt.Sprintf("downloaded bytes exceeded expected file_size %d", req.FileSize), nil)
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return "", written, false, newCodedError(ErrCodeApplyFailed, fmt.Sprintf("write temp binary: %v", werr), werr)
			}
			_, _ = hasher.Write(buf[:n])

			if onProgress != nil && req.FileSize > 0 {
				pct := int((written * 100) / req.FileSize)
				if pct > 100 {
					pct = 100
				}
				now := nowFn()
				if lastPct < 0 || pct == 100 || pct-lastPct >= 10 || now.Sub(lastEmit) >= time.Second {
					lastPct = pct
					lastEmit = now
					onProgress(written, req.FileSize, pct)
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			if parentCtx.Err() != nil {
				return "", written, false, newCodedError(ErrCodeDownloadFailed, "download canceled while reading stream", parentCtx.Err())
			}
			// Stream interruption (TCP reset, unexpected EOF, per-attempt timeout) is retryable.
			return "", written, true, newCodedError(ErrCodeDownloadFailed, fmt.Sprintf("download stream interrupted after %d/%d bytes: %v", written, req.FileSize, readErr), readErr)
		}
	}

	if written < req.FileSize {
		// Premature EOF before expected Content-Length -> transient stream cut, retryable.
		return "", written, true, newCodedError(ErrCodeSizeMismatch, fmt.Sprintf("truncated download: got %d bytes, expected %d", written, req.FileSize), io.ErrUnexpectedEOF)
	}

	if err := f.Sync(); err != nil {
		return "", written, false, newCodedError(ErrCodeApplyFailed, fmt.Sprintf("fsync temp binary: %v", err), err)
	}
	if err := f.Close(); err != nil {
		f = nil
		return "", written, false, newCodedError(ErrCodeApplyFailed, fmt.Sprintf("close temp binary: %v", err), err)
	}
	f = nil

	actualSHA = hex.EncodeToString(hasher.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(actualSHA), []byte(strings.ToLower(req.SHA256))) != 1 {
		return actualSHA, written, false, newCodedError(ErrCodeChecksumMismatch, "downloaded binary SHA-256 mismatch", nil)
	}
	return actualSHA, written, false, nil
}
