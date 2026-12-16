package upgrade

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type validatedBatchNodePlan struct {
	node           *store.Node
	asset          releases.Asset
	fromVersion    string
	targetVersion  string
	allowDowngrade bool
	isRelay        bool
	wave           int
}

// StartBatchUpgrade validates all selected nodes against safety policies,
// groups them into Wave 1 (direct/proxy/leaf nodes, parallel up to max_concurrency)
// and Wave 2 (Relay nodes, strictly serial = 1 after downstream convergence),
// persists the batch & tasks atomically, and dispatches the initial slots.
func (m *Manager) StartBatchUpgrade(ctx context.Context, req StartBatchUpgradeRequest) (*BatchUpgradeResult, error) {
	nodeIDs := dedupeTrimmedIDs(req.NodeIDs)
	if len(nodeIDs) == 0 {
		return nil, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "node_ids must contain at least one non-empty node ID",
		}
	}

	maxConc := req.MaxConcurrency
	if maxConc == 0 {
		maxConc = DefaultBatchMaxConcurrency
	}
	if maxConc < MinBatchMaxConcurrency || maxConc > MaxBatchMaxConcurrency {
		return nil, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    fmt.Sprintf("max_concurrency must be between %d and %d", MinBatchMaxConcurrency, MaxBatchMaxConcurrency),
		}
	}

	failurePolicy := strings.ToLower(strings.TrimSpace(req.FailurePolicy))
	if failurePolicy == "" {
		failurePolicy = FailurePolicyContinue
	}
	if failurePolicy != FailurePolicyContinue && failurePolicy != FailurePolicyPauseOnError {
		return nil, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "failure_policy must be 'continue' or 'pause_on_error'",
		}
	}

	busyPolicy := strings.ToLower(strings.TrimSpace(req.BusyPolicy))
	if busyPolicy == "" {
		busyPolicy = protocol.UpgradeBusyPolicyReject
	}
	if busyPolicy != protocol.UpgradeBusyPolicyReject && busyPolicy != protocol.UpgradeBusyPolicyDrain {
		return nil, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeInvalidRequest,
			Message:    "busy_policy must be 'reject' or 'drain'",
		}
	}

	drainSec := req.DrainTimeoutSec
	if drainSec <= 0 {
		drainSec = protocol.DefaultUpgradeDrainSec
	}
	if drainSec > protocol.MaxUpgradeDrainSec {
		drainSec = protocol.MaxUpgradeDrainSec
	}

	snap := m.cfg.Catalog.Current()
	if !snap.Ready {
		return nil, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeAssetMissing,
			Message:    "no verified Agent release bundle is hosted on the central server",
		}
	}

	// Build DB downstream topology map so Relay classification works consistently
	// even if downstream nodes are currently offline or not part of this batch.
	dbDownstreamByRelay := make(map[string]map[string]struct{})
	if allNodes, lerr := m.cfg.Store.Nodes().List(ctx, store.NodeFilter{}); lerr == nil {
		for _, n := range allNodes {
			if n.ViaRelayNodeID != nil && strings.TrimSpace(*n.ViaRelayNodeID) != "" {
				rid := strings.TrimSpace(*n.ViaRelayNodeID)
				if dbDownstreamByRelay[rid] == nil {
					dbDownstreamByRelay[rid] = make(map[string]struct{})
				}
				dbDownstreamByRelay[rid][n.ID] = struct{}{}
			}
		}
	}

	var (
		plans            []validatedBatchNodePlan
		nodeErrors       []BatchNodeValidationError
		firstErrStatus   int
		allErrorsConflict = true
		relayCount       int
		impactedChildren = make(map[string]struct{})
		anyAllowDowngrade bool
	)

	for _, nodeID := range nodeIDs {
		plan, apiErr := m.validateNodeForBatch(ctx, nodeID, req, snap, dbDownstreamByRelay)
		if apiErr != nil {
			if firstErrStatus == 0 {
				firstErrStatus = apiErr.HTTPStatus
			}
			if apiErr.HTTPStatus != http.StatusConflict {
				allErrorsConflict = false
			}
			nodeName := ""
			if n, nerr := m.cfg.Store.Nodes().GetByID(ctx, nodeID); nerr == nil && n != nil {
				nodeName = n.Name
			}
			nodeErrors = append(nodeErrors, BatchNodeValidationError{
				NodeID:        nodeID,
				Name:          nodeName,
				Code:          apiErr.Code,
				Message:       apiErr.Message,
				BlockingNodes: apiErr.BlockingNodes,
			})
			continue
		}
		if plan.allowDowngrade {
			anyAllowDowngrade = true
		}
		if plan.isRelay {
			relayCount++
			for _, childID := range m.cfg.Hub.DownstreamNodes(plan.node.ID) {
				impactedChildren[childID] = struct{}{}
			}
			for childID := range dbDownstreamByRelay[plan.node.ID] {
				impactedChildren[childID] = struct{}{}
			}
		}
		plans = append(plans, plan)
	}

	if len(nodeErrors) > 0 {
		if len(nodeErrors) == 1 {
			return nil, &APIError{
				HTTPStatus:    firstErrStatus,
				Code:          nodeErrors[0].Code,
				Message:       fmt.Sprintf("node %s: %s", nodeErrors[0].NodeID, nodeErrors[0].Message),
				BlockingNodes: nodeErrors[0].BlockingNodes,
				NodeErrors:    nodeErrors,
			}
		}
		status := http.StatusBadRequest
		if allErrorsConflict {
			status = http.StatusConflict
		}
		return nil, &APIError{
			HTTPStatus: status,
			Code:       CodeBatchValidationFailed,
			Message:    fmt.Sprintf("%d of %d selected node(s) failed upgrade pre-flight validation", len(nodeErrors), len(nodeIDs)),
			NodeErrors: nodeErrors,
		}
	}

	if relayCount > 0 && !req.ConfirmRelayImpact {
		return nil, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeRelayImpactConfirmRequired,
			Message:    fmt.Sprintf("batch includes %d relay node(s) impacting %d downstream node(s); set confirm_relay_impact=true to proceed", relayCount, len(impactedChildren)),
		}
	}

	batchID, err := generateBatchID()
	if err != nil {
		return nil, fmt.Errorf("generate batch id: %w", err)
	}
	now := m.cfg.Now().UTC()
	expiresAt := now.Add(time.Duration(protocol.DefaultUpgradeExpireSec) * time.Second)
	initiatedBy := strings.TrimSpace(req.InitiatedBy)
	if initiatedBy == "" {
		initiatedBy = "admin"
	}
	clientIP := strings.TrimSpace(req.ClientIP)

	targetVersion := buildinfo.NormalizeVersion(snap.TargetVersion)
	if targetVersion == "" && len(plans) > 0 {
		targetVersion = plans[0].targetVersion
	}

	batch := &store.AgentUpgradeBatch{
		ID:             batchID,
		TargetVersion:  targetVersion,
		MaxConcurrency: maxConc,
		FailurePolicy:  failurePolicy,
		BusyPolicy:     busyPolicy,
		AllowDowngrade: anyAllowDowngrade,
		Status:         store.UpgradeBatchRunning,
		TotalCount:     len(plans),
		InitiatedBy:    initiatedBy,
		ClientIP:       clientIP,
		CreatedAt:      now,
	}

	upgrades := make([]*store.AgentUpgrade, 0, len(plans))
	commitPairs := make(map[string]string, len(plans))
	for _, p := range plans {
		upgID, gerr := generateUpgradeID()
		if gerr != nil {
			return nil, fmt.Errorf("generate upgrade id: %w", gerr)
		}
		batchIDCopy := batchID
		nodeIDCopy := p.node.ID
		fromCommit := strings.TrimSpace(p.node.AgentCommit)
		pendingDetail := fmt.Sprintf("batch %s wave %d task created", batchID, p.wave)
		if fromCommit != "" {
			pendingDetail = pendingDetail + "; " + fromCommitDetailMarker + fromCommit
			commitPairs[upgID] = fromCommit
		}
		upgrades = append(upgrades, &store.AgentUpgrade{
			ID:               upgID,
			BatchID:          &batchIDCopy,
			NodeID:           &nodeIDCopy,
			NodeNameSnapshot: p.node.Name,
			IsRelay:          p.isRelay,
			Wave:             p.wave,
			FromVersion:      p.fromVersion,
			TargetVersion:    p.targetVersion,
			TargetOS:         p.asset.OS,
			TargetArch:       p.asset.Arch,
			TargetSHA256:     p.asset.SHA256,
			FileSize:         p.asset.SizeBytes,
			BusyPolicy:       busyPolicy,
			AllowDowngrade:   p.allowDowngrade,
			Status:           store.UpgradeStatusPending,
			ProgressPct:      0,
			StageHistoryJSON: store.MarshalUpgradeStageHistory([]store.UpgradeStageHistoryEntry{{
				Stage:  string(store.UpgradeStatusPending),
				TsMs:   now.UnixMilli(),
				Detail: pendingDetail,
			}}),
			InitiatedBy: initiatedBy,
			ClientIP:    clientIP,
			ExpiresAt:   expiresAt,
			CreatedAt:   now,
		})
	}

	if err := m.cfg.Store.AgentUpgrades().CreateBatchWithUpgrades(ctx, batch, upgrades); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return nil, &APIError{
				HTTPStatus: http.StatusConflict,
				Code:       CodeUpgradeAlreadyActive,
				Message:    "one or more selected nodes already have an active upgrade task",
			}
		}
		return nil, fmt.Errorf("create batch upgrades: %w", err)
	}

	m.mu.Lock()
	for id, commit := range commitPairs {
		m.fromCommits[id] = commit
	}
	m.batchDrainSec[batchID] = drainSec
	m.mu.Unlock()

	// Schedule initial Wave 1 (or Wave 2 if only Relays were selected).
	res, err := m.reconcileBatch(ctx, batchID, true)
	if err != nil {
		return nil, err
	}
	// Publish pending events for queued tasks so real-time UI reflects queued state immediately.
	for _, u := range res.Upgrades {
		if u.Status == store.UpgradeStatusPending {
			m.publishUpdate(u)
		}
	}
	return res, nil
}

// GetBatch returns the current batch summary and all its ordered upgrade tasks.
func (m *Manager) GetBatch(ctx context.Context, batchID string) (*BatchUpgradeResult, error) {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return nil, &APIError{HTTPStatus: http.StatusBadRequest, Code: CodeInvalidRequest, Message: "batch id is required"}
	}
	batch, err := m.cfg.Store.AgentUpgrades().GetBatchByID(ctx, batchID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &APIError{HTTPStatus: http.StatusNotFound, Code: CodeBatchNotFound, Message: "upgrade batch not found"}
		}
		return nil, fmt.Errorf("load upgrade batch: %w", err)
	}
	upgrades, err := m.cfg.Store.AgentUpgrades().ListByBatch(ctx, batchID)
	if err != nil {
		return nil, fmt.Errorf("list batch upgrades: %w", err)
	}
	return &BatchUpgradeResult{Batch: batch, Upgrades: upgrades}, nil
}

// ResumeBatch resumes a paused batch and dispatches available pending slots.
func (m *Manager) ResumeBatch(ctx context.Context, batchID string) (*BatchUpgradeResult, error) {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return nil, &APIError{HTTPStatus: http.StatusBadRequest, Code: CodeInvalidRequest, Message: "batch id is required"}
	}

	m.batchMu.Lock()
	defer m.batchMu.Unlock()

	batch, err := m.cfg.Store.AgentUpgrades().GetBatchByID(ctx, batchID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &APIError{HTTPStatus: http.StatusNotFound, Code: CodeBatchNotFound, Message: "upgrade batch not found"}
		}
		return nil, fmt.Errorf("load upgrade batch: %w", err)
	}
	if batch.Status != store.UpgradeBatchPaused {
		return nil, &APIError{
			HTTPStatus: http.StatusConflict,
			Code:       CodeBatchNotResumable,
			Message:    fmt.Sprintf("batch in status %q cannot be resumed (only paused batches can be resumed)", batch.Status),
		}
	}

	upgrades, err := m.cfg.Store.AgentUpgrades().ListByBatch(ctx, batchID)
	if err != nil {
		return nil, fmt.Errorf("list batch upgrades: %w", err)
	}
	pendingCount := 0
	for _, u := range upgrades {
		if u.Status == store.UpgradeStatusPending {
			pendingCount++
		}
	}
	if pendingCount == 0 {
		_, _ = m.reconcileBatchLocked(ctx, batchID, false)
		return nil, &APIError{
			HTTPStatus: http.StatusConflict,
			Code:       CodeBatchNotResumable,
			Message:    "paused batch has no pending tasks remaining to resume",
		}
	}

	batch.Status = store.UpgradeBatchRunning
	batch.FinishedAt = nil
	if err := m.cfg.Store.AgentUpgrades().UpdateBatch(ctx, batch); err != nil {
		return nil, fmt.Errorf("resume upgrade batch: %w", err)
	}

	return m.reconcileBatchLocked(ctx, batchID, true)
}

// CancelBatch cancels all pending tasks immediately and sends UPGRADE_CANCEL to
// any dispatched/downloading/verifying tasks in the batch. Tasks already in
// applying/restarting are allowed to finish truthfully.
func (m *Manager) CancelBatch(ctx context.Context, batchID string) (*BatchUpgradeResult, error) {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return nil, &APIError{HTTPStatus: http.StatusBadRequest, Code: CodeInvalidRequest, Message: "batch id is required"}
	}

	// Step 1: Mark batch canceled under batchMu first so concurrent completions
	// cannot dispatch additional pending slots while we cancel tasks.
	m.batchMu.Lock()
	batch, err := m.cfg.Store.AgentUpgrades().GetBatchByID(ctx, batchID)
	if err != nil {
		m.batchMu.Unlock()
		if errors.Is(err, store.ErrNotFound) {
			return nil, &APIError{HTTPStatus: http.StatusNotFound, Code: CodeBatchNotFound, Message: "upgrade batch not found"}
		}
		return nil, fmt.Errorf("load upgrade batch: %w", err)
	}
	if batch.Status == store.UpgradeBatchRunning || batch.Status == store.UpgradeBatchPaused {
		batch.Status = store.UpgradeBatchCanceled
		if uerr := m.cfg.Store.AgentUpgrades().UpdateBatch(ctx, batch); uerr != nil {
			m.batchMu.Unlock()
			return nil, fmt.Errorf("mark batch canceled: %w", uerr)
		}
	}
	m.batchMu.Unlock()

	// Step 2: Cancel all pending and cancelable in-flight tasks without holding batchMu.
	upgrades, err := m.cfg.Store.AgentUpgrades().ListByBatch(ctx, batchID)
	if err != nil {
		return nil, fmt.Errorf("list batch upgrades: %w", err)
	}
	for _, u := range upgrades {
		switch u.Status {
		case store.UpgradeStatusPending,
			store.UpgradeStatusDispatched,
			store.UpgradeStatusDownloading,
			store.UpgradeStatusVerifying:
			if _, cerr := m.cancelUpgradeInternal(ctx, u.ID, false); cerr != nil {
				// Ignore race where a task just transitioned to applying/restarting/terminal.
				m.cfg.Logger.Debug("batch cancel skipped task due to concurrent transition",
					"batch_id", batchID,
					"upgrade_id", u.ID,
					"err", cerr,
				)
			}
		}
	}

	// Step 3: Reconcile exact counts and final status/finished_at.
	return m.reconcileBatch(ctx, batchID, false)
}

func (m *Manager) validateNodeForBatch(
	ctx context.Context,
	nodeID string,
	req StartBatchUpgradeRequest,
	snap releases.Snapshot,
	dbDownstreamByRelay map[string]map[string]struct{},
) (validatedBatchNodePlan, *APIError) {
	node, err := m.cfg.Store.Nodes().GetByID(ctx, nodeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return validatedBatchNodePlan{}, &APIError{
				HTTPStatus: http.StatusNotFound,
				Code:       CodeNodeNotFound,
				Message:    "node not found",
			}
		}
		return validatedBatchNodePlan{}, &APIError{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "internal_error",
			Message:    fmt.Sprintf("load node %q: %v", nodeID, err),
		}
	}

	if node.SecretHash == hub.RevokedSecretHash {
		return validatedBatchNodePlan{}, &APIError{
			HTTPStatus: http.StatusConflict,
			Code:       CodeNodeRevoked,
			Message:    "node credentials are revoked",
		}
	}

	live, ok := m.cfg.Hub.GetNodeState(nodeID)
	if !ok || live.Revoked || live.Status != store.NodeStatusOnline || !live.Connected {
		if ok && live.Revoked {
			return validatedBatchNodePlan{}, &APIError{
				HTTPStatus: http.StatusConflict,
				Code:       CodeNodeRevoked,
				Message:    "node credentials are revoked",
			}
		}
		return validatedBatchNodePlan{}, &APIError{
			HTTPStatus: http.StatusConflict,
			Code:       CodeNodeOffline,
			Message:    "node must be online to start remote upgrade",
		}
	}

	caps := parseStringSliceJSON(node.CapabilitiesJSON)
	if !hasString(caps, protocol.CapSelfUpdateV1) {
		return validatedBatchNodePlan{}, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeLegacyManualOnly,
			Message:    "node runs a legacy Agent without self_update_v1; use install-agent.sh --upgrade-only",
		}
	}
	selfUpdate := parseSelfUpdateCapJSON(node.SelfUpdateJSON)
	if selfUpdate != nil && !selfUpdate.Supported {
		reason := strings.TrimSpace(selfUpdate.Reason)
		if reason == "" {
			reason = "unsupported"
		}
		return validatedBatchNodePlan{}, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeSelfUpdateUnsupported,
			Message:    fmt.Sprintf("node does not support remote self-update (%s)", reason),
		}
	}

	// Pre-check active upgrade conflict so the user receives exact per-node error details.
	if active, aerr := m.cfg.Store.AgentUpgrades().GetActiveByNodeID(ctx, nodeID); aerr == nil && active != nil {
		return validatedBatchNodePlan{}, &APIError{
			HTTPStatus: http.StatusConflict,
			Code:       CodeUpgradeAlreadyActive,
			Message:    "an active upgrade task is already in progress for this node",
		}
	}

	targetOS := strings.ToLower(strings.TrimSpace(node.OSName))
	targetArch := strings.ToLower(strings.TrimSpace(node.Arch))
	if targetOS == "" && (targetArch == "amd64" || targetArch == "arm64") {
		targetOS = "linux"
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
		return validatedBatchNodePlan{}, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeAssetMissing,
			Message:    fmt.Sprintf("no hosted Agent binary available for %s/%s", targetOS, targetArch),
		}
	}
	if reqVer := buildinfo.NormalizeVersion(req.TargetVersion); reqVer != "" && reqVer != buildinfo.NormalizeVersion(matchedAsset.Version) {
		return validatedBatchNodePlan{}, &APIError{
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
		return validatedBatchNodePlan{}, &APIError{
			HTTPStatus: http.StatusBadRequest,
			Code:       CodeUnsignedReleaseForStrictNode,
			Message:    "hosted release bundle lacks offline Ed25519 signature (SHA256SUMS.sig) and cannot be sent to a strict-mode node",
		}
	}

	fromVersion := buildinfo.NormalizeVersion(node.AgentVersion)
	targetVersion := buildinfo.NormalizeVersion(matchedAsset.Version)
	allowDowngradeFlag := false

	curSV, curErr := buildinfo.ParseSemVer(fromVersion)
	tgtSV, tgtErr := buildinfo.ParseSemVer(targetVersion)
	switch {
	case curErr == nil && tgtErr == nil:
		cmp := buildinfo.CompareSemVer(tgtSV, curSV)
		if cmp == 0 {
			return validatedBatchNodePlan{}, &APIError{
				HTTPStatus: http.StatusConflict,
				Code:       CodeAlreadyUpToDate,
				Message:    "node is already running the target version",
			}
		}
		if cmp < 0 {
			nodeAllows := selfUpdate != nil && selfUpdate.AllowDowngrade
			if !(req.AllowDowngrade && req.ConfirmDowngrade && nodeAllows) {
				return validatedBatchNodePlan{}, &APIError{
					HTTPStatus: http.StatusBadRequest,
					Code:       CodeDowngradeForbidden,
					Message:    "downgrade requires allow_downgrade=true, confirm_downgrade=true, and node local upgrade.allow_downgrade=true",
				}
			}
			allowDowngradeFlag = true
		}
	case curErr == nil && tgtErr != nil:
		nodeAllows := selfUpdate != nil && selfUpdate.AllowDowngrade
		if !(req.AllowDowngrade && req.ConfirmDowngrade && req.AllowDevOverwrite && nodeAllows) {
			return validatedBatchNodePlan{}, &APIError{
				HTTPStatus: http.StatusBadRequest,
				Code:       CodeDowngradeForbidden,
				Message:    "replacing a formal release with a dev build requires downgrade dual consent and allow_dev_overwrite=true",
			}
		}
		allowDowngradeFlag = true
	default:
		if !req.AllowDevOverwrite {
			return validatedBatchNodePlan{}, &APIError{
				HTTPStatus: http.StatusBadRequest,
				Code:       CodeDevOverwriteRequired,
				Message:    "upgrading a dev/unknown version node requires allow_dev_overwrite=true",
			}
		}
	}

	isRelay := len(m.cfg.Hub.DownstreamNodes(nodeID)) > 0 ||
		strings.TrimSpace(node.RelayListenAddr) != "" ||
		len(dbDownstreamByRelay[nodeID]) > 0
	wave := 1
	if isRelay {
		wave = 2
	}

	return validatedBatchNodePlan{
		node:           node,
		asset:          *matchedAsset,
		fromVersion:    fromVersion,
		targetVersion:  targetVersion,
		allowDowngrade: allowDowngradeFlag,
		isRelay:        isRelay,
		wave:           wave,
	}, nil
}

func (m *Manager) onBatchTaskTerminal(ctx context.Context, batchID string) {
	if strings.TrimSpace(batchID) == "" {
		return
	}
	_, _ = m.reconcileBatch(ctx, batchID, true)
}

func (m *Manager) driveIncompleteBatches(ctx context.Context) {
	batches, err := m.cfg.Store.AgentUpgrades().ListIncompleteBatches(ctx)
	if err != nil {
		return
	}
	for _, b := range batches {
		if b == nil || b.ID == "" {
			continue
		}
		_, _ = m.reconcileBatch(ctx, b.ID, b.Status == store.UpgradeBatchRunning)
	}
}

func (m *Manager) reconcileBatch(ctx context.Context, batchID string, scheduleNext bool) (*BatchUpgradeResult, error) {
	m.batchMu.Lock()
	defer m.batchMu.Unlock()
	return m.reconcileBatchLocked(ctx, batchID, scheduleNext)
}

// reconcileBatchLocked recomputes exact batch counters/status from persisted
// task rows and, when scheduleNext && status == running, dispatches available
// Wave 1 (parallel) or Wave 2 (serial Relay) slots. Caller MUST hold m.batchMu.
func (m *Manager) reconcileBatchLocked(ctx context.Context, batchID string, scheduleNext bool) (*BatchUpgradeResult, error) {
	for pass := 0; pass < 4; pass++ {
		batch, err := m.cfg.Store.AgentUpgrades().GetBatchByID(ctx, batchID)
		if err != nil {
			return nil, err
		}
		upgrades, err := m.cfg.Store.AgentUpgrades().ListByBatch(ctx, batchID)
		if err != nil {
			return nil, err
		}

		var (
			succeeded     int
			failed        int
			canceled      int
			pendingTotal  int
			inFlightTotal int
			inFlightWave1 int
			inFlightWave2 int
			pendingWave1  []*store.AgentUpgrade
			pendingWave2  []*store.AgentUpgrade
		)

		for _, u := range upgrades {
			switch u.Status {
			case store.UpgradeStatusSucceeded:
				succeeded++
			case store.UpgradeStatusFailed, store.UpgradeStatusRolledBack, store.UpgradeStatusTimeout:
				failed++
			case store.UpgradeStatusCanceled:
				canceled++
			case store.UpgradeStatusPending:
				pendingTotal++
				if u.Wave == 2 {
					pendingWave2 = append(pendingWave2, u)
				} else {
					pendingWave1 = append(pendingWave1, u)
				}
			default:
				// dispatched / downloading / verifying / applying / restarting / canceling
				inFlightTotal++
				if u.Wave == 2 {
					inFlightWave2++
				} else {
					inFlightWave1++
				}
			}
		}

		now := m.cfg.Now().UTC()
		prevStatus := batch.Status
		prevTotal := batch.TotalCount
		prevSucc := batch.SucceededCount
		prevFail := batch.FailedCount
		prevCancel := batch.CanceledCount
		prevFinished := batch.FinishedAt

		nextStatus := batch.Status
		nextFinished := batch.FinishedAt

		if pendingTotal == 0 && inFlightTotal == 0 {
			switch {
			case failed == 0 && canceled == 0:
				nextStatus = store.UpgradeBatchCompleted
			case batch.Status == store.UpgradeBatchCanceled && failed == 0:
				nextStatus = store.UpgradeBatchCanceled
			case canceled == len(upgrades) && len(upgrades) > 0:
				nextStatus = store.UpgradeBatchCanceled
			default:
				nextStatus = store.UpgradeBatchPartialFailed
			}
			if nextFinished == nil {
				t := now
				nextFinished = &t
			}
		} else {
			nextFinished = nil
			// Trigger pause_on_error ONLY when failed count strictly increased since last
			// persisted batch snapshot, so ResumeBatch will not immediately re-pause.
			if nextStatus == store.UpgradeBatchRunning &&
				batch.FailurePolicy == FailurePolicyPauseOnError &&
				failed > prevFail &&
				pendingTotal > 0 {
				nextStatus = store.UpgradeBatchPaused
			}
		}

		batch.Status = nextStatus
		batch.TotalCount = len(upgrades)
		batch.SucceededCount = succeeded
		batch.FailedCount = failed
		batch.CanceledCount = canceled
		batch.FinishedAt = nextFinished

		changed := batch.Status != prevStatus ||
			batch.TotalCount != prevTotal ||
			batch.SucceededCount != prevSucc ||
			batch.FailedCount != prevFail ||
			batch.CanceledCount != prevCancel ||
			!sameOptionalTime(batch.FinishedAt, prevFinished)
		if changed {
			if err := m.cfg.Store.AgentUpgrades().UpdateBatch(ctx, batch); err != nil {
				return nil, err
			}
		}

		if batch.FinishedAt != nil {
			m.mu.Lock()
			delete(m.batchDrainSec, batchID)
			m.mu.Unlock()
		}

		if !scheduleNext || batch.Status != store.UpgradeBatchRunning || pendingTotal == 0 {
			return &BatchUpgradeResult{Batch: batch, Upgrades: upgrades}, nil
		}

		dispatchedOrFailed := false

		// Wave 1: dispatch direct/proxy/leaf nodes up to max_concurrency.
		if len(pendingWave1) > 0 {
			avail := batch.MaxConcurrency - inFlightWave1
			for _, u := range pendingWave1 {
				if avail <= 0 {
					break
				}
				ok := m.dispatchPendingBatchTask(ctx, batch, u)
				dispatchedOrFailed = true
				if ok {
					avail--
					inFlightWave1++
				} else if batch.FailurePolicy == FailurePolicyPauseOnError {
					// Stop dispatching remaining pending tasks immediately on dispatch error.
					break
				}
			}
		} else if inFlightWave1 == 0 && inFlightWave2 == 0 && len(pendingWave2) > 0 {
			// Wave 2: strict serial (concurrency = 1) Relay scheduling after Wave 1 finishes.
			for _, u := range pendingWave2 {
				if !m.isWave2RelayEligible(ctx, u, upgrades) {
					continue
				}
				ok := m.dispatchPendingBatchTask(ctx, batch, u)
				dispatchedOrFailed = true
				if ok {
					// Strictly 1 Relay in flight at a time.
					break
				}
				if batch.FailurePolicy == FailurePolicyPauseOnError {
					break
				}
			}
		}

		if !dispatchedOrFailed {
			return &BatchUpgradeResult{Batch: batch, Upgrades: upgrades}, nil
		}
		// Loop to refresh counts/status (e.g. if a dispatch failed and paused or finished the batch).
	}

	batch, err := m.cfg.Store.AgentUpgrades().GetBatchByID(ctx, batchID)
	if err != nil {
		return nil, err
	}
	upgrades, err := m.cfg.Store.AgentUpgrades().ListByBatch(ctx, batchID)
	if err != nil {
		return nil, err
	}
	return &BatchUpgradeResult{Batch: batch, Upgrades: upgrades}, nil
}

// isWave2RelayEligible verifies that:
//  1. Every selected downstream node of this Relay in the batch is in a terminal state;
//  2. Every online downstream node of this Relay currently has ActiveTaskCount == 0;
//  3. No downstream node of this Relay currently has any active upgrade task.
func (m *Manager) isWave2RelayEligible(ctx context.Context, relayTask *store.AgentUpgrade, batchUpgrades []*store.AgentUpgrade) bool {
	if relayTask == nil || relayTask.NodeID == nil || strings.TrimSpace(*relayTask.NodeID) == "" {
		return false
	}
	relayID := *relayTask.NodeID

	downstreamSet := make(map[string]struct{})
	for _, id := range m.cfg.Hub.DownstreamNodes(relayID) {
		if id != "" && id != relayID {
			downstreamSet[id] = struct{}{}
		}
	}
	if dbChildren, err := m.cfg.Store.Nodes().List(ctx, store.NodeFilter{ViaRelayNodeID: relayID}); err == nil {
		for _, child := range dbChildren {
			if child != nil && child.ID != "" && child.ID != relayID {
				downstreamSet[child.ID] = struct{}{}
			}
		}
	}

	// 1. All selected downstream nodes in this batch must have reached terminal state.
	for _, other := range batchUpgrades {
		if other == nil || other.ID == relayTask.ID || other.NodeID == nil {
			continue
		}
		if _, isDownstream := downstreamSet[*other.NodeID]; isDownstream && !other.Status.IsTerminal() {
			return false
		}
	}

	// 2. All online downstream nodes must have 0 active commands and no downstream node may have an active upgrade.
	for childID := range downstreamSet {
		if st, ok := m.cfg.Hub.GetNodeState(childID); ok && st.Status == store.NodeStatusOnline && st.Connected {
			if m.cfg.Hub.ActiveTaskCount(childID) > 0 {
				return false
			}
		}
		if active, err := m.cfg.Store.AgentUpgrades().GetActiveByNodeID(ctx, childID); err == nil && active != nil {
			return false
		}
	}
	return true
}

// dispatchPendingBatchTask sends UPGRADE_REQ for a pending batch task and
// transitions it to dispatched (returning true) or failed (returning false).
func (m *Manager) dispatchPendingBatchTask(ctx context.Context, batch *store.AgentUpgradeBatch, upg *store.AgentUpgrade) bool {
	if upg == nil || upg.NodeID == nil || strings.TrimSpace(*upg.NodeID) == "" {
		return false
	}
	nodeID := *upg.NodeID

	failTask := func(code, msg string) bool {
		failAt := m.cfg.Now().UTC()
		failedUpg, _ := m.cfg.Store.AgentUpgrades().Transition(ctx, upg.ID, func(u *store.AgentUpgrade) (bool, error) {
			if u.Status != store.UpgradeStatusPending {
				return false, nil
			}
			u.Status = store.UpgradeStatusFailed
			u.ErrorCode = code
			u.ErrorMessage = msg
			u.FinishedAt = &failAt
			appendHistory(u, string(store.UpgradeStatusFailed), failAt, msg)
			return true, nil
		})
		m.forgetFromCommit(upg.ID)
		if failedUpg != nil {
			m.publishUpdate(failedUpg)
		}
		return false
	}

	// Re-check node liveness right before dispatch.
	if live, ok := m.cfg.Hub.GetNodeState(nodeID); !ok || live.Revoked || live.Status != store.NodeStatusOnline || !live.Connected {
		if ok && live.Revoked {
			return failTask(CodeNodeRevoked, "node credentials were revoked before dispatch")
		}
		return failTask(CodeNodeOffline, "node went offline before batch upgrade dispatch")
	}

	// Re-verify catalog asset consistency before sending manifest/sums.
	snap := m.cfg.Catalog.Current()
	var matched *releases.Asset
	if snap.Ready {
		for i := range snap.Assets {
			a := &snap.Assets[i]
			if a.OS == upg.TargetOS && a.Arch == upg.TargetArch {
				matched = a
				break
			}
		}
	}
	if matched == nil || matched.SHA256 != upg.TargetSHA256 || buildinfo.NormalizeVersion(matched.Version) != buildinfo.NormalizeVersion(upg.TargetVersion) {
		return failTask(CodeAssetChanged, "hosted release asset changed or became unavailable before dispatch")
	}

	now := m.cfg.Now().UTC()
	expiresAt := now.Add(time.Duration(protocol.DefaultUpgradeExpireSec) * time.Second)
	drainSec := m.getBatchDrainSec(batch.ID)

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

	if derr := m.cfg.Hub.DispatchUpgrade(ctx, nodeID, payload); derr != nil {
		return failTask(CodeDispatchFailed, fmt.Sprintf("failed to dispatch UPGRADE_REQ: %v", derr))
	}

	dispAt := m.cfg.Now().UTC()
	dispatchedUpg, err := m.cfg.Store.AgentUpgrades().Transition(ctx, upg.ID, func(u *store.AgentUpgrade) (bool, error) {
		if u.Status != store.UpgradeStatusPending {
			return false, nil
		}
		u.Status = store.UpgradeStatusDispatched
		u.ExpiresAt = expiresAt
		u.StartedAt = &dispAt
		appendHistory(u, string(store.UpgradeStatusDispatched), dispAt, "UPGRADE_REQ dispatched")
		return true, nil
	})
	if err != nil || dispatchedUpg == nil {
		return false
	}
	m.publishUpdate(dispatchedUpg)
	return true
}

func (m *Manager) getBatchDrainSec(batchID string) int {
	m.mu.Lock()
	sec := m.batchDrainSec[batchID]
	m.mu.Unlock()
	if sec <= 0 {
		return protocol.DefaultUpgradeDrainSec
	}
	return sec
}

func dedupeTrimmedIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func sameOptionalTime(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.UnixMilli() == b.UnixMilli()
}

func generateBatchID() (string, error) {
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "bat_" + hex.EncodeToString(b[:]), nil
}
