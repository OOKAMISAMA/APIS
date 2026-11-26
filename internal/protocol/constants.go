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
)

// MessageType identifies the kind of message carried by an Envelope.
type MessageType string

const (
	TypeAuthReq      MessageType = "AUTH_REQ"
	TypeAuthAck      MessageType = "AUTH_ACK"
	TypeHeartbeat    MessageType = "HEARTBEAT"
	TypeHeartbeatAck MessageType = "HEARTBEAT_ACK"
	TypeExecReq      MessageType = "EXEC_REQ"
	TypeExecStream   MessageType = "EXEC_STREAM"
	TypeExecDone     MessageType = "EXEC_DONE"
	TypeExecCancel   MessageType = "EXEC_CANCEL"
)

// Valid reports whether t is one of the 8 supported protocol message types.
func (t MessageType) Valid() bool {
	switch t {
	case TypeAuthReq,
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
	ErrCodeRevoked        ErrorCode = "ERR_REVOKED"
	ErrCodeAuthFailed     ErrorCode = "ERR_AUTH_FAILED"
	ErrCodeInvalidMessage ErrorCode = "ERR_INVALID_MESSAGE"
	ErrCodeFrameTooLarge  ErrorCode = "ERR_FRAME_TOO_LARGE"
)

// Sentinel errors returned by protocol encoding, decoding, and validation helpers.
var (
	ErrNilEnvelope        = errors.New("protocol: nil envelope")
	ErrNilTarget          = errors.New("protocol: nil decode target")
	ErrInvalidMessageType = errors.New("protocol: invalid message type")
	ErrFrameTooLarge      = errors.New("protocol: frame exceeds max size")
	ErrEmptyPayload       = errors.New("protocol: empty payload")
	ErrRevoked            = errors.New("protocol: node credentials revoked")
)
