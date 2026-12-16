package protocol

// SelfUpdateCapability describes whether a managed node supports central-controlled
// remote self-update, its runtime mode, and its local verification/downgrade policy.
type SelfUpdateCapability struct {
	Supported        bool   `json:"supported"`
	Reason           string `json:"reason,omitempty"`             // disabled_by_config | binary_dir_not_writable | state_dir_not_writable | container_environment | no_service_manager | unsupported_os
	RuntimeMode      string `json:"runtime_mode,omitempty"`       // systemd | container | standalone
	VerifyReleaseSig string `json:"verify_release_sig,omitempty"` // "strict" (default) | "server_only"
	AllowDowngrade   bool   `json:"allow_downgrade,omitempty"`
}

// AgentMeta describes a managed node's runtime environment, version metadata,
// capabilities, and relay topology.
type AgentMeta struct {
	AgentVersion        string                `json:"agent_version"`
	GitCommit           string                `json:"git_commit,omitempty"`
	OS                  string                `json:"os,omitempty"`
	OSInfo              string                `json:"os_info"`
	Arch                string                `json:"arch"`
	InternalIP          string                `json:"internal_ip"`
	ConnectMode         ConnectMode           `json:"connect_mode"`
	ViaRelayNodeID      string                `json:"via_relay_node_id,omitempty"`
	RelayListenAddr     string                `json:"relay_listen_addr,omitempty"`
	Capabilities        []string              `json:"capabilities,omitempty"`
	SelfUpdate          *SelfUpdateCapability `json:"self_update,omitempty"`
	RolledBackUpgradeID string                `json:"rolled_back_upgrade_id,omitempty"`
	RolledBackReason    string                `json:"rolled_back_reason,omitempty"`
}

// AuthHelloPayload is sent by an Agent as the first WSS frame to initiate
// mutual challenge-response authentication. Plaintext node_secret is never sent.
type AuthHelloPayload struct {
	NodeID       string    `json:"node_id"`
	ClientNonce  string    `json:"client_nonce"`
	AgentMeta    AgentMeta `json:"agent_meta"`
	ProtocolVer  int       `json:"protocol_ver,omitempty"`
	Capabilities []string  `json:"capabilities,omitempty"`
}

// AuthChallengePayload is sent by the Server in response to AUTH_HELLO with
// its random nonce, timestamp (Unix ms), and HMAC-SHA256 server_proof.
type AuthChallengePayload struct {
	ServerNonce string `json:"server_nonce"`
	ServerTime  int64  `json:"server_time"`
	ServerProof string `json:"server_proof"`
}

// AuthReqPayload is sent by an Agent after verifying AUTH_CHALLENGE in WSS
// (carrying node_id and client_proof), or over signed HTTPS POST /report to
// activate a LongPoll session (carrying node_id and agent_meta).
// Plaintext node_secret is strictly forbidden on the wire.
type AuthReqPayload struct {
	NodeID      string     `json:"node_id"`
	ClientProof string     `json:"client_proof,omitempty"`
	AgentMeta   *AgentMeta `json:"agent_meta,omitempty"`
}

// AuthAckPayload is returned by the Server in response to AUTH_REQ (or to
// reject AUTH_HELLO with an error code such as ERR_REVOKED / ERR_AUTH_FAILED).
type AuthAckPayload struct {
	OK                   bool      `json:"ok"`
	ErrorCode            ErrorCode `json:"error_code,omitempty"`
	Error                string    `json:"error,omitempty"`
	HeartbeatIntervalSec int       `json:"heartbeat_interval_sec,omitempty"`
	ServerTime           int64     `json:"server_time"`
	AuthMode             string    `json:"auth_mode,omitempty"`
	ServerSig            string    `json:"server_sig,omitempty"`
}

// IsRevoked reports whether the server rejected authentication due to revoked credentials.
func (p AuthAckPayload) IsRevoked() bool {
	return p.ErrorCode == ErrCodeRevoked || p.Error == string(ErrCodeRevoked)
}

// HeartbeatPayload is sent periodically by an Agent to report node metrics and active tasks.
type HeartbeatPayload struct {
	CPUPct       float64  `json:"cpu_pct"`
	MemPct       float64  `json:"mem_pct"`
	DiskPct      float64  `json:"disk_pct"`
	Load1m       float64  `json:"load_1m"`
	UptimeSec    int64    `json:"uptime_sec"`
	RunningTasks []string `json:"running_tasks"`
}

// HeartbeatAckPayload is sent by the Server in response to HEARTBEAT for half-open detection.
type HeartbeatAckPayload struct {
	ServerTime int64 `json:"server_time,omitempty"`
}

// ExecReqPayload is sent by the Server to start a non-interactive command on a node.
type ExecReqPayload struct {
	TaskID         string            `json:"task_id"`
	Command        string            `json:"command"`
	TimeoutSec     int               `json:"timeout_sec"`
	MaxOutputBytes int               `json:"max_output_bytes"`
	Env            map[string]string `json:"env,omitempty"`
	IssuedAt       int64             `json:"issued_at,omitempty"`
	Nonce          string            `json:"nonce,omitempty"`
	ServerSig      string            `json:"server_sig,omitempty"`
}

// EffectiveTimeoutSec returns TimeoutSec clamped to the protocol default and ceiling.
func (p ExecReqPayload) EffectiveTimeoutSec() int {
	if p.TimeoutSec <= 0 {
		return DefaultExecTimeoutSec
	}
	if p.TimeoutSec > MaxExecTimeoutSec {
		return MaxExecTimeoutSec
	}
	return p.TimeoutSec
}

// EffectiveMaxOutputBytes returns MaxOutputBytes clamped to the 1 MiB protocol cap.
func (p ExecReqPayload) EffectiveMaxOutputBytes() int {
	if p.MaxOutputBytes <= 0 || p.MaxOutputBytes > DefaultMaxOutputBytes {
		return DefaultMaxOutputBytes
	}
	return p.MaxOutputBytes
}

// ExecStreamPayload carries a UTF-8 safe chunk of stdout or stderr output from an Agent.
type ExecStreamPayload struct {
	TaskID string     `json:"task_id"`
	Seq    int64      `json:"seq"`
	Stream StreamType `json:"stream"`
	Chunk  string     `json:"chunk"`
}

// ExecDonePayload reports the terminal state of an executed command.
type ExecDonePayload struct {
	TaskID     string     `json:"task_id"`
	ExitCode   int        `json:"exit_code"`
	Status     ExecStatus `json:"status"`
	Truncated  bool       `json:"truncated"`
	DurationMS int64      `json:"duration_ms"`
	ErrorMsg   string     `json:"error_msg,omitempty"`
}

// ExecCancelPayload is sent by the Server to terminate an active command's process group.
type ExecCancelPayload struct {
	TaskID    string `json:"task_id"`
	IssuedAt  int64  `json:"issued_at,omitempty"`
	Nonce     string `json:"nonce,omitempty"`
	ServerSig string `json:"server_sig,omitempty"`
}

// UpgradeReqPayload is sent by the Server to instruct a managed Agent to perform
// a zero-trust, offline-verified atomic self-update.
type UpgradeReqPayload struct {
	UpgradeID           string `json:"upgrade_id"`
	TargetVersion       string `json:"target_version"`
	TargetOS            string `json:"target_os"`
	TargetArch          string `json:"target_arch"`
	SHA256              string `json:"sha256"`
	FileSize            int64  `json:"file_size"`
	DownloadPath        string `json:"download_path"`
	BusyPolicy          string `json:"busy_policy,omitempty"`
	DrainTimeoutSec     int    `json:"drain_timeout_sec,omitempty"`
	AllowDowngrade      bool   `json:"allow_downgrade,omitempty"`
	ReleaseManifestText string `json:"release_manifest_text,omitempty"`
	ReleaseSumsText     string `json:"release_sums_text,omitempty"`
	ReleaseSumsSigB64   string `json:"release_sums_sig_b64,omitempty"`
	IssuedAt            int64  `json:"issued_at"`
	ExpiresAt           int64  `json:"expires_at"`
	Nonce               string `json:"nonce"`
	ServerSig           string `json:"server_sig"`
}

// EffectiveBusyPolicy returns BusyPolicy normalized to "reject" or "drain".
func (p UpgradeReqPayload) EffectiveBusyPolicy() string {
	if p.BusyPolicy == UpgradeBusyPolicyDrain {
		return UpgradeBusyPolicyDrain
	}
	return UpgradeBusyPolicyReject
}

// EffectiveDrainTimeoutSec returns DrainTimeoutSec clamped to safe bounds.
func (p UpgradeReqPayload) EffectiveDrainTimeoutSec() int {
	if p.DrainTimeoutSec <= 0 {
		return DefaultUpgradeDrainSec
	}
	if p.DrainTimeoutSec > MaxUpgradeDrainSec {
		return MaxUpgradeDrainSec
	}
	return p.DrainTimeoutSec
}

// UpgradeCancelPayload is sent by the Server to cancel an in-flight upgrade
// before atomic binary replacement begins.
type UpgradeCancelPayload struct {
	UpgradeID string `json:"upgrade_id"`
	IssuedAt  int64  `json:"issued_at"`
	Nonce     string `json:"nonce"`
	ServerSig string `json:"server_sig"`
}

// UpgradeStatusPayload is sent by an Agent to report upgrade lifecycle stages,
// throttled download progress, or terminal failure/cancellation states.
type UpgradeStatusPayload struct {
	UpgradeID       string       `json:"upgrade_id"`
	Stage           UpgradeStage `json:"stage"`
	ProgressPct     int          `json:"progress_pct,omitempty"`
	BytesDownloaded int64        `json:"bytes_downloaded,omitempty"`
	TotalBytes      int64        `json:"total_bytes,omitempty"`
	CurrentVersion  string       `json:"current_version,omitempty"`
	ErrorCode       string       `json:"error_code,omitempty"`
	ErrorMsg        string       `json:"error_msg,omitempty"`
}
