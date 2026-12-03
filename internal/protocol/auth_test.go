package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDeriveAndDecodeAuthKeyParity(t *testing.T) {
	const rawSecret = "sec_256bit_high_entropy_test_secret_0123456789abcdef"

	keyFromSecret, err := DeriveAuthKey(rawSecret)
	if err != nil {
		t.Fatalf("DeriveAuthKey() unexpected error: %v", err)
	}

	// Simulate SQLite nodes.secret_hash stored by store.HashNodeSecret.
	sum := sha256.Sum256([]byte(rawSecret))
	storedHashHex := hex.EncodeToString(sum[:])

	keyFromHex, err := DecodeAuthKeyHex(storedHashHex)
	if err != nil {
		t.Fatalf("DecodeAuthKeyHex() unexpected error: %v", err)
	}
	if keyFromSecret != keyFromHex {
		t.Fatalf("derived key mismatch: secret=%x hex=%x", keyFromSecret, keyFromHex)
	}

	// Uppercase hex with whitespace should also decode to the exact same bytes.
	keyFromUpper, err := DecodeAuthKeyHex("  " + strings.ToUpper(storedHashHex) + "\n")
	if err != nil {
		t.Fatalf("DecodeAuthKeyHex(upper) unexpected error: %v", err)
	}
	if keyFromUpper != keyFromSecret {
		t.Fatalf("uppercase hex decoded differently")
	}

	if _, err := DeriveAuthKey(""); !errors.Is(err, ErrInvalidAuthKey) {
		t.Fatalf("DeriveAuthKey(empty) = %v, want ErrInvalidAuthKey", err)
	}
	for _, bad := range []string{"", "revoked", "abcd", strings.Repeat("z", 64), strings.Repeat("a", 63), strings.Repeat("a", 65)} {
		if _, err := DecodeAuthKeyHex(bad); !errors.Is(err, ErrInvalidAuthKey) {
			t.Fatalf("DecodeAuthKeyHex(%q) = %v, want ErrInvalidAuthKey", bad, err)
		}
	}
}

func TestGenerateAndValidateNonceHex(t *testing.T) {
	n1, err := GenerateNonceHex()
	if err != nil {
		t.Fatalf("GenerateNonceHex() #1 error: %v", err)
	}
	n2, err := GenerateNonceHex()
	if err != nil {
		t.Fatalf("GenerateNonceHex() #2 error: %v", err)
	}
	if len(n1) != AuthNonceHexLen || len(n2) != AuthNonceHexLen {
		t.Fatalf("nonce lengths = (%d, %d), want %d", len(n1), len(n2), AuthNonceHexLen)
	}
	if n1 == n2 {
		t.Fatalf("two generated 256-bit nonces collided: %s", n1)
	}
	if err := ValidateNonceHex(n1); err != nil {
		t.Fatalf("ValidateNonceHex(valid) error: %v", err)
	}

	for _, bad := range []string{"", "short", strings.Repeat("a", 62), strings.Repeat("a", 66), strings.Repeat("g", 64), strings.Repeat("a", 63) + "|"} {
		if err := ValidateNonceHex(bad); !errors.Is(err, ErrInvalidNonce) {
			t.Fatalf("ValidateNonceHex(%q) = %v, want ErrInvalidNonce", bad, err)
		}
	}
}

func TestValidateClockSkew(t *testing.T) {
	const nowMs int64 = 1764118297000
	const limit = 5 * time.Minute
	const limitMs = int64(5 * 60 * 1000)

	validTimes := []int64{nowMs, nowMs + limitMs, nowMs - limitMs, nowMs + 1000, nowMs - 1000}
	for _, ts := range validTimes {
		if err := ValidateClockSkew(nowMs, ts, limit); err != nil {
			t.Fatalf("ValidateClockSkew(%d, %d) unexpected error: %v", nowMs, ts, err)
		}
	}

	invalidTimes := []int64{0, -1, nowMs + limitMs + 1, nowMs - limitMs - 1, nowMs + 10*60*1000}
	for _, ts := range invalidTimes {
		if err := ValidateClockSkew(nowMs, ts, limit); !errors.Is(err, ErrClockSkew) {
			t.Fatalf("ValidateClockSkew(%d, %d) = %v, want ErrClockSkew", nowMs, ts, err)
		}
	}
}

func TestWSSProofsDomainSeparationAndTamperDetection(t *testing.T) {
	key, err := DeriveAuthKey("sec_wss_proof_test")
	if err != nil {
		t.Fatalf("DeriveAuthKey: %v", err)
	}
	wrongKey, _ := DeriveAuthKey("sec_wss_proof_wrong")

	clientNonce, _ := GenerateNonceHex()
	serverNonce, _ := GenerateNonceHex()
	const nodeID = "node_gw01"
	const serverTime int64 = 1764118297123

	srvProof := ComputeServerProof(key, nodeID, clientNonce, serverNonce, serverTime)
	cliProof := ComputeClientProof(key, nodeID, clientNonce, serverNonce, serverTime)

	if srvProof == cliProof {
		t.Fatal("domain separation failed: server_proof must never equal client_proof")
	}
	if !VerifyServerProof(key, nodeID, clientNonce, serverNonce, serverTime, srvProof) {
		t.Fatal("VerifyServerProof rejected valid proof")
	}
	if !VerifyClientProof(key, nodeID, clientNonce, serverNonce, serverTime, cliProof) {
		t.Fatal("VerifyClientProof rejected valid proof")
	}

	// Cross-domain reflection must fail.
	if VerifyServerProof(key, nodeID, clientNonce, serverNonce, serverTime, cliProof) {
		t.Fatal("VerifyServerProof accepted client_proof")
	}
	if VerifyClientProof(key, nodeID, clientNonce, serverNonce, serverTime, srvProof) {
		t.Fatal("VerifyClientProof accepted server_proof")
	}

	// Wrong key or single-field mutations must fail.
	otherNonce, _ := GenerateNonceHex()
	if VerifyServerProof(wrongKey, nodeID, clientNonce, serverNonce, serverTime, srvProof) {
		t.Fatal("VerifyServerProof accepted wrong key")
	}
	if VerifyServerProof(key, "node_other", clientNonce, serverNonce, serverTime, srvProof) {
		t.Fatal("VerifyServerProof accepted tampered node_id")
	}
	if VerifyServerProof(key, nodeID, otherNonce, serverNonce, serverTime, srvProof) {
		t.Fatal("VerifyServerProof accepted tampered client_nonce")
	}
	if VerifyServerProof(key, nodeID, clientNonce, otherNonce, serverTime, srvProof) {
		t.Fatal("VerifyServerProof accepted tampered server_nonce")
	}
	if VerifyServerProof(key, nodeID, clientNonce, serverNonce, serverTime+1, srvProof) {
		t.Fatal("VerifyServerProof accepted tampered server_time")
	}
	if VerifyServerProof(key, "node|evil", clientNonce, serverNonce, serverTime, ComputeServerProof(key, "node|evil", clientNonce, serverNonce, serverTime)) {
		t.Fatal("VerifyServerProof accepted node_id containing canonical delimiter '|'")
	}
	if VerifyClientProof(wrongKey, nodeID, clientNonce, serverNonce, serverTime, cliProof) {
		t.Fatal("VerifyClientProof accepted wrong key")
	}
	if VerifyClientProof(key, nodeID, clientNonce, serverNonce, serverTime+1, cliProof) {
		t.Fatal("VerifyClientProof accepted tampered server_time")
	}
}

func TestHTTPRequestAndResponseProofs(t *testing.T) {
	key, _ := DeriveAuthKey("sec_http_hmac_test")
	wrongKey, _ := DeriveAuthKey("sec_http_hmac_wrong")
	nonce, _ := GenerateNonceHex()
	otherNonce, _ := GenerateNonceHex()

	const (
		method = "POST"
		path   = "/api/v1/agent/report"
		nodeID = "node_lp01"
		tsStr  = "1764118297500"
	)
	reqBody := []byte(`{"msg_id":"m1","type":"HEARTBEAT","ts":1764118297500,"payload":{}}`)
	respBody := []byte(`{"msg_id":"m2","type":"HEARTBEAT_ACK","ts":1764118297501,"payload":{}}`)

	reqSig := ComputeHTTPRequestSignature(key, method, path, nodeID, tsStr, nonce, reqBody)
	if !VerifyHTTPRequestSignature(key, method, path, nodeID, tsStr, nonce, reqBody, reqSig) {
		t.Fatal("VerifyHTTPRequestSignature rejected valid signature")
	}
	if VerifyHTTPRequestSignature(wrongKey, method, path, nodeID, tsStr, nonce, reqBody, reqSig) {
		t.Fatal("VerifyHTTPRequestSignature accepted wrong key")
	}
	if VerifyHTTPRequestSignature(key, "GET", path, nodeID, tsStr, nonce, reqBody, reqSig) {
		t.Fatal("VerifyHTTPRequestSignature accepted tampered method")
	}
	if VerifyHTTPRequestSignature(key, method, "/api/v1/agent/poll", nodeID, tsStr, nonce, reqBody, reqSig) {
		t.Fatal("VerifyHTTPRequestSignature accepted tampered path")
	}
	if VerifyHTTPRequestSignature(key, method, path, "node_evil", tsStr, nonce, reqBody, reqSig) {
		t.Fatal("VerifyHTTPRequestSignature accepted tampered node_id")
	}
	if VerifyHTTPRequestSignature(key, method, path, nodeID, "1764118297501", nonce, reqBody, reqSig) {
		t.Fatal("VerifyHTTPRequestSignature accepted tampered timestamp")
	}
	if VerifyHTTPRequestSignature(key, method, path, nodeID, tsStr, otherNonce, reqBody, reqSig) {
		t.Fatal("VerifyHTTPRequestSignature accepted tampered nonce")
	}
	if VerifyHTTPRequestSignature(key, method, path, nodeID, tsStr, nonce, append(reqBody, ' '), reqSig) {
		t.Fatal("VerifyHTTPRequestSignature accepted tampered body")
	}

	respProof200 := ComputeHTTPResponseProof(key, method, path, nodeID, tsStr, nonce, 200, respBody)
	if respProof200 == reqSig {
		t.Fatal("domain separation failed: HTTP response proof must differ from request signature")
	}
	if !VerifyHTTPResponseProof(key, method, path, nodeID, tsStr, nonce, 200, respBody, respProof200) {
		t.Fatal("VerifyHTTPResponseProof rejected valid 200 proof")
	}
	if VerifyHTTPResponseProof(key, method, path, nodeID, tsStr, nonce, 204, respBody, respProof200) {
		t.Fatal("VerifyHTTPResponseProof accepted tampered status code")
	}
	if VerifyHTTPResponseProof(key, method, path, nodeID, tsStr, otherNonce, 200, respBody, respProof200) {
		t.Fatal("VerifyHTTPResponseProof accepted replayed proof on different request nonce")
	}
	if VerifyHTTPResponseProof(key, method, path, nodeID, tsStr, nonce, 200, []byte(`{}`), respProof200) {
		t.Fatal("VerifyHTTPResponseProof accepted tampered response body")
	}

	// Verify 204 No Content with empty body.
	respProof204 := ComputeHTTPResponseProof(key, "GET", "/api/v1/agent/poll", nodeID, tsStr, nonce, 204, nil)
	if !VerifyHTTPResponseProof(key, "GET", "/api/v1/agent/poll", nodeID, tsStr, nonce, 204, []byte{}, respProof204) {
		t.Fatal("VerifyHTTPResponseProof rejected valid 204 empty-body proof")
	}
}
