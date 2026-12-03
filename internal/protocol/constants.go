package protocol

import "errors"

// Frame size, heartbeat, execution, and transport fallback limits defined in
// docs/APIS-tech-spec-v1.0.md Section 3.
const (
	MaxFrameBytes               = 2 * 1024 * 1024 // 2 MiB hard limit per WSS text frame
	DefaultAuthTimeoutSec       = 5
	DefaultHeartbeatIntervalSec = 15
	HeartbeatOfflineTimeoutSec  = 45
	MaxMissedHeartbeatAcks      = 2
	DefaultExecTimeoutSec       = 60
	MaxExecTimeoutSec           = 300
	DefaultMaxOutputBytes       = 1048576 // 1 MiB
	StreamFlushIntervalMs       = 100
	StreamFlushBufferBytes      = 4096
	ExecDisconnectGraceSec      = 15
	WSSFallbackFailureCount     = 3
	LongPollTimeoutSec          = 30

	// Mutual challenge-response & HTTP HMAC authentication limits (P1-1).
	AuthNonceBytes      = 32  // 256-bit random nonce
	AuthNonceHexLen     = 64  // lowercase hex representation of AuthNonceBytes
	AuthClockSkewSec    = 300 // ±5 minutes maximum allowed clock skew
	AuthReplayWindowSec = 600 // 10 minutes (= 2 * AuthClockSkewSec) Nonce anti-replay window
	AuthProtocolV2      = 2   // Bidirectional challenge-response protocol version

	// Command-level Ed25519 signature & anti-replay limits (P1-2).
	ExecSigClockSkewSec = 120 // ±120 seconds maximum allowed command IssuedAt skew
	ExecReplayWindowSec = 240 // 4 minutes (= 2 * ExecSigClockSkewSec) anti-replay retention
	MaxServerPublicKeys = 2   // Maximum pinned Ed25519 server public keys per node (active + rotation)
)

// AuthMode values reported in AuthAckPayload.AuthMode.
const (
	AuthModeChallengeV1    = "challenge_v1"
	AuthModeLongPollHMACV1 = "longpoll_hmac_v1"
)

// HTTP authentication headers used by the HTTPS long-polling fallback endpoints.
// Plaintext X-APIS-Node-Secret is permanently abolished.
const (
	HeaderNodeID      = "X-APIS-Node-ID"
	HeaderTimestamp   = "X-APIS-Timestamp"
	HeaderNonce       = "X-APIS-Nonce"
	HeaderSignature   = "X-APIS-Signature"
	HeaderServerProof = "X-APIS-Server-Proof"
)

// MessageType identifies the kind of message carried by an Envelope.
type MessageType string

const (
	TypeAuthHello     MessageType = "AUTH_HELLO"
	TypeAuthChallenge MessageType = "AUTH_CHALLENGE"
	TypeAuthReq       MessageType = "AUTH_REQ"
	TypeAuthAck       MessageType = "AUTH_ACK"
	TypeHeartbeat     MessageType = "HEARTBEAT"
	TypeHeartbeatAck  MessageType = "HEARTBEAT_ACK"
	TypeExecReq       MessageType = "EXEC_REQ"
	TypeExecStream    MessageType = "EXEC_STREAM"
	TypeExecDone      MessageType = "EXEC_DONE"
	TypeExecCancel    MessageType = "EXEC_CANCEL"
)

// Valid reports whether t is one of the 10 supported protocol message types.
func (t MessageType) Valid() bool {
	switch t {
	case TypeAuthHello,
		TypeAuthChallenge,
		TypeAuthReq,
		TypeAuthAck,
		TypeHeartbeat,
		TypeHeartbeatAck,
		TypeExecReq,
		TypeExecStream,
		TypeExecDone,
		TypeExecCancel:
		return true
	default:
		return false
	}
}

// ConnectMode indicates how an agent connects to the central server.
type ConnectMode string

const (
	ConnectModeDirect ConnectMode = "direct"
	ConnectModeProxy  ConnectMode = "proxy"
	ConnectModeRelay  ConnectMode = "relay"
)

// Valid reports whether m is a recognized agent connection mode.
func (m ConnectMode) Valid() bool {
	switch m {
	case ConnectModeDirect, ConnectModeProxy, ConnectModeRelay:
		return true
	default:
		return false
	}
}

// StreamType identifies the output stream of an EXEC_STREAM chunk.
type StreamType string

const (
	StreamStdout StreamType = "stdout"
	StreamStderr StreamType = "stderr"
)

// Valid reports whether s is a supported process output stream.
func (s StreamType) Valid() bool {
	switch s {
	case StreamStdout, StreamStderr:
		return true
	default:
		return false
	}
}

// ExecStatus represents the terminal status reported in EXEC_DONE.
type ExecStatus string

const (
	ExecStatusCompleted ExecStatus = "completed"
	ExecStatusTimeout   ExecStatus = "timeout"
	ExecStatusCanceled  ExecStatus = "canceled"
	ExecStatusError     ExecStatus = "error"
)

// Valid reports whether s is a recognized command execution terminal status.
func (s ExecStatus) Valid() bool {
	switch s {
	case ExecStatusCompleted, ExecStatusTimeout, ExecStatusCanceled, ExecStatusError:
		return true
	default:
		return false
	}
}

// TaskStatusConnectionLost marks a task whose node disconnected beyond the
// reconnect grace period while executing.
const TaskStatusConnectionLost = "CONNECTION_LOST"

// ErrorCode defines machine-readable protocol error codes.
type ErrorCode string

const (
	ErrCodeRevoked             ErrorCode = "ERR_REVOKED"
	ErrCodeAuthFailed          ErrorCode = "ERR_AUTH_FAILED"
	ErrCodeInvalidMessage      ErrorCode = "ERR_INVALID_MESSAGE"
	ErrCodeFrameTooLarge       ErrorCode = "ERR_FRAME_TOO_LARGE"
	ErrCodeServerAuthFailed    ErrorCode = "ERR_SERVER_AUTH_FAILED"
	ErrCodeClockSkew           ErrorCode = "ERR_CLOCK_SKEW"
	ErrCodeReplayDetected      ErrorCode = "ERR_REPLAY_DETECTED"
	ErrCodeAuthUpgradeRequired ErrorCode = "ERR_AUTH_UPGRADE_REQUIRED"
)

// Sentinel errors returned by protocol encoding, decoding, and validation helpers.
var (
	ErrNilEnvelope        = errors.New("protocol: nil envelope")
	ErrNilTarget          = errors.New("protocol: nil decode target")
	ErrInvalidMessageType = errors.New("protocol: invalid message type")
	ErrFrameTooLarge      = errors.New("protocol: frame exceeds max size")
	ErrEmptyPayload       = errors.New("protocol: empty payload")
	ErrRevoked            = errors.New("protocol: node credentials revoked")
	ErrInvalidAuthKey     = errors.New("protocol: invalid auth key")
	ErrInvalidNonce       = errors.New("protocol: invalid auth nonce")
	ErrInvalidProof       = errors.New("protocol: invalid auth proof")
	ErrClockSkew          = errors.New("protocol: clock skew exceeds allowed window")
	ErrInvalidPublicKey   = errors.New("protocol: invalid server public key")
	ErrTooManyPublicKeys  = errors.New("protocol: too many server public keys")
	ErrInvalidPrivateKey  = errors.New("protocol: invalid server private key")
	ErrInvalidSignature   = errors.New("protocol: invalid server signature")
)
