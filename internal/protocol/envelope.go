package protocol

import (
	"encoding/json"
	"fmt"
)

// Envelope is the unified JSON message wrapper exchanged over WSS and HTTPS
// long-polling between the central server and managed node agents.
type Envelope struct {
	MsgID   string          `json:"msg_id"`
	Type    MessageType     `json:"type"`
	TS      int64           `json:"ts"`
	Payload json.RawMessage `json:"payload"`
}

// NewEnvelope constructs an Envelope by validating msgType and marshaling payload
// into compact JSON. Passing a nil payload encodes an empty JSON object ({}).
func NewEnvelope(msgID string, msgType MessageType, ts int64, payload any) (*Envelope, error) {
	if !msgType.Valid() {
		return nil, fmt.Errorf("new envelope %q: %w", msgType, ErrInvalidMessageType)
	}

	var raw json.RawMessage
	if payload == nil {
		raw = json.RawMessage("{}")
	} else {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal %s payload: %w", msgType, err)
		}
		raw = encoded
	}

	return &Envelope{
		MsgID:   msgID,
		Type:    msgType,
		TS:      ts,
		Payload: raw,
	}, nil
}

// DecodePayload unmarshals the envelope's JSON payload into dst.
func (e *Envelope) DecodePayload(dst any) error {
	if e == nil {
		return ErrNilEnvelope
	}
	if dst == nil {
		return ErrNilTarget
	}
	if len(e.Payload) == 0 {
		return fmt.Errorf("decode %s payload: %w", e.Type, ErrEmptyPayload)
	}
	if err := json.Unmarshal(e.Payload, dst); err != nil {
		return fmt.Errorf("decode %s payload: %w", e.Type, err)
	}
	return nil
}

// MarshalEnvelope validates env and encodes it as compact JSON within MaxFrameBytes.
func MarshalEnvelope(env *Envelope) ([]byte, error) {
	if env == nil {
		return nil, ErrNilEnvelope
	}
	if !env.Type.Valid() {
		return nil, fmt.Errorf("marshal envelope %q: %w", env.Type, ErrInvalidMessageType)
	}

	data, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("marshal %s envelope: %w", env.Type, err)
	}
	if len(data) > MaxFrameBytes {
		return nil, fmt.Errorf("marshal envelope (%d bytes): %w", len(data), ErrFrameTooLarge)
	}
	return data, nil
}

// UnmarshalEnvelope validates frame size, parses JSON into an Envelope, and
// verifies that its message type is recognized.
func UnmarshalEnvelope(data []byte) (*Envelope, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("unmarshal envelope: %w", ErrEmptyPayload)
	}
	if len(data) > MaxFrameBytes {
		return nil, fmt.Errorf("unmarshal envelope (%d bytes): %w", len(data), ErrFrameTooLarge)
	}

	var env Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("unmarshal envelope: %w", err)
	}
	if !env.Type.Valid() {
		return nil, fmt.Errorf("unmarshal envelope %q: %w", env.Type, ErrInvalidMessageType)
	}
	return &env, nil
}
