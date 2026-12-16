package upgrade

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const fromCommitDetailMarker = "from_commit="

// Manager orchestrates single-node remote Agent upgrades, enforces safety
// policies and Relay downstream guards, converges status/cancel/reconnect races,
// recovers orphaned tasks on startup, and enforces post-restart timeouts.
type Manager struct {
	cfg    Config
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	batchMu sync.Mutex

	mu            sync.Mutex
	closed        bool
	fromCommits   map[string]string // upgradeID -> pre-upgrade node.AgentCommit
	batchDrainSec map[string]int    // batchID -> resolved drain_timeout_sec
}

// NewManager constructs an upgrade.Manager, runs startup orphan recovery, and
// starts the periodic timeout sweeper (unless DisableSweeper is set).
func NewManager(cfg Config) (*Manager, error) {
	resolved, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		cfg:           resolved,
		ctx:           ctx,
		cancel:        cancel,
		fromCommits:   make(map[string]string),
		batchDrainSec: make(map[string]int),
	}

	initCtx, initCancel := context.WithTimeout(ctx, 10*time.Second)
	defer initCancel()
	if rerr := m.RecoverOrphanedUpgrades(initCtx); rerr != nil {
		m.cfg.Logger.Warn("recover orphaned agent upgrades on startup failed", "err", rerr)
	}

	if !resolved.DisableSweeper {
		m.wg.Add(1)
		go m.sweepLoop()
	}
	return m, nil
}

// Close stops the background timeout sweeper cleanly.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.mu.Unlock()

	m.cancel()
	m.wg.Wait()
	return nil
}

// HubCallbacks returns a hub.UpgradeCallbacks struct wired to this Manager.
func (m *Manager) HubCallbacks() hub.UpgradeCallbacks {
	return hub.UpgradeCallbacks{
		OnUpgradeStatus:     m.OnUpgradeStatus,
		OnNodeAuthenticated: m.OnNodeAuthenticated,
		DownloadAuthorizer:  m.AuthorizeDownload,
		ReleaseCatalog:      m.cfg.Catalog,
	}
}

// StartNodeUpgrade validates all pre-flight policies, reserves the single-node
// DB mutex row, dispatches a signed UPGRADE_REQ via Hub, and transitions to dispatched.
func (m *Manager) StartNodeUpgrade(ctx context.Context, req StartNodeUpgradeRequest) (*store.AgentUpgrade, error) {
	nodeID := strings.TrimSpace(req.NodeID)
	if nodeID == "" {
		return nil, &APIError{HTTPStatus: http.StatusBadRequest, Code: CodeInvalidRequest, Message: "node_id is required"}
	}

	busyPolicy := strings.ToLower(strings.TrimSpace(req.BusyPolicy))
	if busyPolicy == "" {
		busyPolicy = protocol.UpgradeBusyPolicyReject
	}
	if busyPolicy != protocol.UpgradeBusyPolicyReject && busyPolicy != protocol.UpgradeBusyPolicyDrain {
		return nil, &APIError{HTTPStatus: http.StatusBadRequest, Code: CodeInvalidRequest, Message: "busy_policy must be 'reject' or 'drain'"}
	}
	drainSec := req.DrainTimeoutSec
	if drainSec <= 0 {
		drainSec = protocol.DefaultUpgradeDrainSec
	}
	if drainSec > protocol.MaxUpgradeDrainSec {
		drainSec = protocol.MaxUpgradeDrainSec
	}

	// 1. Load node and verify online/non-revoked state.
	node, err := m.cfg.Store.Nodes().GetByID(ctx, nodeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &APIError{HTTPStatus: http.StatusNotFound, Code: CodeNodeNotFound, Message: "node not found"}
		}
		return nil, fmt.Errorf("load node %q: %w", nodeID, err)
	}
	if node.SecretHash == hub.RevokedSecretHash {
		return nil, &APIError{HTTPStatus: http.StatusConflict, Code: CodeNodeRevoked, Message: "node credentials are revoked"}
	}
	live, ok := m.cfg.Hub.GetNodeState(nodeID)
	if !ok || live.Revoked || live.Status != store.NodeStatusOnline || !live.Connected {
		if ok && live.Revoked {
			return nil, &APIError{HTTPStatus: http.StatusConflict, Code: CodeNodeRevoked, Message: "node credentials are revoked"}
		}
		return nil, &APIError{HTTPStatus: http.StatusConflict, Code: CodeNodeOffline, Message: "node must be online to start remote upgrade"}
	}

	// 2. Verify self_update_v1 capability & probe support.
	caps := parseStringSliceJSON(node.CapabilitiesJSON)
	if !hasString(caps, protocol.CapSelfUpdateV1) {
		return nil, &APIError{HTTPStatus: http.StatusBadRequest, Code: CodeLegacyManualOnly, Message: "node runs a legacy Agent without self_update_v1; use install-agent.sh --upgrade-only"}
	}
	selfUpdate := parseSelfUpdateCapJSON(node.SelfUpdateJSON)
	if selfUpdate != nil && !selfUpdate.Supported {
		reason := strings.TrimSpace(selfUpdate.Reason)
		if reason == "" {
			reason = "unsupported"
		}
		return nil, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeSelfUpdateUnsupported,
			Message:    fmt.Sprintf("node does not support remote self-update (%s)", reason),
		}
	}

	// 3. Relay downstream protection (Section 6.5).
	downstreamIDs := m.cfg.Hub.DownstreamNodes(nodeID)
	isRelay := len(downstreamIDs) > 0 || strings.TrimSpace(node.RelayListenAddr) != ""
	if len(downstreamIDs) > 0 {
		blocking, berr := m.findBusyDownstreamNodes(ctx, downstreamIDs)
		if berr != nil {
			return nil, fmt.Errorf("check relay downstream nodes: %w", berr)
		}
		if len(blocking) > 0 {
			return nil, &APIError{
				HTTPStatus:    http.StatusConflict,
				Code:          CodeRelayDownstreamBusy,
				Message:       fmt.Sprintf("relay node has %d busy downstream node(s) with active commands or upgrades", len(blocking)),
				BlockingNodes: blocking,
			}
		}
		if !req.ConfirmRelayImpact {
			return nil, &APIError{
				HTTPStatus: http.StatusBadRequest,
				Code:       CodeRelayImpactConfirmRequired,
				Message:    fmt.Sprintf("upgrading relay node impacts %d downstream node(s); set confirm_relay_impact=true to proceed", len(downstreamIDs)),
			}
		}
	}

	// 4. Resolve matching release artifact and check DP-1 signature policy compatibility.
	targetOS := strings.ToLower(strings.TrimSpace(node.OSName))
	targetArch := strings.ToLower(strings.TrimSpace(node.Arch))
	if targetOS == "" && (targetArch == "amd64" || targetArch == "arm64") {
		targetOS = "linux"
	}
	snap := m.cfg.Catalog.Current()
	if !snap.Ready {
		return nil, &APIError{HTTPStatus: http.StatusBadRequest, Code: CodeAssetMissing, Message: "no verified Agent release bundle is hosted on the central server"}
	}
	var matchedAsset *releases.Asset
	for i := range snap.Assets {
		a := &snap.Assets[i]
		if a.OS == targetOS && a.Arch == targetArch {
			matchedAsset = a
			break
		}
	}
	if matchedAsset == nil {
		return nil, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeAssetMissing,
			Message:    fmt.Sprintf("no hosted Agent binary available for %s/%s", targetOS, targetArch),
		}
	}
	if reqVer := buildinfo.NormalizeVersion(req.TargetVersion); reqVer != "" && reqVer != buildinfo.NormalizeVersion(matchedAsset.Version) {
		return nil, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeTargetVersionMismatch,
			Message:    fmt.Sprintf("requested target_version %q does not match hosted release %q", reqVer, matchedAsset.Version),
		}
	}

	verifyPolicy := protocol.SelfUpdateVerifyStrict
	if selfUpdate != nil && strings.TrimSpace(selfUpdate.VerifyReleaseSig) != "" {
		verifyPolicy = strings.ToLower(strings.TrimSpace(selfUpdate.VerifyReleaseSig))
	}
	if !matchedAsset.Signed && verifyPolicy != protocol.SelfUpdateVerifyServerOnly {
		return nil, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeUnsignedReleaseForStrictNode,
			Message:    "hosted release bundle lacks offline Ed25519 signature (SHA256SUMS.sig) and cannot be sent to a strict-mode node",
		}
	}

	// 5. Version comparison, DP-3 anti-downgrade, and allow_dev_overwrite gate.
	fromVersion := buildinfo.NormalizeVersion(node.AgentVersion)
	targetVersion := buildinfo.NormalizeVersion(matchedAsset.Version)
	allowDowngradeFlag := false

	curSV, curErr := buildinfo.ParseSemVer(fromVersion)
	tgtSV, tgtErr := buildinfo.ParseSemVer(targetVersion)
	switch {
	case curErr == nil && tgtErr == nil:
		cmp := buildinfo.CompareSemVer(tgtSV, curSV)
		if cmp == 0 {
			return nil, &APIError{HTTPStatus: http.StatusConflict, Code: CodeAlreadyUpToDate, Message: "node is already running the target version"}
		}
		if cmp < 0 {
			nodeAllows := selfUpdate != nil && selfUpdate.AllowDowngrade
			if !(req.AllowDowngrade && req.ConfirmDowngrade && nodeAllows) {
				return nil, &APIError{HTTPStatus: http.StatusBadRequest, Code: CodeDowngradeForbidden, Message: "downgrade requires allow_downgrade=true, confirm_downgrade=true, and node local upgrade.allow_downgrade=true"}
			}
			allowDowngradeFlag = true
		}
	case curErr == nil && tgtErr != nil:
		// Formal SemVer -> dev counts as downgrade + dev overwrite.
		nodeAllows := selfUpdate != nil && selfUpdate.AllowDowngrade
		if !(req.AllowDowngrade && req.ConfirmDowngrade && req.AllowDevOverwrite && nodeAllows) {
			return nil, &APIError{HTTPStatus: http.StatusBadRequest, Code: CodeDowngradeForbidden, Message: "replacing a formal release with a dev build requires downgrade dual consent and allow_dev_overwrite=true"}
		}
		allowDowngradeFlag = true
	default:
		// current is dev/empty -> require explicit allow_dev_overwrite=true.
		if !req.AllowDevOverwrite {
			return nil, &APIError{HTTPStatus: http.StatusBadRequest, Code: CodeDevOverwriteRequired, Message: "upgrading a dev/unknown version node requires allow_dev_overwrite=true"}
		}
	}

	// 6. Create pending DB row (partial unique index enforces per-node mutex).
	upgradeID, err := generateUpgradeID()
	if err != nil {
		return nil, fmt.Errorf("generate upgrade id: %w", err)
	}
	now := m.cfg.Now().UTC()
	expiresAt := now.Add(time.Duration(protocol.DefaultUpgradeExpireSec) * time.Second)
	fromCommit := strings.TrimSpace(node.AgentCommit)
	pendingDetail := "upgrade task created"
	if fromCommit != "" {
		pendingDetail = pendingDetail + "; " + fromCommitDetailMarker + fromCommit
	}
	nodeIDCopy := node.ID
	initiatedBy := strings.TrimSpace(req.InitiatedBy)
	if initiatedBy == "" {
		initiatedBy = "admin"
	}

	upg := &store.AgentUpgrade{
		ID:               upgradeID,
		NodeID:           &nodeIDCopy,
		NodeNameSnapshot: node.Name,
		IsRelay:          isRelay,
		Wave:             1,
		FromVersion:      fromVersion,
		TargetVersion:    targetVersion,
		TargetOS:         matchedAsset.OS,
		TargetArch:       matchedAsset.Arch,
		TargetSHA256:     matchedAsset.SHA256,
		FileSize:         matchedAsset.SizeBytes,
		BusyPolicy:       busyPolicy,
		AllowDowngrade:   allowDowngradeFlag,
		Status:           store.UpgradeStatusPending,
		ProgressPct:      0,
		StageHistoryJSON: store.MarshalUpgradeStageHistory([]store.UpgradeStageHistoryEntry{{
			Stage:  string(store.UpgradeStatusPending),
			TsMs:   now.UnixMilli(),
			Detail: pendingDetail,
		}}),
		InitiatedBy: initiatedBy,
		ClientIP:    strings.TrimSpace(req.ClientIP),
		ExpiresAt:   expiresAt,
		CreatedAt:   now,
	}

	if err := m.cfg.Store.AgentUpgrades().Create(ctx, upg); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return nil, &APIError{HTTPStatus: http.StatusConflict, Code: CodeUpgradeAlreadyActive, Message: "an active upgrade task is already in progress for this node"}
		}
		return nil, fmt.Errorf("create agent upgrade: %w", err)
	}

	if fromCommit != "" {
		m.mu.Lock()
		m.fromCommits[upg.ID] = fromCommit
		m.mu.Unlock()
	}

	// 7. Dispatch signed UPGRADE_REQ over Hub.
	payload := protocol.UpgradeReqPayload{
		UpgradeID:           upg.ID,
		TargetVersion:       upg.TargetVersion,
		TargetOS:            upg.TargetOS,
		TargetArch:          upg.TargetArch,
		SHA256:              upg.TargetSHA256,
		FileSize:            upg.FileSize,
		DownloadPath:        protocol.ExpectedUpgradeDownloadPath(upg.ID),
		BusyPolicy:          upg.BusyPolicy,
		DrainTimeoutSec:     drainSec,
		AllowDowngrade:      upg.AllowDowngrade,
		ReleaseManifestText: snap.ManifestText,
		ReleaseSumsText:     snap.SumsText,
		ReleaseSumsSigB64:   snap.SumsSigB64,
		IssuedAt:            now.UnixMilli(),
		ExpiresAt:           expiresAt.UnixMilli(),
	}

	if derr := m.cfg.Hub.DispatchUpgrade(ctx, node.ID, payload); derr != nil {
		failAt := m.cfg.Now().UTC()
		failedUpg, _ := m.cfg.Store.AgentUpgrades().Transition(ctx, upg.ID, func(u *store.AgentUpgrade) (bool, error) {
			u.Status = store.UpgradeStatusFailed
			u.ErrorCode = CodeDispatchFailed
			u.ErrorMessage = derr.Error()
			u.FinishedAt = &failAt
			appendHistory(u, string(store.UpgradeStatusFailed), failAt, derr.Error())
			return true, nil
		})
		m.forgetFromCommit(upg.ID)
		if failedUpg != nil {
			m.publishUpdate(failedUpg)
		}
		return nil, &APIError{
			HTTPStatus: http.StatusConflict,
			Code:       CodeDispatchFailed,
			Message:    fmt.Sprintf("failed to dispatch UPGRADE_REQ: %v", derr),
			Err:        derr,
		}
	}

	// 8. Transition pending -> dispatched.
	dispAt := m.cfg.Now().UTC()
	dispatchedUpg, err := m.cfg.Store.AgentUpgrades().Transition(ctx, upg.ID, func(u *store.AgentUpgrade) (bool, error) {
		if u.Status != store.UpgradeStatusPending {
			return false, nil
		}
		u.Status = store.UpgradeStatusDispatched
		u.StartedAt = &dispAt
		appendHistory(u, string(store.UpgradeStatusDispatched), dispAt, "UPGRADE_REQ dispatched")
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("transition upgrade to dispatched: %w", err)
	}
	m.publishUpdate(dispatchedUpg)
	return dispatchedUpg, nil
}

// CancelUpgrade requests cancellation of an upgrade task:
//   - pending -> immediately canceled
//   - dispatched / downloading / verifying -> canceling (mutex stays locked!),
//     best-effort Hub.CancelUpgrade (disconnect race stays in canceling with note!)
//   - applying / restarting -> 409 upgrade_not_cancelable
//   - terminal -> 409 upgrade_already_terminal
func (m *Manager) CancelUpgrade(ctx context.Context, upgradeID string) (*store.AgentUpgrade, error) {
	return m.cancelUpgradeInternal(ctx, upgradeID, true)
}

func (m *Manager) cancelUpgradeInternal(ctx context.Context, upgradeID string, reconcileBatch bool) (*store.AgentUpgrade, error) {
	upgradeID = strings.TrimSpace(upgradeID)
	if upgradeID == "" {
		return nil, &APIError{HTTPStatus: http.StatusBadRequest, Code: CodeInvalidRequest, Message: "upgrade id is required"}
	}

	now := m.cfg.Now().UTC()
	var (
		needSendCancel bool
		targetNodeID   string
		alreadyCancel  bool
	)

	upg, err := m.cfg.Store.AgentUpgrades().Transition(ctx, upgradeID, func(u *store.AgentUpgrade) (bool, error) {
		switch u.Status {
		case store.UpgradeStatusPending:
			u.Status = store.UpgradeStatusCanceled
			u.FinishedAt = &now
			appendHistory(u, string(store.UpgradeStatusCanceled), now, "canceled before dispatch")
			return true, nil

		case store.UpgradeStatusDispatched, store.UpgradeStatusDownloading, store.UpgradeStatusVerifying:
			u.Status = store.UpgradeStatusCanceling
			appendHistory(u, string(store.UpgradeStatusCanceling), now, "cancel_requested")
			needSendCancel = true
			if u.NodeID != nil {
				targetNodeID = *u.NodeID
			}
			return true, nil

		case store.UpgradeStatusCanceling:
			alreadyCancel = true
			if u.NodeID != nil {
				targetNodeID = *u.NodeID
			}
			return false, nil

		case store.UpgradeStatusApplying, store.UpgradeStatusRestarting:
			return false, &APIError{
				HTTPStatus: http.StatusConflict,
				Code:       CodeUpgradeNotCancelable,
				Message:    fmt.Sprintf("upgrade in stage %q can no longer be canceled", u.Status),
			}

		default:
			return false, &APIError{
				HTTPStatus: http.StatusConflict,
				Code:       CodeUpgradeAlreadyTerminal,
				Message:    fmt.Sprintf("upgrade is already in terminal state %q", u.Status),
			}
		}
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &APIError{HTTPStatus: http.StatusNotFound, Code: CodeUpgradeNotFound, Message: "upgrade task not found"}
		}
		return nil, err
	}

	if upg.Status == store.UpgradeStatusCanceled {
		m.forgetFromCommit(upg.ID)
		m.publishUpdate(upg)
		if reconcileBatch && upg.BatchID != nil && *upg.BatchID != "" {
			m.onBatchTaskTerminal(ctx, *upg.BatchID)
		}
		return upg, nil
	}

	if (needSendCancel || alreadyCancel) && targetNodeID != "" {
		if cerr := m.cfg.Hub.CancelUpgrade(ctx, targetNodeID, upg.ID); cerr != nil {
			// Disconnect race tolerance: keep canceling status and record offline note;
			// OnNodeAuthenticated or 210s offline canceling timeout will converge truthfully.
			m.cfg.Logger.Warn("UPGRADE_CANCEL could not be delivered immediately; retaining canceling state for reconnect/timeout convergence",
				"upgrade_id", upg.ID,
				"node_id", targetNodeID,
				"err", cerr,
			)
			if needSendCancel {
				updated, uerr := m.cfg.Store.AgentUpgrades().Transition(ctx, upg.ID, func(u *store.AgentUpgrade) (bool, error) {
					if u.Status != store.UpgradeStatusCanceling {
						return false, nil
					}
					hist := store.ParseUpgradeStageHistory(u.StageHistoryJSON)
					if len(hist) > 0 && hist[len(hist)-1].Stage == string(store.UpgradeStatusCanceling) {
						hist[len(hist)-1].Detail = "cancel_requested (node_offline_pending_convergence)"
						u.StageHistoryJSON = store.MarshalUpgradeStageHistory(hist)
						return true, nil
					}
					return false, nil
				})
				if uerr == nil && updated != nil {
					upg = updated
				}
			}
		}
	}

	if needSendCancel {
		m.publishUpdate(upg)
	}
	return upg, nil
}

// AuthorizeDownload implements hub.UpgradeDownloadAuthorizer.
func (m *Manager) AuthorizeDownload(ctx context.Context, nodeID, upgradeID string) (*hub.UpgradeDownloadAuthorization, error) {
	upg, err := m.cfg.Store.AgentUpgrades().GetByID(ctx, upgradeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, hub.ErrUpgradeNotFound
		}
		return nil, err
	}
	// Anti-IDOR: cross-node access returns ErrUpgradeNotFound (HTTP 404).
	if upg.NodeID == nil || *upg.NodeID != nodeID {
		return nil, hub.ErrUpgradeNotFound
	}
	if upg.Status != store.UpgradeStatusDispatched && upg.Status != store.UpgradeStatusDownloading {
		return nil, hub.ErrUpgradeNotDownloadable
	}
	if m.cfg.Now().UTC().After(upg.ExpiresAt) {
		return nil, hub.ErrUpgradeNotDownloadable
	}
	return &hub.UpgradeDownloadAuthorization{
		UpgradeID:    upg.ID,
		NodeID:       nodeID,
		TargetOS:     upg.TargetOS,
		TargetArch:   upg.TargetArch,
		TargetSHA256: upg.TargetSHA256,
		FileSize:     upg.FileSize,
	}, nil
}

// OnUpgradeStatus processes inbound UPGRADE_STATUS frames from an authenticated node.
func (m *Manager) OnUpgradeStatus(nodeID string, payload protocol.UpgradeStatusPayload) {
	if strings.TrimSpace(payload.UpgradeID) == "" || !payload.Stage.Valid() {
		return
	}
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()

	// Fast path: throttled downloading progress updates ONLY touch progress_pct
	// without rewriting or bloating stage_history_json.
	if payload.Stage == protocol.UpgradeStageDownloading {
		cur, err := m.cfg.Store.AgentUpgrades().GetByID(ctx, payload.UpgradeID)
		if err != nil || cur.NodeID == nil || *cur.NodeID != nodeID {
			return
		}
		if cur.Status == store.UpgradeStatusDownloading {
			pct := clampPct(payload.ProgressPct)
			if pct > cur.ProgressPct {
				if err := m.cfg.Store.AgentUpgrades().UpdateProgress(ctx, cur.ID, store.UpgradeStatusDownloading, pct); err == nil {
					cur.ProgressPct = pct
					m.publishUpdate(cur)
				}
			}
			return
		}
	}

	now := m.cfg.Now().UTC()
	var transitioned bool
	upg, err := m.cfg.Store.AgentUpgrades().Transition(ctx, payload.UpgradeID, func(u *store.AgentUpgrade) (bool, error) {
		if u.NodeID == nil || *u.NodeID != nodeID {
			return false, nil
		}
		if u.Status.IsTerminal() {
			return false, nil
		}

		switch payload.Stage {
		case protocol.UpgradeStageDownloading:
			if u.Status != store.UpgradeStatusDispatched {
				// Ignore out-of-order downloading when already verifying/applying/canceling.
				return false, nil
			}
			u.Status = store.UpgradeStatusDownloading
			u.ProgressPct = clampPct(payload.ProgressPct)
			appendHistory(u, string(store.UpgradeStatusDownloading), now, "downloading binary")
			transitioned = true
			return true, nil

		case protocol.UpgradeStageVerifying:
			if u.Status != store.UpgradeStatusDispatched && u.Status != store.UpgradeStatusDownloading {
				return false, nil
			}
			u.Status = store.UpgradeStatusVerifying
			u.ProgressPct = 100
			appendHistory(u, string(store.UpgradeStatusVerifying), now, "verifying binary and preflight")
			transitioned = true
			return true, nil

		case protocol.UpgradeStageApplying:
			if u.Status != store.UpgradeStatusDispatched &&
				u.Status != store.UpgradeStatusDownloading &&
				u.Status != store.UpgradeStatusVerifying &&
				u.Status != store.UpgradeStatusCanceling {
				return false, nil
			}
			detail := "applying atomic replacement"
			if u.Status == store.UpgradeStatusCanceling {
				detail = "cancel_missed_already_applying"
			}
			u.Status = store.UpgradeStatusApplying
			u.ProgressPct = 100
			appendHistory(u, string(store.UpgradeStatusApplying), now, detail)
			transitioned = true
			return true, nil

		case protocol.UpgradeStageRestarting:
			if u.Status == store.UpgradeStatusRestarting {
				return false, nil
			}
			detail := "binary replaced; restarting agent"
			if u.Status == store.UpgradeStatusCanceling {
				detail = "cancel_missed_already_restarting"
			}
			u.Status = store.UpgradeStatusRestarting
			u.ProgressPct = 100
			appendHistory(u, string(store.UpgradeStatusRestarting), now, detail)
			transitioned = true
			return true, nil

		case protocol.UpgradeStageCanceled:
			u.Status = store.UpgradeStatusCanceled
			u.FinishedAt = &now
			appendHistory(u, string(store.UpgradeStatusCanceled), now, "cancel_confirmed")
			transitioned = true
			return true, nil

		case protocol.UpgradeStageFailed:
			u.Status = store.UpgradeStatusFailed
			u.ErrorCode = strings.TrimSpace(payload.ErrorCode)
			u.ErrorMessage = strings.TrimSpace(payload.ErrorMsg)
			u.FinishedAt = &now
			detail := u.ErrorCode
			if u.ErrorMessage != "" {
				if detail != "" {
					detail += ": " + u.ErrorMessage
				} else {
					detail = u.ErrorMessage
				}
			}
			appendHistory(u, string(store.UpgradeStatusFailed), now, detail)
			transitioned = true
			return true, nil

		case protocol.UpgradeStageRolledBack:
			u.Status = store.UpgradeStatusRolledBack
			u.ErrorCode = defaultStr(strings.TrimSpace(payload.ErrorCode), "auto_rollback")
			u.ErrorMessage = strings.TrimSpace(payload.ErrorMsg)
			u.FinishedAt = &now
			appendHistory(u, string(store.UpgradeStatusRolledBack), now, u.ErrorMessage)
			transitioned = true
			return true, nil
		}
		return false, nil
	})
	if err != nil || !transitioned || upg == nil {
		return
	}
	if upg.Status.IsTerminal() {
		m.forgetFromCommit(upg.ID)
	}
	m.publishUpdate(upg)
	if upg.Status.IsTerminal() && upg.BatchID != nil && *upg.BatchID != "" {
		m.onBatchTaskTerminal(ctx, *upg.BatchID)
	}
}

// OnNodeAuthenticated converges active upgrades when a node completes mutual
// authentication after restart or reconnect:
//  1. Explicit meta.RolledBackUpgradeID == upg.ID -> rolled_back;
//  2. meta.AgentVersion == target_version from applying / restarting / canceling -> succeeded
//     (with dev -> dev guard: in applying/canceling when from_version == target_version,
//     requires commit change so transient reconnects do not falsely succeed);
//  3. Reconnect during restarting with old from_version (when from != target) -> rolled_back.
func (m *Manager) OnNodeAuthenticated(nodeID string, meta protocol.AgentMeta) {
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()

	active, err := m.cfg.Store.AgentUpgrades().GetActiveByNodeID(ctx, nodeID)
	if err != nil {
		return
	}

	reportedVer := buildinfo.NormalizeVersion(meta.AgentVersion)
	targetVer := buildinfo.NormalizeVersion(active.TargetVersion)
	fromVer := buildinfo.NormalizeVersion(active.FromVersion)
	reportedCommit := strings.TrimSpace(meta.GitCommit)
	fromCommit := m.resolveFromCommit(active)
	now := m.cfg.Now().UTC()

	var transitioned bool
	upg, err := m.cfg.Store.AgentUpgrades().Transition(ctx, active.ID, func(u *store.AgentUpgrade) (bool, error) {
		if u.Status.IsTerminal() {
			return false, nil
		}

		// Case 1: Explicit rollback notice from restored old binary.
		if strings.TrimSpace(meta.RolledBackUpgradeID) == u.ID {
			if u.Status == store.UpgradeStatusApplying ||
				u.Status == store.UpgradeStatusRestarting ||
				u.Status == store.UpgradeStatusCanceling {
				reason := strings.TrimSpace(meta.RolledBackReason)
				if reason == "" {
					reason = "agent rolled back to previous binary"
				}
				u.Status = store.UpgradeStatusRolledBack
				u.ErrorCode = "auto_rollback"
				u.ErrorMessage = reason
				u.FinishedAt = &now
				appendHistory(u, string(store.UpgradeStatusRolledBack), now, reason)
				transitioned = true
				return true, nil
			}
		}

		// Case 2: Target version confirmed on reconnect (applying | restarting | canceling).
		if reportedVer != "" && reportedVer == targetVer {
			if u.Status == store.UpgradeStatusApplying ||
				u.Status == store.UpgradeStatusRestarting ||
				u.Status == store.UpgradeStatusCanceling {
				// dev -> dev guard: if still in applying/canceling and version did not change,
				// require an observed commit change so an ordinary network blip does not false-converge.
				if (u.Status == store.UpgradeStatusApplying || u.Status == store.UpgradeStatusCanceling) &&
					fromVer == targetVer {
					if reportedCommit == "" || fromCommit == "" || reportedCommit == fromCommit {
						return false, nil
					}
				}
				detail := "verified version " + reportedVer
				if u.Status == store.UpgradeStatusCanceling {
					detail = "cancel_missed_already_applied"
				}
				u.Status = store.UpgradeStatusSucceeded
				u.ProgressPct = 100
				u.ErrorCode = ""
				u.ErrorMessage = ""
				u.FinishedAt = &now
				appendHistory(u, string(store.UpgradeStatusSucceeded), now, detail)
				transitioned = true
				return true, nil
			}
		}

		// Case 3: Implicit rollback during restarting when agent reconnected with old version.
		if u.Status == store.UpgradeStatusRestarting &&
			reportedVer != "" &&
			reportedVer == fromVer &&
			fromVer != targetVer {
			u.Status = store.UpgradeStatusRolledBack
			u.ErrorCode = "reconnected_old_version"
			u.ErrorMessage = fmt.Sprintf("node reconnected running previous version %s after restart", reportedVer)
			u.FinishedAt = &now
			appendHistory(u, string(store.UpgradeStatusRolledBack), now, u.ErrorMessage)
			transitioned = true
			return true, nil
		}

		return false, nil
	})
	if err != nil || !transitioned || upg == nil {
		return
	}
	if upg.Status.IsTerminal() {
		m.forgetFromCommit(upg.ID)
	}
	m.publishUpdate(upg)
	if upg.Status.IsTerminal() && upg.BatchID != nil && *upg.BatchID != "" {
		m.onBatchTaskTerminal(ctx, *upg.BatchID)
	}
}

// RecoverOrphanedUpgrades reconciles active upgrade rows and incomplete batches
// left over from a prior central server process:
//   - pending rows (never dispatched) -> failed(server_restarted);
//   - already timed-out rows -> timeout;
//   - in-flight non-expired rows remain active so reconnecting Agents can finish cleanly;
//   - all incomplete batches have their counts & terminal statuses recalculated.
func (m *Manager) RecoverOrphanedUpgrades(ctx context.Context) error {
	activeList, err := m.cfg.Store.AgentUpgrades().ListActive(ctx)
	if err != nil {
		return err
	}
	batchIDs := make(map[string]struct{})
	now := m.cfg.Now().UTC()
	for _, upg := range activeList {
		if upg.BatchID != nil && *upg.BatchID != "" {
			batchIDs[*upg.BatchID] = struct{}{}
		}
		if upg.Status == store.UpgradeStatusPending {
			updated, terr := m.cfg.Store.AgentUpgrades().Transition(ctx, upg.ID, func(u *store.AgentUpgrade) (bool, error) {
				if u.Status != store.UpgradeStatusPending {
					return false, nil
				}
				u.Status = store.UpgradeStatusFailed
				u.ErrorCode = "server_restarted"
				u.ErrorMessage = "central server restarted before upgrade was dispatched"
				u.FinishedAt = &now
				appendHistory(u, string(store.UpgradeStatusFailed), now, "interrupted before dispatch on server restart")
				return true, nil
			})
			if terr == nil && updated != nil {
				m.forgetFromCommit(updated.ID)
				m.publishUpdate(updated)
			}
			continue
		}
		m.checkTimeoutForUpgrade(ctx, upg, now, false)
	}

	if incompleteBatches, berr := m.cfg.Store.AgentUpgrades().ListIncompleteBatches(ctx); berr == nil {
		for _, b := range incompleteBatches {
			if b != nil && b.ID != "" {
				batchIDs[b.ID] = struct{}{}
			}
		}
	}
	for batchID := range batchIDs {
		_, _ = m.reconcileBatch(ctx, batchID, false)
	}
	return nil
}

// SweepTimeoutsOnce inspects all active upgrades and transitions timed-out tasks
// to terminal status `timeout`, then drives any incomplete running batches
// (e.g. Wave 2 Relays waiting for busy downstream nodes to become idle).
// Exported for deterministic unit tests.
func (m *Manager) SweepTimeoutsOnce(ctx context.Context) {
	activeList, err := m.cfg.Store.AgentUpgrades().ListActive(ctx)
	if err == nil {
		now := m.cfg.Now().UTC()
		for _, upg := range activeList {
			m.checkTimeoutForUpgrade(ctx, upg, now, true)
		}
	}
	m.driveIncompleteBatches(ctx)
}

func (m *Manager) sweepLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(m.cfg.SweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			sweepCtx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
			m.SweepTimeoutsOnce(sweepCtx)
			cancel()
		}
	}
}

func (m *Manager) checkTimeoutForUpgrade(ctx context.Context, upg *store.AgentUpgrade, now time.Time, reconcileBatch bool) {
	stageTime := lastStageTimestamp(upg)
	var (
		timedOut bool
		errCode  string
		errMsg   string
	)

	switch upg.Status {
	case store.UpgradeStatusPending:
		// Pending tasks in a running batch (e.g. Wave 2 Relay blocked on busy downstream)
		// expire when past ExpiresAt; paused batches are exempt until resumed or canceled.
		if upg.BatchID != nil && *upg.BatchID != "" && now.After(upg.ExpiresAt) {
			if batch, berr := m.cfg.Store.AgentUpgrades().GetBatchByID(ctx, *upg.BatchID); berr == nil && batch.Status == store.UpgradeBatchRunning {
				timedOut = true
				errCode = "upgrade_expired"
				errMsg = "pending batch upgrade expired before dispatch slot or relay downstream became ready"
			}
		}

	case store.UpgradeStatusDispatched:
		if now.Sub(stageTime) >= m.cfg.DispatchTimeout {
			timedOut = true
			errCode = "dispatch_timeout"
			errMsg = fmt.Sprintf("agent did not acknowledge UPGRADE_REQ within %s", m.cfg.DispatchTimeout)
		}

	case store.UpgradeStatusDownloading, store.UpgradeStatusVerifying, store.UpgradeStatusApplying:
		if now.After(upg.ExpiresAt) {
			timedOut = true
			errCode = "upgrade_expired"
			errMsg = fmt.Sprintf("upgrade exceeded ticket expiration while in %s", upg.Status)
		}

	case store.UpgradeStatusRestarting:
		if now.Sub(stageTime) >= m.cfg.VerifyTimeout {
			timedOut = true
			errCode = "verify_timeout"
			errMsg = fmt.Sprintf("node did not reconnect with target version within %s; recover manually if needed: sudo mv /usr/local/bin/apis-agent.bak /usr/local/bin/apis-agent && sudo systemctl restart apis-agent", m.cfg.VerifyTimeout)
		}

	case store.UpgradeStatusCanceling:
		limit := m.cfg.VerifyTimeout // 210s default when disconnected / unknown
		if upg.NodeID != nil {
			if st, ok := m.cfg.Hub.GetNodeState(*upg.NodeID); ok && st.Status == store.NodeStatusOnline && st.Connected {
				limit = m.cfg.CancelOnlineTimeout // 60s when node is online & connected
			}
		}
		if now.Sub(stageTime) >= limit {
			timedOut = true
			errCode = "cancel_timeout"
			errMsg = fmt.Sprintf("cancellation confirmation timed out after %s", limit)
		}
	}

	if !timedOut {
		return
	}

	var changed bool
	updated, err := m.cfg.Store.AgentUpgrades().Transition(ctx, upg.ID, func(u *store.AgentUpgrade) (bool, error) {
		if u.Status != upg.Status || u.Status.IsTerminal() {
			return false, nil
		}
		u.Status = store.UpgradeStatusTimeout
		u.ErrorCode = errCode
		u.ErrorMessage = errMsg
		u.FinishedAt = &now
		appendHistory(u, string(store.UpgradeStatusTimeout), now, errCode)
		changed = true
		return true, nil
	})
	if err == nil && changed && updated != nil {
		m.forgetFromCommit(updated.ID)
		m.publishUpdate(updated)
		if reconcileBatch && updated.BatchID != nil && *updated.BatchID != "" {
			m.onBatchTaskTerminal(ctx, *updated.BatchID)
		}
	}
}

func (m *Manager) findBusyDownstreamNodes(ctx context.Context, downstreamIDs []string) ([]BlockingNodeInfo, error) {
	var blocking []BlockingNodeInfo
	for _, childID := range downstreamIDs {
		var reason string
		if m.cfg.Hub.ActiveTaskCount(childID) > 0 {
			reason = "active_command_running"
		} else if _, err := m.cfg.Store.AgentUpgrades().GetActiveByNodeID(ctx, childID); err == nil {
			reason = "active_upgrade_running"
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if reason != "" {
			name := childID
			if n, nerr := m.cfg.Store.Nodes().GetByID(ctx, childID); nerr == nil && n != nil {
				name = n.Name
			}
			blocking = append(blocking, BlockingNodeInfo{
				NodeID: childID,
				Name:   name,
				Reason: reason,
			})
		}
	}
	return blocking, nil
}

func (m *Manager) resolveFromCommit(upg *store.AgentUpgrade) string {
	m.mu.Lock()
	c := m.fromCommits[upg.ID]
	m.mu.Unlock()
	if c != "" {
		return c
	}
	for _, entry := range store.ParseUpgradeStageHistory(upg.StageHistoryJSON) {
		if idx := strings.Index(entry.Detail, fromCommitDetailMarker); idx >= 0 {
			rest := strings.TrimSpace(entry.Detail[idx+len(fromCommitDetailMarker):])
			if fields := strings.Fields(rest); len(fields) > 0 {
				return fields[0]
			}
		}
	}
	return ""
}

func (m *Manager) forgetFromCommit(upgradeID string) {
	m.mu.Lock()
	delete(m.fromCommits, upgradeID)
	m.mu.Unlock()
}

func (m *Manager) publishUpdate(upg *store.AgentUpgrade) {
	if m.cfg.OnUpgradeUpdated == nil || upg == nil {
		return
	}
	var batchID, nodeID string
	if upg.BatchID != nil {
		batchID = *upg.BatchID
	}
	if upg.NodeID != nil {
		nodeID = *upg.NodeID
	}
	m.cfg.OnUpgradeUpdated(UpgradeEvent{
		UpgradeID:     upg.ID,
		BatchID:       batchID,
		NodeID:        nodeID,
		FromVersion:   upg.FromVersion,
		TargetVersion: upg.TargetVersion,
		Status:        upg.Status,
		ProgressPct:   upg.ProgressPct,
		ErrorCode:     upg.ErrorCode,
		ErrorMessage:  upg.ErrorMessage,
		UpdatedAt:     m.cfg.Now().UTC(),
	})
}

func appendHistory(u *store.AgentUpgrade, stage string, ts time.Time, detail string) {
	hist := store.ParseUpgradeStageHistory(u.StageHistoryJSON)
	hist = append(hist, store.UpgradeStageHistoryEntry{
		Stage:  stage,
		TsMs:   ts.UTC().UnixMilli(),
		Detail: detail,
	})
	u.StageHistoryJSON = store.MarshalUpgradeStageHistory(hist)
}

func lastStageTimestamp(u *store.AgentUpgrade) time.Time {
	hist := store.ParseUpgradeStageHistory(u.StageHistoryJSON)
	if len(hist) > 0 && hist[len(hist)-1].TsMs > 0 {
		return time.UnixMilli(hist[len(hist)-1].TsMs).UTC()
	}
	if u.StartedAt != nil && !u.StartedAt.IsZero() {
		return u.StartedAt.UTC()
	}
	return u.CreatedAt.UTC()
}

func clampPct(p int) int {
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

func defaultStr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

func parseStringSliceJSON(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func parseSelfUpdateCapJSON(raw string) *protocol.SelfUpdateCapability {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" || raw == "null" {
		return nil
	}
	var cap protocol.SelfUpdateCapability
	if err := json.Unmarshal([]byte(raw), &cap); err != nil {
		return nil
	}
	return &cap
}

func hasString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func generateUpgradeID() (string, error) {
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "upg_" + hex.EncodeToString(b[:]), nil
}
