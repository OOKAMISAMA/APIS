package protocol

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestEnvelopeWireFormatAndNilPayload(t *testing.T) {
	t.Run("top-level keys and round-trip", func(t *testing.T) {
		in := ExecCancelPayload{TaskID: "task_01JDM8X9"}
		env, err := NewEnvelope("01JDM8X9K2P4V7Q8W9E0R1T2Y3", TypeExecCancel, 1764118297123, in)
		if err != nil {
			t.Fatalf("NewEnvelope() unexpected error: %v", err)
		}

		wire, err := MarshalEnvelope(env)
		if err != nil {
			t.Fatalf("MarshalEnvelope() unexpected error: %v", err)
		}

		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(wire, &rawMap); err != nil {
			t.Fatalf("json.Unmarshal(wire) error: %v", err)
		}
		for _, key := range []string{"msg_id", "type", "ts", "payload"} {
			if _, ok := rawMap[key]; !ok {
				t.Fatalf("missing top-level envelope key %q in %s", key, string(wire))
			}
		}
		if len(rawMap) != 4 {
			t.Fatalf("unexpected number of envelope keys: got %d, want 4 (%s)", len(rawMap), string(wire))
		}

		decodedEnv, err := UnmarshalEnvelope(wire)
		if err != nil {
			t.Fatalf("UnmarshalEnvelope() unexpected error: %v", err)
		}
		if decodedEnv.MsgID != env.MsgID || decodedEnv.Type != env.Type || decodedEnv.TS != env.TS {
			t.Fatalf("envelope header mismatch: got %+v, want %+v", decodedEnv, env)
		}

		var out ExecCancelPayload
		if err := decodedEnv.DecodePayload(&out); err != nil {
			t.Fatalf("DecodePayload() unexpected error: %v", err)
		}
		if out != in {
			t.Fatalf("payload mismatch: got %+v, want %+v", out, in)
		}
	})

	t.Run("nil payload produces empty JSON object", func(t *testing.T) {
		env, err := NewEnvelope("msg_nil", TypeHeartbeatAck, 1764118297999, nil)
		if err != nil {
			t.Fatalf("NewEnvelope() unexpected error: %v", err)
		}
		if string(env.Payload) != "{}" {
			t.Fatalf("expected payload {}, got %s", string(env.Payload))
		}

		wire, err := MarshalEnvelope(env)
		if err != nil {
			t.Fatalf("MarshalEnvelope() unexpected error: %v", err)
		}
		decoded, err := UnmarshalEnvelope(wire)
		if err != nil {
			t.Fatalf("UnmarshalEnvelope() unexpected error: %v", err)
		}

		var ack HeartbeatAckPayload
		if err := decoded.DecodePayload(&ack); err != nil {
			t.Fatalf("DecodePayload() unexpected error: %v", err)
		}
		if ack.ServerTime != 0 {
			t.Fatalf("expected zero ServerTime, got %d", ack.ServerTime)
		}
	})
}

func TestMessagePayloadsRoundTripAndWireKeys(t *testing.T) {
	t.Run("AUTH_HELLO direct omits optional relay fields", func(t *testing.T) {
		in := AuthHelloPayload{
			NodeID:      "node_app01",
			ClientNonce: strings.Repeat("a", AuthNonceHexLen),
			AgentMeta: AgentMeta{
				AgentVersion: "0.1.0",
				OSInfo:       "Debian 12",
				Arch:         "amd64",
				InternalIP:   "10.0.0.10",
				ConnectMode:  ConnectModeDirect,
			},
			ProtocolVer: AuthProtocolV2,
		}
		payloadMap := roundTripAndInspectPayload(t, "msg_auth_hello_direct", TypeAuthHello, 1764118297001, in, &AuthHelloPayload{})
		assertHasKeys(t, payloadMap, "node_id", "client_nonce", "agent_meta", "protocol_ver")
		assertMissingKeys(t, payloadMap, "node_secret", "capabilities")

		var metaMap map[string]json.RawMessage
		if err := json.Unmarshal(payloadMap["agent_meta"], &metaMap); err != nil {
			t.Fatalf("unmarshal agent_meta: %v", err)
		}
		assertHasKeys(t, metaMap, "agent_version", "os_info", "arch", "internal_ip", "connect_mode")
		assertMissingKeys(t, metaMap, "via_relay_node_id", "relay_listen_addr")
	})

	t.Run("AUTH_HELLO relay includes optional relay fields", func(t *testing.T) {
		in := AuthHelloPayload{
			NodeID:      "node_db01",
			ClientNonce: strings.Repeat("b", AuthNonceHexLen),
			AgentMeta: AgentMeta{
				AgentVersion:    "0.1.0",
				OSInfo:          "Ubuntu 24.04",
				Arch:            "arm64",
				InternalIP:      "10.0.1.20",
				ConnectMode:     ConnectModeRelay,
				ViaRelayNodeID:  "node_gw01",
				RelayListenAddr: "10.0.0.5:9443",
			},
		}
		payloadMap := roundTripAndInspectPayload(t, "msg_auth_hello_relay", TypeAuthHello, 1764118297002, in, &AuthHelloPayload{})
		var metaMap map[string]json.RawMessage
		if err := json.Unmarshal(payloadMap["agent_meta"], &metaMap); err != nil {
			t.Fatalf("unmarshal agent_meta: %v", err)
		}
		assertHasKeys(t, metaMap, "via_relay_node_id", "relay_listen_addr")
	})

	t.Run("AUTH_CHALLENGE round-trip", func(t *testing.T) {
		in := AuthChallengePayload{
			ServerNonce: strings.Repeat("c", AuthNonceHexLen),
			ServerTime:  1764118297050,
			ServerProof: strings.Repeat("d", 64),
		}
		payloadMap := roundTripAndInspectPayload(t, "msg_auth_challenge", TypeAuthChallenge, 1764118297050, in, &AuthChallengePayload{})
		assertHasKeys(t, payloadMap, "server_nonce", "server_time", "server_proof")
	})

	t.Run("AUTH_REQ WSS carries only node_id and client_proof without node_secret", func(t *testing.T) {
		in := AuthReqPayload{
			NodeID:      "node_app01",
			ClientProof: strings.Repeat("e", 64),
		}
		payloadMap := roundTripAndInspectPayload(t, "msg_auth_req_wss", TypeAuthReq, 1764118297060, in, &AuthReqPayload{})
		assertHasKeys(t, payloadMap, "node_id", "client_proof")
		assertMissingKeys(t, payloadMap, "node_secret", "agent_meta")
	})

	t.Run("AUTH_REQ LongPoll carries node_id and agent_meta without node_secret", func(t *testing.T) {
		in := AuthReqPayload{
			NodeID: "node_lp01",
			AgentMeta: &AgentMeta{
				AgentVersion: "1.0.0",
				OSInfo:       "Debian 12",
				Arch:         "amd64",
				InternalIP:   "10.0.0.15",
				ConnectMode:  ConnectModeDirect,
			},
		}
		payloadMap := roundTripAndInspectPayload(t, "msg_auth_req_lp", TypeAuthReq, 1764118297070, in, &AuthReqPayload{})
		assertHasKeys(t, payloadMap, "node_id", "agent_meta")
		assertMissingKeys(t, payloadMap, "node_secret", "client_proof")
	})

	t.Run("AUTH_ACK success and revoked", func(t *testing.T) {
		okAck := AuthAckPayload{
			OK:                   true,
			HeartbeatIntervalSec: DefaultHeartbeatIntervalSec,
			ServerTime:           1764118297100,
		}
		payloadMap := roundTripAndInspectPayload(t, "msg_auth_ack_ok", TypeAuthAck, 1764118297100, okAck, &AuthAckPayload{})
		assertHasKeys(t, payloadMap, "ok", "heartbeat_interval_sec", "server_time")
		assertMissingKeys(t, payloadMap, "error_code", "error")
		if okAck.IsRevoked() {
			t.Fatalf("expected okAck.IsRevoked() == false")
		}

		revokedByCode := AuthAckPayload{
			OK:         false,
			ErrorCode:  ErrCodeRevoked,
			Error:      "credentials revoked",
			ServerTime: 1764118297200,
		}
		revokedMap := roundTripAndInspectPayload(t, "msg_auth_ack_revoked", TypeAuthAck, 1764118297200, revokedByCode, &AuthAckPayload{})
		assertHasKeys(t, revokedMap, "ok", "error_code", "error", "server_time")
		if !revokedByCode.IsRevoked() {
			t.Fatalf("expected revokedByCode.IsRevoked() == true")
		}

		revokedByErrStr := AuthAckPayload{OK: false, Error: string(ErrCodeRevoked), ServerTime: 1764118297300}
		if !revokedByErrStr.IsRevoked() {
			t.Fatalf("expected revokedByErrStr.IsRevoked() == true")
		}
	})

	t.Run("HEARTBEAT with tasks and empty slice", func(t *testing.T) {
		hb := HeartbeatPayload{
			CPUPct:       12.5,
			MemPct:       48.2,
			DiskPct:      31.0,
			Load1m:       0.42,
			UptimeSec:    86400,
			RunningTasks: []string{"task_1", "task_2"},
		}
		payloadMap := roundTripAndInspectPayload(t, "msg_hb", TypeHeartbeat, 1764118297400, hb, &HeartbeatPayload{})
		assertHasKeys(t, payloadMap, "cpu_pct", "mem_pct", "disk_pct", "load_1m", "uptime_sec", "running_tasks")

		emptyHB := HeartbeatPayload{
			CPUPct:       0,
			MemPct:       10.1,
			DiskPct:      20.2,
			Load1m:       0.01,
			UptimeSec:    120,
			RunningTasks: []string{},
		}
		emptyMap := roundTripAndInspectPayload(t, "msg_hb_empty", TypeHeartbeat, 1764118297500, emptyHB, &HeartbeatPayload{})
		if string(emptyMap["running_tasks"]) != "[]" {
			t.Fatalf("expected empty running_tasks serialized as [], got %s", string(emptyMap["running_tasks"]))
		}
	})

	t.Run("HEARTBEAT_ACK empty and with server_time", func(t *testing.T) {
		emptyAck := HeartbeatAckPayload{}
		emptyMap := roundTripAndInspectPayload(t, "msg_hb_ack_0", TypeHeartbeatAck, 1764118297600, emptyAck, &HeartbeatAckPayload{})
		assertMissingKeys(t, emptyMap, "server_time")

		timedAck := HeartbeatAckPayload{ServerTime: 1764118297650}
		timedMap := roundTripAndInspectPayload(t, "msg_hb_ack_1", TypeHeartbeatAck, 1764118297650, timedAck, &HeartbeatAckPayload{})
		assertHasKeys(t, timedMap, "server_time")
	})

	t.Run("EXEC_REQ with and without env", func(t *testing.T) {
		reqNoEnv := ExecReqPayload{
			TaskID:         "task_abc",
			Command:        "df -h",
			TimeoutSec:     60,
			MaxOutputBytes: DefaultMaxOutputBytes,
		}
		noEnvMap := roundTripAndInspectPayload(t, "msg_exec_req_1", TypeExecReq, 1764118297700, reqNoEnv, &ExecReqPayload{})
		assertHasKeys(t, noEnvMap, "task_id", "command", "timeout_sec", "max_output_bytes")
		assertMissingKeys(t, noEnvMap, "env")

		reqWithEnv := ExecReqPayload{
			TaskID:         "task_def",
			Command:        "systemctl status nginx",
			TimeoutSec:     30,
			MaxOutputBytes: 65536,
			Env:            map[string]string{"LANG": "C.UTF-8", "PAGER": "cat"},
		}
		withEnvMap := roundTripAndInspectPayload(t, "msg_exec_req_2", TypeExecReq, 1764118297750, reqWithEnv, &ExecReqPayload{})
		assertHasKeys(t, withEnvMap, "env")
	})

	t.Run("EXEC_STREAM stdout and stderr with UTF-8", func(t *testing.T) {
		for _, stream := range []StreamType{StreamStdout, StreamStderr} {
			in := ExecStreamPayload{
				TaskID: "task_stream",
				Seq:    42,
				Stream: stream,
				Chunk:  "日志输出: nginx ok ✅\n",
			}
			payloadMap := roundTripAndInspectPayload(t, "msg_stream_"+string(stream), TypeExecStream, 1764118297800, in, &ExecStreamPayload{})
			assertHasKeys(t, payloadMap, "task_id", "seq", "stream", "chunk")
		}
	})

	t.Run("EXEC_DONE explicit zero fields and error terminal states", func(t *testing.T) {
		completed := ExecDonePayload{
			TaskID:     "task_done_ok",
			ExitCode:   0,
			Status:     ExecStatusCompleted,
			Truncated:  false,
			DurationMS: 0,
		}
		completedMap := roundTripAndInspectPayload(t, "msg_done_ok", TypeExecDone, 1764118297900, completed, &ExecDonePayload{})
		assertHasKeys(t, completedMap, "task_id", "exit_code", "status", "truncated", "duration_ms")
		assertMissingKeys(t, completedMap, "error_msg")

		for _, status := range []ExecStatus{ExecStatusTimeout, ExecStatusCanceled, ExecStatusError} {
			failed := ExecDonePayload{
				TaskID:     "task_done_" + string(status),
				ExitCode:   -1,
				Status:     status,
				Truncated:  true,
				DurationMS: 60012,
				ErrorMsg:   "terminated: " + string(status),
			}
			failedMap := roundTripAndInspectPayload(t, "msg_done_"+string(status), TypeExecDone, 1764118297950, failed, &ExecDonePayload{})
			assertHasKeys(t, failedMap, "task_id", "exit_code", "status", "truncated", "duration_ms", "error_msg")
		}
	})

	t.Run("EXEC_CANCEL", func(t *testing.T) {
		in := ExecCancelPayload{TaskID: "task_cancel_1"}
		payloadMap := roundTripAndInspectPayload(t, "msg_cancel", TypeExecCancel, 1764118297990, in, &ExecCancelPayload{})
		assertHasKeys(t, payloadMap, "task_id")
	})
}

func TestExecReqEffectiveLimits(t *testing.T) {
	timeoutTests := []struct {
		name string
		in   int
		want int
	}{
		{name: "zero uses default", in: 0, want: DefaultExecTimeoutSec},
		{name: "negative uses default", in: -10, want: DefaultExecTimeoutSec},
		{name: "within bounds kept", in: 120, want: 120},
		{name: "at max kept", in: MaxExecTimeoutSec, want: MaxExecTimeoutSec},
		{name: "above max clamped", in: 999, want: MaxExecTimeoutSec},
	}
	for _, tc := range timeoutTests {
		t.Run("timeout/"+tc.name, func(t *testing.T) {
			req := ExecReqPayload{TimeoutSec: tc.in}
			if got := req.EffectiveTimeoutSec(); got != tc.want {
				t.Fatalf("EffectiveTimeoutSec() = %d, want %d", got, tc.want)
			}
		})
	}

	outputTests := []struct {
		name string
		in   int
		want int
	}{
		{name: "zero uses default", in: 0, want: DefaultMaxOutputBytes},
		{name: "negative uses default", in: -1, want: DefaultMaxOutputBytes},
		{name: "within bounds kept", in: 4096, want: 4096},
		{name: "at cap kept", in: DefaultMaxOutputBytes, want: DefaultMaxOutputBytes},
		{name: "above cap clamped", in: DefaultMaxOutputBytes + 1, want: DefaultMaxOutputBytes},
	}
	for _, tc := range outputTests {
		t.Run("max_output_bytes/"+tc.name, func(t *testing.T) {
			req := ExecReqPayload{MaxOutputBytes: tc.in}
			if got := req.EffectiveMaxOutputBytes(); got != tc.want {
				t.Fatalf("EffectiveMaxOutputBytes() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestEnumValidation(t *testing.T) {
	validMessageTypes := []MessageType{
		TypeAuthHello, TypeAuthChallenge, TypeAuthReq, TypeAuthAck,
		TypeHeartbeat, TypeHeartbeatAck,
		TypeExecReq, TypeExecStream, TypeExecDone, TypeExecCancel,
	}
	for _, mt := range validMessageTypes {
		if !mt.Valid() {
			t.Errorf("expected MessageType %q to be valid", mt)
		}
	}
	for _, invalid := range []MessageType{"", "PING", "auth_req", "UNKNOWN"} {
		if invalid.Valid() {
			t.Errorf("expected MessageType %q to be invalid", invalid)
		}
	}

	for _, cm := range []ConnectMode{ConnectModeDirect, ConnectModeProxy, ConnectModeRelay} {
		if !cm.Valid() {
			t.Errorf("expected ConnectMode %q to be valid", cm)
		}
	}
	for _, invalid := range []ConnectMode{"", "vpn", "DIRECT"} {
		if invalid.Valid() {
			t.Errorf("expected ConnectMode %q to be invalid", invalid)
		}
	}

	for _, st := range []StreamType{StreamStdout, StreamStderr} {
		if !st.Valid() {
			t.Errorf("expected StreamType %q to be valid", st)
		}
	}
	for _, invalid := range []StreamType{"", "stdin", "STDOUT"} {
		if invalid.Valid() {
			t.Errorf("expected StreamType %q to be invalid", invalid)
		}
	}

	for _, es := range []ExecStatus{ExecStatusCompleted, ExecStatusTimeout, ExecStatusCanceled, ExecStatusError} {
		if !es.Valid() {
			t.Errorf("expected ExecStatus %q to be valid", es)
		}
	}
	for _, invalid := range []ExecStatus{"", "running", "CONNECTION_LOST"} {
		if invalid.Valid() {
			t.Errorf("expected ExecStatus %q to be invalid", invalid)
		}
	}
}

func TestProtocolErrorsAndFrameLimits(t *testing.T) {
	t.Run("invalid message type errors", func(t *testing.T) {
		if _, err := NewEnvelope("m1", MessageType("NOPE"), 1, nil); !errors.Is(err, ErrInvalidMessageType) {
			t.Fatalf("NewEnvelope() err = %v, want ErrInvalidMessageType", err)
		}

		badEnv := &Envelope{MsgID: "m2", Type: MessageType("NOPE"), TS: 1, Payload: json.RawMessage("{}")}
		if _, err := MarshalEnvelope(badEnv); !errors.Is(err, ErrInvalidMessageType) {
			t.Fatalf("MarshalEnvelope() err = %v, want ErrInvalidMessageType", err)
		}

		if _, err := UnmarshalEnvelope([]byte(`{"msg_id":"m3","type":"NOPE","ts":1,"payload":{}}`)); !errors.Is(err, ErrInvalidMessageType) {
			t.Fatalf("UnmarshalEnvelope() err = %v, want ErrInvalidMessageType", err)
		}
	})

	t.Run("frame size exceeds MaxFrameBytes", func(t *testing.T) {
		oversizedChunk := strings.Repeat("a", MaxFrameBytes)
		env, err := NewEnvelope("m_big", TypeExecStream, 1, ExecStreamPayload{
			TaskID: "t1",
			Seq:    1,
			Stream: StreamStdout,
			Chunk:  oversizedChunk,
		})
		if err != nil {
			t.Fatalf("NewEnvelope() unexpected error: %v", err)
		}
		if _, err := MarshalEnvelope(env); !errors.Is(err, ErrFrameTooLarge) {
			t.Fatalf("MarshalEnvelope() err = %v, want ErrFrameTooLarge", err)
		}

		oversizedFrame := make([]byte, MaxFrameBytes+1)
		if _, err := UnmarshalEnvelope(oversizedFrame); !errors.Is(err, ErrFrameTooLarge) {
			t.Fatalf("UnmarshalEnvelope() err = %v, want ErrFrameTooLarge", err)
		}
	})

	t.Run("empty and malformed inputs", func(t *testing.T) {
		if _, err := UnmarshalEnvelope(nil); !errors.Is(err, ErrEmptyPayload) {
			t.Fatalf("UnmarshalEnvelope(nil) err = %v, want ErrEmptyPayload", err)
		}
		if _, err := UnmarshalEnvelope([]byte{}); !errors.Is(err, ErrEmptyPayload) {
			t.Fatalf("UnmarshalEnvelope(empty) err = %v, want ErrEmptyPayload", err)
		}
		if _, err := UnmarshalEnvelope([]byte("{not-json")); err == nil {
			t.Fatalf("expected error for malformed JSON")
		}
	})

	t.Run("nil envelope, nil target, and empty payload", func(t *testing.T) {
		if _, err := MarshalEnvelope(nil); !errors.Is(err, ErrNilEnvelope) {
			t.Fatalf("MarshalEnvelope(nil) err = %v, want ErrNilEnvelope", err)
		}

		var nilEnv *Envelope
		var dst ExecCancelPayload
		if err := nilEnv.DecodePayload(&dst); !errors.Is(err, ErrNilEnvelope) {
			t.Fatalf("nilEnv.DecodePayload() err = %v, want ErrNilEnvelope", err)
		}

		validEnv := &Envelope{MsgID: "m_ok", Type: TypeExecCancel, TS: 1, Payload: json.RawMessage(`{"task_id":"t1"}`)}
		if err := validEnv.DecodePayload(nil); !errors.Is(err, ErrNilTarget) {
			t.Fatalf("DecodePayload(nil) err = %v, want ErrNilTarget", err)
		}

		emptyPayloadEnv := &Envelope{MsgID: "m_empty", Type: TypeExecCancel, TS: 1}
		if err := emptyPayloadEnv.DecodePayload(&dst); !errors.Is(err, ErrEmptyPayload) {
			t.Fatalf("emptyPayloadEnv.DecodePayload() err = %v, want ErrEmptyPayload", err)
		}
	})
}

func roundTripAndInspectPayload[T any](t *testing.T, msgID string, msgType MessageType, ts int64, in T, out *T) map[string]json.RawMessage {
	t.Helper()

	env, err := NewEnvelope(msgID, msgType, ts, in)
	if err != nil {
		t.Fatalf("NewEnvelope(%s) error: %v", msgType, err)
	}
	wire, err := MarshalEnvelope(env)
	if err != nil {
		t.Fatalf("MarshalEnvelope(%s) error: %v", msgType, err)
	}
	decoded, err := UnmarshalEnvelope(wire)
	if err != nil {
		t.Fatalf("UnmarshalEnvelope(%s) error: %v", msgType, err)
	}
	if err := decoded.DecodePayload(out); err != nil {
		t.Fatalf("DecodePayload(%s) error: %v", msgType, err)
	}
	if !reflect.DeepEqual(in, *out) {
		t.Fatalf("%s round-trip mismatch:\n got: %#v\nwant: %#v", msgType, *out, in)
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(decoded.Payload, &rawMap); err != nil {
		t.Fatalf("unmarshal payload map for %s error: %v", msgType, err)
	}
	return rawMap
}

func assertHasKeys(t *testing.T, m map[string]json.RawMessage, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			t.Errorf("expected JSON key %q to be present in %v", k, keysOf(m))
		}
	}
}

func assertMissingKeys(t *testing.T, m map[string]json.RawMessage, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, ok := m[k]; ok {
			t.Errorf("expected JSON key %q to be omitted, but it was present", k)
		}
	}
}

func keysOf(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
