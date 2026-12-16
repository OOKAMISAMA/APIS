package upgrade

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// Default state-machine timeout settings aligned with Agent 80s watchdog / 150s deadline.
const (
	DefaultDispatchTimeout     = 60 * time.Second
	DefaultCancelOnlineTimeout = 60 * time.Second
	DefaultVerifyTimeout       = time.Duration(protocol.DefaultUpgradeVerifySec) * time.Second // 210s
	DefaultSweepInterval       = 5 * time.Second

	FailurePolicyContinue     = "continue"
	FailurePolicyPauseOnError = "pause_on_error"

	DefaultBatchMaxConcurrency = 3
	MinBatchMaxConcurrency     = 1
	MaxBatchMaxConcurrency     = 10
)

// Machine-readable error codes returned by upgrade.Manager and mapped by REST API.
const (
	CodeNodeNotFound                 = "node_not_found"
	CodeNodeOffline                  = "node_offline"
	CodeNodeRevoked                  = "node_revoked"
	CodeLegacyManualOnly             = "legacy_manual_only"
	CodeSelfUpdateUnsupported        = "self_update_unsupported"
	CodeAssetMissing                 = "asset_missing"
	CodeTargetVersionMismatch        = "target_version_mismatch"
	CodeUnsignedReleaseForStrictNode = "unsigned_release_for_strict_node"
	CodeAlreadyUpToDate              = "already_up_to_date"
	CodeDowngradeForbidden           = "downgrade_forbidden"
	CodeDevOverwriteRequired         = "dev_overwrite_required"
	CodeRelayImpactConfirmRequired   = "relay_impact_confirmation_required"
	CodeRelayDownstreamBusy          = "relay_downstream_busy"
	CodeUpgradeAlreadyActive         = "upgrade_already_active"
	CodeUpgradeNotFound              = "upgrade_not_found"
	CodeUpgradeNotCancelable         = "upgrade_not_cancelable"
	CodeUpgradeAlreadyTerminal       = "upgrade_already_terminal"
	CodeInvalidRequest               = "invalid_request"
	CodeDispatchFailed               = "dispatch_failed"
	CodeBatchNotFound                = "batch_not_found"
	CodeBatchNotResumable            = "batch_not_resumable"
	CodeBatchValidationFailed        = "batch_validation_failed"
	CodeAssetChanged                 = "asset_changed"
)

// APIError is a structured domain error carrying HTTP status, machine code,
// human message, and optional contextual metadata (e.g. blocking downstream nodes
// or per-node batch validation errors).
type APIError struct {
	HTTPStatus    int
	Code          string
	Message       string
	BlockingNodes []BlockingNodeInfo
	NodeErrors    []BatchNodeValidationError
	Err           error
}

// BatchNodeValidationError captures a structured per-node pre-flight failure
// during batch upgrade creation.
type BatchNodeValidationError struct {
	NodeID        string             `json:"node_id"`
	Name          string             `json:"name,omitempty"`
	Code          string             `json:"code"`
	Message       string             `json:"message"`
	BlockingNodes []BlockingNodeInfo `json:"blocking_nodes,omitempty"`
}

// BlockingNodeInfo identifies a downstream node blocking a Relay upgrade.
type BlockingNodeInfo struct {
	NodeID string `json:"node_id"`
	Name   string `json:"name,omitempty"`
	Reason string `json:"reason"`
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

func (e *APIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// AsAPIError extracts *APIError from err if present.
func AsAPIError(err error) (*APIError, bool) {
	var ae *APIError
	if errors.As(err, &ae) && ae != nil {
		return ae, true
	}
	return nil, false
}

// HubController defines the Hub operations required by upgrade.Manager.
// *hub.Hub satisfies this interface directly.
type HubController interface {
	GetNodeState(nodeID string) (hub.NodeState, bool)
	DownstreamNodes(relayNodeID string) []string
	ActiveTaskCount(nodeID string) int
	DispatchUpgrade(ctx context.Context, nodeID string, req protocol.UpgradeReqPayload) error
	CancelUpgrade(ctx context.Context, nodeID, upgradeID string) error
}

var _ HubController = (*hub.Hub)(nil)

// UpgradeEvent is published to SSE subscribers on every meaningful upgrade
// transition or throttled progress tick (`event: node_upgrade_updated`).
type UpgradeEvent struct {
	UpgradeID     string                   `json:"upgrade_id"`
	BatchID       string                   `json:"batch_id,omitempty"`
	NodeID        string                   `json:"node_id"`
	FromVersion   string                   `json:"from_version"`
	TargetVersion string                   `json:"target_version"`
	Status        store.AgentUpgradeStatus `json:"status"`
	ProgressPct   int                      `json:"progress_pct"`
	ErrorCode     string                   `json:"error_code,omitempty"`
	ErrorMessage  string                   `json:"error_message,omitempty"`
	UpdatedAt     time.Time                `json:"updated_at"`
}

// StartNodeUpgradeRequest configures a single-node remote upgrade.
type StartNodeUpgradeRequest struct {
	NodeID             string
	TargetVersion      string
	BusyPolicy         string
	DrainTimeoutSec    int
	AllowDowngrade     bool
	ConfirmDowngrade   bool
	AllowDevOverwrite  bool
	ConfirmRelayImpact bool
	InitiatedBy        string
	ClientIP           string
}

// StartBatchUpgradeRequest configures a topology-aware multi-node batch upgrade.
type StartBatchUpgradeRequest struct {
	NodeIDs            []string
	TargetVersion      string
	MaxConcurrency     int
	FailurePolicy      string
	BusyPolicy         string
	DrainTimeoutSec    int
	AllowDowngrade     bool
	ConfirmDowngrade   bool
	AllowDevOverwrite  bool
	ConfirmRelayImpact bool
	InitiatedBy        string
	ClientIP           string
}

// BatchUpgradeResult pairs a batch summary with its ordered upgrade tasks.
type BatchUpgradeResult struct {
	Batch    *store.AgentUpgradeBatch
	Upgrades []*store.AgentUpgrade
}

// Config configures an upgrade.Manager instance.
type Config struct {
	Store               store.Store
	Hub                 HubController
	Catalog             *releases.Catalog
	OnUpgradeUpdated    func(UpgradeEvent)
	DispatchTimeout     time.Duration
	CancelOnlineTimeout time.Duration
	VerifyTimeout       time.Duration
	SweepInterval       time.Duration
	DisableSweeper      bool
	Logger              *slog.Logger
	Now                 func() time.Time
}

func (c Config) withDefaults() (Config, error) {
	if c.Store == nil {
		return c, fmt.Errorf("upgrade manager: nil store")
	}
	if c.Hub == nil {
		return c, fmt.Errorf("upgrade manager: nil hub")
	}
	if c.Catalog == nil {
		return c, fmt.Errorf("upgrade manager: nil release catalog")
	}
	if c.DispatchTimeout <= 0 {
		c.DispatchTimeout = DefaultDispatchTimeout
	}
	if c.CancelOnlineTimeout <= 0 {
		c.CancelOnlineTimeout = DefaultCancelOnlineTimeout
	}
	if c.VerifyTimeout <= 0 {
		c.VerifyTimeout = DefaultVerifyTimeout
	}
	if c.SweepInterval <= 0 {
		c.SweepInterval = DefaultSweepInterval
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Now == nil {
		c.Now = func() time.Time { return time.Now().UTC() }
	}
	return c, nil
}
