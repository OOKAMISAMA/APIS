package protocol

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Domain separation prefixes for Ed25519 command and revocation signatures (P1-2).
// Distinct prefixes prevent cross-message-type or cross-protocol signature replay.
const (
	DomainExecReqV1    = "apis-exec-v1"
	DomainExecCancelV1 = "apis-exec-cancel-v1"
	DomainWSRevokeV1   = "apis-revoke-v1"
	DomainHTTPRevokeV1 = "apis-http-revoke-v1"
)

// EncodeServerPublicKey encodes a 32-byte Ed25519 public key into canonical
// standard Base64 (44 characters).
func EncodeServerPublicKey(pub ed25519.PublicKey) (string, error) {
	if len(pub) != ed25519.PublicKeySize {
		return "", fmt.Errorf("encode server public key: length %d != %d: %w", len(pub), ed25519.PublicKeySize, ErrInvalidPublicKey)
	}
	return base64.StdEncoding.EncodeToString(pub), nil
}

// ParseServerPublicKey parses an Ed25519 public key from canonical Base64
// (standard or unpadded), optional "ed25519:" / "ed25519/" prefix, or 64-char hex.
func ParseServerPublicKey(raw string) (ed25519.PublicKey, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty server public key: %w", ErrInvalidPublicKey)
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "ed25519:"):
		s = strings.TrimSpace(s[len("ed25519:"):])
	case strings.HasPrefix(lower, "ed25519/"):
		s = strings.TrimSpace(s[len("ed25519/"):])
	}
	if s == "" {
		return nil, fmt.Errorf("empty server public key after prefix: %w", ErrInvalidPublicKey)
	}

	// 64-char hex (32 bytes) never collides with Base64 (43 or 44 chars).
	if len(s) == ed25519.PublicKeySize*2 {
		if decoded, err := hex.DecodeString(s); err == nil && len(decoded) == ed25519.PublicKeySize {
			return ed25519.PublicKey(decoded), nil
		}
	}

	decoded, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(s)
		if err != nil {
			return nil, fmt.Errorf("decode server public key base64/hex: %w", ErrInvalidPublicKey)
		}
	}
	if len(decoded) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("decoded server public key length %d != %d: %w", len(decoded), ed25519.PublicKeySize, ErrInvalidPublicKey)
	}
	return ed25519.PublicKey(decoded), nil
}

// ParseServerPublicKeys validates and parses 1..MaxServerPublicKeys (2) pinned
// Ed25519 server public keys, deduplicating identical keys while preserving order.
func ParseServerPublicKeys(rawList []string) ([]ed25519.PublicKey, error) {
	if len(rawList) == 0 {
		return nil, fmt.Errorf("at least 1 server public key is required: %w", ErrInvalidPublicKey)
	}
	if len(rawList) > MaxServerPublicKeys {
		return nil, fmt.Errorf("received %d server public keys (max %d): %w", len(rawList), MaxServerPublicKeys, ErrTooManyPublicKeys)
	}

	keys := make([]ed25519.PublicKey, 0, len(rawList))
	seen := make(map[string]struct{}, len(rawList))
	for i, raw := range rawList {
		pub, err := ParseServerPublicKey(raw)
		if err != nil {
			return nil, fmt.Errorf("server_public_key[%d]: %w", i, err)
		}
		keyStr := string(pub)
		if _, dup := seen[keyStr]; dup {
			continue
		}
		seen[keyStr] = struct{}{}
		keys = append(keys, pub)
	}
	return keys, nil
}

// CanonicalJSONEnv deterministically serializes an ExecReqPayload.Env map to
// compact JSON with lexicographically sorted keys and no HTML escaping.
// Both nil and empty maps normalize to "{}".
func CanonicalJSONEnv(env map[string]string) (string, error) {
	if len(env) == 0 {
		return "{}", nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(env); err != nil {
		return "", fmt.Errorf("canonical json env: %w", err)
	}
	return string(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})), nil
}

// BuildExecReqSigningInput builds the exact canonical byte string signed by the
// central server for EXEC_REQ:
//
//	"apis-exec-v1|" + node_id + "|" + task_id + "|" + issued_at + "|" + nonce + "|" + timeout_sec + "|" + max_output_bytes + "|" + SHA256(command) + "|" + canonicalJSON(env)
func BuildExecReqSigningInput(nodeID string, req ExecReqPayload) ([]byte, error) {
	if err := ValidateCanonicalField("node_id", nodeID); err != nil {
		return nil, err
	}
	if err := ValidateCanonicalField("task_id", req.TaskID); err != nil {
		return nil, err
	}
	if req.IssuedAt <= 0 {
		return nil, fmt.Errorf("invalid exec_req issued_at %d", req.IssuedAt)
	}
	if err := ValidateNonceHex(req.Nonce); err != nil {
		return nil, err
	}
	envJSON, err := CanonicalJSONEnv(req.Env)
	if err != nil {
		return nil, err
	}
	cmdSum := sha256.Sum256([]byte(req.Command))

	var b strings.Builder
	b.WriteString(DomainExecReqV1)
	b.WriteByte('|')
	b.WriteString(nodeID)
	b.WriteByte('|')
	b.WriteString(req.TaskID)
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(req.IssuedAt, 10))
	b.WriteByte('|')
	b.WriteString(strings.ToLower(req.Nonce))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(req.TimeoutSec))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(req.MaxOutputBytes))
	b.WriteByte('|')
	b.WriteString(hex.EncodeToString(cmdSum[:]))
	b.WriteByte('|')
	b.WriteString(envJSON)
	return []byte(b.String()), nil
}

// SignExecReq computes the standard Base64 Ed25519 signature for req targeted at nodeID.
func SignExecReq(priv ed25519.PrivateKey, nodeID string, req ExecReqPayload) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", fmt.Errorf("sign exec_req: invalid private key length %d: %w", len(priv), ErrInvalidPrivateKey)
	}
	input, err := BuildExecReqSigningInput(nodeID, req)
	if err != nil {
		return "", fmt.Errorf("sign exec_req: %w", err)
	}
	sig := ed25519.Sign(priv, input)
	return base64.StdEncoding.EncodeToString(sig), nil
}

// VerifyExecReq verifies req.ServerSig against any of the pinned Ed25519 pubKeys.
func VerifyExecReq(pubKeys []ed25519.PublicKey, nodeID string, req ExecReqPayload) error {
	sigBytes, err := decodeEd25519Signature(req.ServerSig)
	if err != nil {
		return fmt.Errorf("verify exec_req: %w", err)
	}
	input, err := BuildExecReqSigningInput(nodeID, req)
	if err != nil {
		return fmt.Errorf("verify exec_req: %v: %w", err, ErrInvalidSignature)
	}
	if !verifyWithAnyKey(pubKeys, input, sigBytes) {
		return fmt.Errorf("verify exec_req: signature mismatch: %w", ErrInvalidSignature)
	}
	return nil
}

// BuildExecCancelSigningInput builds the canonical byte string signed by the
// central server for EXEC_CANCEL:
//
//	"apis-exec-cancel-v1|" + node_id + "|" + task_id + "|" + issued_at + "|" + nonce
func BuildExecCancelSigningInput(nodeID string, cancel ExecCancelPayload) ([]byte, error) {
	if err := ValidateCanonicalField("node_id", nodeID); err != nil {
		return nil, err
	}
	if err := ValidateCanonicalField("task_id", cancel.TaskID); err != nil {
		return nil, err
	}
	if cancel.IssuedAt <= 0 {
		return nil, fmt.Errorf("invalid exec_cancel issued_at %d", cancel.IssuedAt)
	}
	if err := ValidateNonceHex(cancel.Nonce); err != nil {
		return nil, err
	}

	var b strings.Builder
	b.WriteString(DomainExecCancelV1)
	b.WriteByte('|')
	b.WriteString(nodeID)
	b.WriteByte('|')
	b.WriteString(cancel.TaskID)
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(cancel.IssuedAt, 10))
	b.WriteByte('|')
	b.WriteString(strings.ToLower(cancel.Nonce))
	return []byte(b.String()), nil
}

// SignExecCancel computes the standard Base64 Ed25519 signature for cancel targeted at nodeID.
func SignExecCancel(priv ed25519.PrivateKey, nodeID string, cancel ExecCancelPayload) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", fmt.Errorf("sign exec_cancel: invalid private key length %d: %w", len(priv), ErrInvalidPrivateKey)
	}
	input, err := BuildExecCancelSigningInput(nodeID, cancel)
	if err != nil {
		return "", fmt.Errorf("sign exec_cancel: %w", err)
	}
	sig := ed25519.Sign(priv, input)
	return base64.StdEncoding.EncodeToString(sig), nil
}

// VerifyExecCancel verifies cancel.ServerSig against any of the pinned Ed25519 pubKeys.
func VerifyExecCancel(pubKeys []ed25519.PublicKey, nodeID string, cancel ExecCancelPayload) error {
	sigBytes, err := decodeEd25519Signature(cancel.ServerSig)
	if err != nil {
		return fmt.Errorf("verify exec_cancel: %w", err)
	}
	input, err := BuildExecCancelSigningInput(nodeID, cancel)
	if err != nil {
		return fmt.Errorf("verify exec_cancel: %v: %w", err, ErrInvalidSignature)
	}
	if !verifyWithAnyKey(pubKeys, input, sigBytes) {
		return fmt.Errorf("verify exec_cancel: signature mismatch: %w", ErrInvalidSignature)
	}
	return nil
}

// BuildWSRevocationSigningInput builds the canonical byte string signed by the
// central server when returning ERR_REVOKED in a WSS AUTH_ACK response:
//
//	"apis-revoke-v1|" + node_id + "|" + client_nonce + "|" + server_time
func BuildWSRevocationSigningInput(nodeID, clientNonce string, serverTimeMs int64) ([]byte, error) {
	if err := ValidateCanonicalField("node_id", nodeID); err != nil {
		return nil, err
	}
	if err := ValidateNonceHex(clientNonce); err != nil {
		return nil, err
	}
	if serverTimeMs <= 0 {
		return nil, fmt.Errorf("invalid ws revocation server_time %d", serverTimeMs)
	}
	var b strings.Builder
	b.WriteString(DomainWSRevokeV1)
	b.WriteByte('|')
	b.WriteString(nodeID)
	b.WriteByte('|')
	b.WriteString(strings.ToLower(clientNonce))
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(serverTimeMs, 10))
	return []byte(b.String()), nil
}

// SignWSRevocation signs a WSS ERR_REVOKED notice bound to nodeID, clientNonce, and serverTimeMs.
func SignWSRevocation(priv ed25519.PrivateKey, nodeID, clientNonce string, serverTimeMs int64) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", fmt.Errorf("sign ws revocation: invalid private key length %d: %w", len(priv), ErrInvalidPrivateKey)
	}
	input, err := BuildWSRevocationSigningInput(nodeID, clientNonce, serverTimeMs)
	if err != nil {
		return "", fmt.Errorf("sign ws revocation: %w", err)
	}
	sig := ed25519.Sign(priv, input)
	return base64.StdEncoding.EncodeToString(sig), nil
}

// VerifyWSRevocation verifies a WSS ERR_REVOKED signature against pinned Ed25519 pubKeys.
func VerifyWSRevocation(pubKeys []ed25519.PublicKey, nodeID, clientNonce string, serverTimeMs int64, sigB64 string) error {
	sigBytes, err := decodeEd25519Signature(sigB64)
	if err != nil {
		return fmt.Errorf("verify ws revocation: %w", err)
	}
	input, err := BuildWSRevocationSigningInput(nodeID, clientNonce, serverTimeMs)
	if err != nil {
		return fmt.Errorf("verify ws revocation: %v: %w", err, ErrInvalidSignature)
	}
	if !verifyWithAnyKey(pubKeys, input, sigBytes) {
		return fmt.Errorf("verify ws revocation: signature mismatch: %w", ErrInvalidSignature)
	}
	return nil
}

// BuildHTTPRevocationSigningInput builds the canonical byte string signed by the
// central server when returning HTTP 403 ERR_REVOKED on LongPoll endpoints:
//
//	"apis-http-revoke-v1|" + METHOD + "|" + path + "|" + node_id + "|" + req_ts_ms + "|" + req_nonce
func BuildHTTPRevocationSigningInput(method, urlPath, nodeID, timestampStr, nonce string) ([]byte, error) {
	cleanMethod := strings.ToUpper(strings.TrimSpace(method))
	cleanTS := strings.TrimSpace(timestampStr)
	if err := ValidateCanonicalField("method", cleanMethod); err != nil {
		return nil, err
	}
	if err := ValidateCanonicalField("path", urlPath); err != nil {
		return nil, err
	}
	if err := ValidateCanonicalField("node_id", nodeID); err != nil {
		return nil, err
	}
	if err := ValidateCanonicalField("timestamp", cleanTS); err != nil {
		return nil, err
	}
	if err := ValidateNonceHex(nonce); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString(DomainHTTPRevokeV1)
	b.WriteByte('|')
	b.WriteString(cleanMethod)
	b.WriteByte('|')
	b.WriteString(urlPath)
	b.WriteByte('|')
	b.WriteString(nodeID)
	b.WriteByte('|')
	b.WriteString(cleanTS)
	b.WriteByte('|')
	b.WriteString(strings.ToLower(nonce))
	return []byte(b.String()), nil
}

// SignHTTPRevocation signs a LongPoll HTTP 403 ERR_REVOKED notice bound to the originating request.
func SignHTTPRevocation(priv ed25519.PrivateKey, method, urlPath, nodeID, timestampStr, nonce string) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", fmt.Errorf("sign http revocation: invalid private key length %d: %w", len(priv), ErrInvalidPrivateKey)
	}
	input, err := BuildHTTPRevocationSigningInput(method, urlPath, nodeID, timestampStr, nonce)
	if err != nil {
		return "", fmt.Errorf("sign http revocation: %w", err)
	}
	sig := ed25519.Sign(priv, input)
	return base64.StdEncoding.EncodeToString(sig), nil
}

// VerifyHTTPRevocation verifies a LongPoll HTTP 403 ERR_REVOKED signature against pinned Ed25519 pubKeys.
func VerifyHTTPRevocation(pubKeys []ed25519.PublicKey, method, urlPath, nodeID, timestampStr, nonce, sigB64 string) error {
	sigBytes, err := decodeEd25519Signature(sigB64)
	if err != nil {
		return fmt.Errorf("verify http revocation: %w", err)
	}
	input, err := BuildHTTPRevocationSigningInput(method, urlPath, nodeID, timestampStr, nonce)
	if err != nil {
		return fmt.Errorf("verify http revocation: %v: %w", err, ErrInvalidSignature)
	}
	if !verifyWithAnyKey(pubKeys, input, sigBytes) {
		return fmt.Errorf("verify http revocation: signature mismatch: %w", ErrInvalidSignature)
	}
	return nil
}

func decodeEd25519Signature(sigB64 string) ([]byte, error) {
	trimmed := strings.TrimSpace(sigB64)
	if trimmed == "" {
		return nil, fmt.Errorf("missing server_sig: %w", ErrInvalidSignature)
	}
	raw, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return nil, fmt.Errorf("invalid ed25519 signature encoding or length: %w", ErrInvalidSignature)
	}
	return raw, nil
}

func verifyWithAnyKey(pubKeys []ed25519.PublicKey, message, sig []byte) bool {
	if len(pubKeys) == 0 || len(sig) != ed25519.SignatureSize {
		return false
	}
	for _, pub := range pubKeys {
		if len(pub) != ed25519.PublicKeySize {
			continue
		}
		if ed25519.Verify(pub, message, sig) {
			return true
		}
	}
	return false
}
