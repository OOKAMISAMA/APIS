package hub

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
)

const upgradeDownloadWriteDeadline = 180 * time.Second

type upgradeDownloadError struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// handleUpgradeDownload serves GET /api/v1/agent/upgrades/{upgradeId}/binary.
// Security invariants:
//   - Enforces full HMAC-SHA256 authentication, empty query string, ±5m clock
//     skew, nonce anti-replay, and signed revocation notices via authenticateHTTPRequest.
//   - Enforces strict node ownership via DownloadAuthorizer (IDOR returns 404).
//   - Enforces TOCTOU asset integrity via ReleaseCatalog.OpenVerifiedAsset
//     (disk swap/deletion/size mismatch returns 409 {"code":"asset_changed"}).
//   - Sets explicit per-request 180s write deadline via http.ResponseController.
func (h *Hub) handleUpgradeDownload(w http.ResponseWriter, r *http.Request) {
	authCtx, now, err := h.verifyHTTPRequestAuth(r, nil)
	if err != nil {
		h.writeAuthError(w, r, err)
		return
	}

	upgradeID := strings.TrimSpace(r.PathValue("upgradeId"))
	if err := protocol.ValidateUpgradeID(upgradeID); err != nil {
		writeJSON(w, http.StatusBadRequest, upgradeDownloadError{
			Error: "invalid upgrade id",
			Code:  "invalid_upgrade_id",
		})
		return
	}

	if err := h.recordHTTPRequestNonce(authCtx, now); err != nil {
		h.writeAuthError(w, r, err)
		return
	}

	cb := h.getUpgradeCallbacks()
	if cb.DownloadAuthorizer == nil || cb.ReleaseCatalog == nil {
		writeJSON(w, http.StatusServiceUnavailable, upgradeDownloadError{
			Error: "agent upgrade download service unavailable",
			Code:  "service_unavailable",
		})
		return
	}

	authz, err := cb.DownloadAuthorizer(r.Context(), authCtx.node.ID, upgradeID)
	if err != nil {
		switch {
		case errors.Is(err, ErrUpgradeNotFound):
			writeJSON(w, http.StatusNotFound, upgradeDownloadError{
				Error: "upgrade task not found",
				Code:  "not_found",
			})
		case errors.Is(err, ErrUpgradeNotDownloadable):
			writeJSON(w, http.StatusConflict, upgradeDownloadError{
				Error: "upgrade task is not downloadable",
				Code:  "upgrade_not_downloadable",
			})
		default:
			writeJSON(w, http.StatusInternalServerError, upgradeDownloadError{
				Error: "failed to authorize upgrade download",
				Code:  "internal_error",
			})
		}
		return
	}

	// Defense-in-depth ownership recheck in Hub handler itself.
	if authz == nil || authz.NodeID != authCtx.node.ID {
		writeJSON(w, http.StatusNotFound, upgradeDownloadError{
			Error: "upgrade task not found",
			Code:  "not_found",
		})
		return
	}

	f, asset, err := cb.ReleaseCatalog.OpenVerifiedAsset(authz.TargetOS, authz.TargetArch, authz.TargetSHA256)
	if err != nil {
		if errors.Is(err, releases.ErrAssetChanged) || errors.Is(err, releases.ErrAssetNotFound) {
			writeJSON(w, http.StatusConflict, upgradeDownloadError{
				Error: "release asset changed on disk since upgrade was dispatched",
				Code:  "asset_changed",
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, upgradeDownloadError{
			Error: "failed to open verified release asset",
			Code:  "internal_error",
		})
		return
	}
	defer f.Close()

	if asset.SizeBytes != authz.FileSize || authz.FileSize <= 0 {
		writeJSON(w, http.StatusConflict, upgradeDownloadError{
			Error: "release asset changed on disk since upgrade was dispatched",
			Code:  "asset_changed",
		})
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(upgradeDownloadWriteDeadline))

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(authz.FileSize, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	if written, copyErr := io.CopyN(w, f, authz.FileSize); copyErr != nil {
		h.cfg.Logger.Warn("upgrade binary stream interrupted",
			"node_id", authCtx.node.ID,
			"upgrade_id", upgradeID,
			"written_bytes", written,
			"expected_bytes", authz.FileSize,
			"err", copyErr,
		)
	}
}
