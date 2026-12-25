package hub

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// RevokedSecretHash is the sentinel secret_hash persisted in SQLite when a
// node's credentials have been revoked. store.NodeRepository.UpdateSecretHash
// rejects empty strings, so this non-empty sentinel marks revocation cleanly.
const RevokedSecretHash = "revoked"

// HTTP authentication headers used by the HTTPS long-polling fallback endpoints.
// Aliased from internal/protocol (Single Source of Truth).
const (
	HeaderNodeID      = protocol.HeaderNodeID
	HeaderTimestamp   = protocol.HeaderTimestamp
	HeaderNonce       = protocol.HeaderNonce
	HeaderSignature   = protocol.HeaderSignature
	HeaderServerProof = protocol.HeaderServerProof
)

// ConnectionLostWarning is the system warning attached to tasks that lose
// connectivity beyond the reconnect grace period (Tech Spec Section 3.4).
const ConnectionLostWarning = "目标节点在执行期间断联，无法确认该命令是否已生效，切勿盲目重复执行非幂等写操作"

// Sentinel errors returned by Hub operations.
var (
	ErrNodeNotFound       = errors.New("hub: node not found")
	ErrNodeOffline        = errors.New("hub: node is offline")
	ErrNodeRevoked        = errors.New("hub: node credentials revoked")
	ErrAuthFailed         = errors.New("hub: authentication failed")
	ErrClockSkew          = errors.New("hub: request timestamp outside allowed clock skew window")
	ErrReplayDetected     = errors.New("hub: request nonce replay detected")
	ErrLegacyAuthRejected = errors.New("hub: legacy plaintext authentication rejected")
	ErrQueryNotAllowed    = errors.New("hub: query parameters are not permitted on signed agent endpoints")
	ErrTaskNotFound       = errors.New("hub: task not found")
	ErrTaskExists         = errors.New("hub: task already exists")
	ErrInvalidRequest         = errors.New("hub: invalid request")
	ErrHubClosed              = errors.New("hub: hub closed")
	ErrSendQueueFull          = errors.New("hub: node outbound queue is full")
	ErrCancelUndelivered      = errors.New("hub: EXEC_CANCEL was not delivered to an active transport")
	ErrUpgradeNotFound          = errors.New("hub: upgrade task not found")
	ErrUpgradeNotDownloadable   = errors.New("hub: upgrade task is not downloadable")
	ErrLegacyUpgradeSigDisabled = errors.New("hub: legacy upgrade signature v1 fallback is disabled; upgrade agent manually to a v2-capable release")
)

// UpgradeDownloadAuthorization describes the verified binary artifact a node is
// authorized to stream from GET /api/v1/agent/upgrades/{upgradeId}/binary.
type UpgradeDownloadAuthorization struct {
	UpgradeID    string
	NodeID       string
	TargetOS     string
	TargetArch   string
	TargetSHA256 string
	FileSize     int64
}

// UpgradeDownloadAuthorizer checks whether nodeID owns upgradeID and whether
// the upgrade is currently downloadable. Cross-node IDOR attempts MUST return
// ErrUpgradeNotFound so 404 is returned without disclosing task existence.
type UpgradeDownloadAuthorizer func(ctx context.Context, nodeID, upgradeID string) (*UpgradeDownloadAuthorization, error)

// UpgradeCallbacks wires Hub upgrade events and download authorization into
// internal/server/upgrade.Manager without introducing an import cycle.
type UpgradeCallbacks struct {
	OnUpgradeStatus     func(nodeID string, status protocol.UpgradeStatusPayload)
	OnNodeAuthenticated func(nodeID string, meta protocol.AgentMeta)
	DownloadAuthorizer  UpgradeDownloadAuthorizer
	ReleaseCatalog      *releases.Catalog
}

// TransportKind describes how an agent is currently attached to the Hub.
type TransportKind string

const (
	TransportNone     TransportKind = ""
	TransportWSS      TransportKind = "wss"
	TransportLongPoll TransportKind = "long_poll"
)

// Config configures timeouts, intervals, and hooks for the Agent Hub.
// Zero values fall back to protocol defaults.
type Config struct {
	AuthTimeout         time.Duration
	AuthClockSkew       time.Duration
	NonceReplayWindow       time.Duration
	MaxReplayEntries        int
	MaxReplayEntriesPerNode int
	HeartbeatInterval   time.Duration
	OfflineTimeout      time.Duration
	SweepInterval       time.Duration
	LongPollTimeout     time.Duration
	ExecDisconnectGrace time.Duration
	WriteTimeout        time.Duration
	SendQueueSize       int
	MaxPollQueueSize          int
	DisableLegacyUpgradeSigV1 bool
	SigningPrivateKey         ed25519.PrivateKey
	Logger              *slog.Logger
	Now                 func() time.Time
	OnNodeStatus        func(NodeStatusEvent)
	UpgradeCallbacks    UpgradeCallbacks
}

func (c Config) withDefaults() Config {
	if c.AuthTimeout <= 0 {
		c.AuthTimeout = time.Duration(protocol.DefaultAuthTimeoutSec) * time.Second
	}
	if c.AuthClockSkew <= 0 {
		c.AuthClockSkew = time.Duration(protocol.AuthClockSkewSec) * time.Second
	}
	if c.NonceReplayWindow <= 0 {
		c.NonceReplayWindow = time.Duration(protocol.AuthReplayWindowSec) * time.Second
	}
	if minWindow := 2 * c.AuthClockSkew; c.NonceReplayWindow < minWindow {
		c.NonceReplayWindow = minWindow
	}
	if c.MaxReplayEntries <= 0 {
		c.MaxReplayEntries = defaultMaxReplayEntries
	}
	if c.MaxReplayEntriesPerNode <= 0 {
		c.MaxReplayEntriesPerNode = defaultMaxReplayEntriesPerNode
		if scaled := int(c.NonceReplayWindow.Seconds()) * 32; scaled > c.MaxReplayEntriesPerNode {
			c.MaxReplayEntriesPerNode = scaled
		}
	}
	if c.MaxReplayEntriesPerNode > c.MaxReplayEntries {
		c.MaxReplayEntriesPerNode = c.MaxReplayEntries
	}
	if c.HeartbeatInterval <= 0 {
		c.HeartbeatInterval = time.Duration(protocol.DefaultHeartbeatIntervalSec) * time.Second
	}
	if c.OfflineTimeout <= 0 {
		c.OfflineTimeout = time.Duration(protocol.HeartbeatOfflineTimeoutSec) * time.Second
	}
	if c.SweepInterval <= 0 {
		c.SweepInterval = 5 * time.Second
	}
	if c.LongPollTimeout <= 0 {
		c.LongPollTimeout = time.Duration(protocol.LongPollTimeoutSec) * time.Second
	}
	if c.ExecDisconnectGrace <= 0 {
		c.ExecDisconnectGrace = time.Duration(protocol.ExecDisconnectGraceSec) * time.Second
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = 10 * time.Second
	}
	if c.SendQueueSize <= 0 {
		c.SendQueueSize = 128
	}
	if c.MaxPollQueueSize <= 0 {
		c.MaxPollQueueSize = 256
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if c.Now == nil {
		c.Now = func() time.Time { return time.Now().UTC() }
	}
	return c
}

// NodeStatusEvent describes a transition in a node's availability state or
// authenticated Agent metadata (e.g. version/capabilities after remote upgrade).
type NodeStatusEvent struct {
	NodeID         string                         `json:"node_id"`
	OldStatus      store.NodeStatus               `json:"old_status"`
	NewStatus      store.NodeStatus               `json:"new_status"`
	ViaRelayNodeID string                         `json:"via_relay_node_id,omitempty"`
	Reason         string                         `json:"reason,omitempty"`
	AgentVersion   string                         `json:"agent_version,omitempty"`
	AgentCommit    string                         `json:"agent_commit,omitempty"`
	OSName         string                         `json:"os_name,omitempty"`
	Arch           string                         `json:"arch,omitempty"`
	Capabilities   []string                       `json:"capabilities,omitempty"`
	SelfUpdate     *protocol.SelfUpdateCapability `json:"self_update,omitempty"`
	Timestamp      time.Time                      `json:"timestamp"`
}

// NodeState is a thread-safe read-only snapshot of a node's live Hub state.
type NodeState struct {
	NodeID          string
	Status          store.NodeStatus
	Transport       TransportKind
	ConnectMode     protocol.ConnectMode
	ViaRelayNodeID  string
	RelayListenAddr string
	LastHeartbeatAt time.Time
	Metrics         *protocol.HeartbeatPayload
	Connected       bool
	Revoked         bool
}

// TaskHandler defines optional callbacks invoked for streaming output and
// terminal completion of a dispatched command. Callbacks are always executed
// without holding internal Hub mutexes.
type TaskHandler struct {
	OnStream func(protocol.ExecStreamPayload)
	OnDone   func(TaskResult)
}

// TaskResult represents the terminal outcome of a dispatched command, either
// reported by the agent via EXEC_DONE or synthesized by the Hub (e.g. CONNECTION_LOST).
type TaskResult struct {
	TaskID     string
	NodeID     string
	ExitCode   int
	Status     string
	Truncated  bool
	DurationMS int64
	ErrorMsg   string
}

// TaskHandle represents an in-flight command execution tracked by the Hub.
type TaskHandle struct {
	TaskID string
	NodeID string
	doneCh <-chan TaskResult
}

// Done returns a channel that receives the terminal TaskResult and is then closed.
func (t *TaskHandle) Done() <-chan TaskResult {
	return t.doneCh
}

// Wait blocks until the task completes or ctx is canceled.
func (t *TaskHandle) Wait(ctx context.Context) (TaskResult, error) {
	select {
	case res := <-t.doneCh:
		return res, nil
	case <-ctx.Done():
		return TaskResult{}, ctx.Err()
	}
}
