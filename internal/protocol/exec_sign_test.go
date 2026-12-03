package protocol

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func generateTestEd25519Key(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	return pub, priv
}

func TestParseServerPublicKeys(t *testing.T) {
	pub1, _ := generateTestEd25519Key(t)
	pub2, _ := generateTestEd25519Key(t)
	pub3, _ := generateTestEd25519Key(t)

	b64_1, err := EncodeServerPublicKey(pub1)
	if err != nil {
		t.Fatalf("EncodeServerPublicKey: %v", err)
	}
	rawB64_1 := base64.RawStdEncoding.EncodeToString(pub1)
	hex_2 := hex.EncodeToString(pub2)
	b64_3, _ := EncodeServerPublicKey(pub3)

	// Single key formats: std base64, raw base64, hex, ed25519: prefix, ed25519/ prefix
	for _, raw := range []string{
		b64_1,
		rawB64_1,
		"ed25519:" + b64_1,
		"ED25519/" + rawB64_1,
		hex.EncodeToString(pub1),
	} {
		got, err := ParseServerPublicKey(raw)
		if err != nil {
			t.Fatalf("ParseServerPublicKey(%q): %v", raw, err)
		}
		if !got.Equal(pub1) {
			t.Fatalf("ParseServerPublicKey(%q) mismatch", raw)
		}
	}

	// Dual keys (base64 + hex)
	keys, err := ParseServerPublicKeys([]string{b64_1, hex_2})
	if err != nil {
		t.Fatalf("ParseServerPublicKeys(2): %v", err)
	}
	if len(keys) != 2 || !keys[0].Equal(pub1) || !keys[1].Equal(pub2) {
		t.Fatalf("unexpected parsed keys: len=%d", len(keys))
	}

	// Duplicate keys deduplicated to 1
	dedup, err := ParseServerPublicKeys([]string{b64_1, "ed25519:" + hex.EncodeToString(pub1)})
	if err != nil {
		t.Fatalf("ParseServerPublicKeys(dup): %v", err)
	}
	if len(dedup) != 1 || !dedup[0].Equal(pub1) {
		t.Fatalf("expected deduplicated 1 key, got %d", len(dedup))
	}

	// 0 keys rejected
	if _, err := ParseServerPublicKeys(nil); !errors.Is(err, ErrInvalidPublicKey) {
		t.Fatalf("expected ErrInvalidPublicKey for empty list, got %v", err)
	}

	// 3 keys rejected (> MaxServerPublicKeys)
	if _, err := ParseServerPublicKeys([]string{b64_1, hex_2, b64_3}); !errors.Is(err, ErrTooManyPublicKeys) {
		t.Fatalf("expected ErrTooManyPublicKeys for 3 keys, got %v", err)
	}

	// Wrong length / invalid encoding rejected
	for _, bad := range []string{"", "   ", "ed25519:", "not-valid-base64!!!", base64.StdEncoding.EncodeToString([]byte("too-short"))} {
		if _, err := ParseServerPublicKey(bad); !errors.Is(err, ErrInvalidPublicKey) {
			t.Fatalf("expected ErrInvalidPublicKey for %q, got %v", bad, err)
		}
	}
}

func TestCanonicalJSONEnv(t *testing.T) {
	nilJSON, err := CanonicalJSONEnv(nil)
	if err != nil || nilJSON != "{}" {
		t.Fatalf("CanonicalJSONEnv(nil) = %q, %v; want {}", nilJSON, err)
	}
	emptyJSON, err := CanonicalJSONEnv(map[string]string{})
	if err != nil || emptyJSON != "{}" {
		t.Fatalf("CanonicalJSONEnv(empty) = %q, %v; want {}", emptyJSON, err)
	}

	env := map[string]string{
		"Z_KEY":  "val|pipe&<>",
		"A_KEY":  "first",
		"M_KEY":  "mid\"quote",
		"B_UTF8": "中文",
	}
	got, err := CanonicalJSONEnv(env)
	if err != nil {
		t.Fatalf("CanonicalJSONEnv: %v", err)
	}
	want := `{"A_KEY":"first","B_UTF8":"中文","M_KEY":"mid\"quote","Z_KEY":"val|pipe&<>"}`
	if got != want {
		t.Fatalf("CanonicalJSONEnv =\n  %s\nwant:\n  %s", got, want)
	}
}

func TestBuildExecReqSigningInput_ExactReportFormat(t *testing.T) {
	nonce := strings.Repeat("ab", 32)
	req := ExecReqPayload{
		TaskID:         "task_01",
		Command:        "df -h | grep /",
		TimeoutSec:     60,
		MaxOutputBytes: 1048576,
		Env:            map[string]string{"B": "2", "A": "1"},
		IssuedAt:       1764118297123,
		Nonce:          strings.ToUpper(nonce),
	}
	got, err := BuildExecReqSigningInput("node_01", req)
	if err != nil {
		t.Fatalf("BuildExecReqSigningInput: %v", err)
	}
	cmdSum := sha256.Sum256([]byte(req.Command))
	want := "apis-exec-v1|node_01|task_01|1764118297123|" + nonce + "|60|1048576|" + hex.EncodeToString(cmdSum[:]) + `|{"A":"1","B":"2"}`
	if string(got) != want {
		t.Fatalf("signing input =\n  %s\nwant:\n  %s", string(got), want)
	}
}

func TestExecReqSignVerify_TamperAndRotation(t *testing.T) {
	pub1, priv1 := generateTestEd25519Key(t)
	pub2, priv2 := generateTestEd25519Key(t)
	_, priv3 := generateTestEd25519Key(t)

	nonce, err := GenerateNonceHex()
	if err != nil {
		t.Fatalf("GenerateNonceHex: %v", err)
	}
	req := ExecReqPayload{
		TaskID:         "task_sign_1",
		Command:        "uname -a",
		TimeoutSec:     30,
		MaxOutputBytes: 65536,
		Env:            map[string]string{"APP_ENV": "prod", "DEBUG": "0"},
		IssuedAt:       1764118297000,
		Nonce:          nonce,
	}
	sig, err := SignExecReq(priv1, "node_a", req)
	if err != nil {
		t.Fatalf("SignExecReq: %v", err)
	}
	req.ServerSig = sig

	// Valid against single key and dual rotation list [pub1, pub2]
	if err := VerifyExecReq([]ed25519.PublicKey{pub1}, "node_a", req); err != nil {
		t.Fatalf("VerifyExecReq(pub1): %v", err)
	}
	if err := VerifyExecReq([]ed25519.PublicKey{pub2, pub1}, "node_a", req); err != nil {
		t.Fatalf("VerifyExecReq([pub2, pub1]): %v", err)
	}

	// Signed by pub2 passes dual list
	sig2, err := SignExecReq(priv2, "node_a", req)
	if err != nil {
		t.Fatalf("SignExecReq(priv2): %v", err)
	}
	req2 := req
	req2.ServerSig = sig2
	if err := VerifyExecReq([]ed25519.PublicKey{pub1, pub2}, "node_a", req2); err != nil {
		t.Fatalf("VerifyExecReq(priv2 against [pub1, pub2]): %v", err)
	}

	// Signed by unpinned priv3 fails
	sig3, err := SignExecReq(priv3, "node_a", req)
	if err != nil {
		t.Fatalf("SignExecReq(priv3): %v", err)
	}
	req3 := req
	req3.ServerSig = sig3
	if err := VerifyExecReq([]ed25519.PublicKey{pub1, pub2}, "node_a", req3); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for unpinned key, got %v", err)
	}

	// Cross-node replay fails
	if err := VerifyExecReq([]ed25519.PublicKey{pub1}, "node_b", req); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for different node_id, got %v", err)
	}

	// Tampering any single field fails
	tamperCases := []struct {
		name   string
		mutate func(r *ExecReqPayload)
	}{
		{"command", func(r *ExecReqPayload) { r.Command = "id" }},
		{"env_value", func(r *ExecReqPayload) { r.Env = map[string]string{"APP_ENV": "staging", "DEBUG": "0"} }},
		{"env_added", func(r *ExecReqPayload) { r.Env = map[string]string{"APP_ENV": "prod", "DEBUG": "0", "LD_PRELOAD": "/tmp/x.so"} }},
		{"env_removed", func(r *ExecReqPayload) { r.Env = map[string]string{"APP_ENV": "prod"} }},
		{"env_nil", func(r *ExecReqPayload) { r.Env = nil }},
		{"timeout_sec", func(r *ExecReqPayload) { r.TimeoutSec = 31 }},
		{"max_output_bytes", func(r *ExecReqPayload) { r.MaxOutputBytes = 65537 }},
		{"task_id", func(r *ExecReqPayload) { r.TaskID = "task_sign_2" }},
		{"issued_at", func(r *ExecReqPayload) { r.IssuedAt++ }},
		{"nonce", func(r *ExecReqPayload) { r.Nonce = strings.Repeat("cd", 32) }},
		{"empty_sig", func(r *ExecReqPayload) { r.ServerSig = "" }},
	}
	for _, tc := range tamperCases {
		t.Run("tamper_"+tc.name, func(t *testing.T) {
			cp := req
			tc.mutate(&cp)
			if err := VerifyExecReq([]ed25519.PublicKey{pub1}, "node_a", cp); !errors.Is(err, ErrInvalidSignature) {
				t.Fatalf("expected ErrInvalidSignature after tampering %s, got %v", tc.name, err)
			}
		})
	}

	// Empty env (map{}) signed verifies identically when unmarshaled as nil
	reqEmptyEnv := ExecReqPayload{
		TaskID:         "task_empty_env",
		Command:        "uptime",
		TimeoutSec:     60,
		MaxOutputBytes: 1048576,
		Env:            map[string]string{},
		IssuedAt:       1764118297000,
		Nonce:          nonce,
	}
	emptySig, err := SignExecReq(priv1, "node_a", reqEmptyEnv)
	if err != nil {
		t.Fatalf("SignExecReq(empty env): %v", err)
	}
	reqNilEnv := reqEmptyEnv
	reqNilEnv.Env = nil
	reqNilEnv.ServerSig = emptySig
	if err := VerifyExecReq([]ed25519.PublicKey{pub1}, "node_a", reqNilEnv); err != nil {
		t.Fatalf("nil env should match empty map env canonical json: %v", err)
	}
}

func TestExecCancelAndRevocationSignVerify(t *testing.T) {
	pub, priv := generateTestEd25519Key(t)
	_, roguePriv := generateTestEd25519Key(t)
	nonce, _ := GenerateNonceHex()

	// EXEC_CANCEL
	cancel := ExecCancelPayload{
		TaskID:   "task_cancel_1",
		IssuedAt: 1764118297500,
		Nonce:    nonce,
	}
	sig, err := SignExecCancel(priv, "node_a", cancel)
	if err != nil {
		t.Fatalf("SignExecCancel: %v", err)
	}
	cancel.ServerSig = sig
	if err := VerifyExecCancel([]ed25519.PublicKey{pub}, "node_a", cancel); err != nil {
		t.Fatalf("VerifyExecCancel: %v", err)
	}
	if err := VerifyExecCancel([]ed25519.PublicKey{pub}, "node_b", cancel); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for wrong node_id on cancel, got %v", err)
	}
	badCancel := cancel
	badCancel.TaskID = "task_cancel_2"
	if err := VerifyExecCancel([]ed25519.PublicKey{pub}, "node_a", badCancel); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for tampered cancel task_id, got %v", err)
	}

	// WSS Revocation
	wsSig, err := SignWSRevocation(priv, "node_a", nonce, 1764118298000)
	if err != nil {
		t.Fatalf("SignWSRevocation: %v", err)
	}
	if err := VerifyWSRevocation([]ed25519.PublicKey{pub}, "node_a", nonce, 1764118298000, wsSig); err != nil {
		t.Fatalf("VerifyWSRevocation: %v", err)
	}
	// Cross-nonce replay fails
	otherNonce, _ := GenerateNonceHex()
	if err := VerifyWSRevocation([]ed25519.PublicKey{pub}, "node_a", otherNonce, 1764118298000, wsSig); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for mismatched client_nonce, got %v", err)
	}
	// Rogue key fails
	rogueWSSig, _ := SignWSRevocation(roguePriv, "node_a", nonce, 1764118298000)
	if err := VerifyWSRevocation([]ed25519.PublicKey{pub}, "node_a", nonce, 1764118298000, rogueWSSig); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for rogue ws revocation sig, got %v", err)
	}

	// HTTP LongPoll Revocation
	httpSig, err := SignHTTPRevocation(priv, "GET", "/api/v1/agent/poll", "node_a", "1764118298000", nonce)
	if err != nil {
		t.Fatalf("SignHTTPRevocation: %v", err)
	}
	if err := VerifyHTTPRevocation([]ed25519.PublicKey{pub}, "GET", "/api/v1/agent/poll", "node_a", "1764118298000", nonce, httpSig); err != nil {
		t.Fatalf("VerifyHTTPRevocation: %v", err)
	}
	if err := VerifyHTTPRevocation([]ed25519.PublicKey{pub}, "POST", "/api/v1/agent/report", "node_a", "1764118298000", nonce, httpSig); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for wrong method/path on http revocation, got %v", err)
	}
	if err := VerifyHTTPRevocation([]ed25519.PublicKey{pub}, "GET", "/api/v1/agent/poll", "node_a", "1764118298000", otherNonce, httpSig); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for wrong nonce on http revocation, got %v", err)
	}
}
