package protocol

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Domain separation prefixes for mutual challenge-response and HTTP HMAC proofs.
// Distinct prefixes guarantee zero cross-protocol or reflection collisions.
const (
	DomainServerAuthV1 = "apis-srv-auth-v1"
	DomainClientAuthV1 = "apis-cli-auth-v1"
	DomainHTTPReqV1    = "apis-http-req-v1"
	DomainHTTPRespV1   = "apis-http-resp-v1"
)

// AuthKeyBytes is the fixed 32-byte length of the shared symmetric root key K
// derived from SHA-256(node_secret) (identical to decoded SQLite nodes.secret_hash).
const AuthKeyBytes = sha256.Size

// DeriveAuthKey computes the 32-byte shared root key K = SHA-256(nodeSecret) on
// the Agent side without ever persisting or transmitting plaintext nodeSecret.
func DeriveAuthKey(nodeSecret string) ([AuthKeyBytes]byte, error) {
	var zero [AuthKeyBytes]byte
	if nodeSecret == "" {
		return zero, fmt.Errorf("derive auth key: empty secret: %w", ErrInvalidAuthKey)
	}
	return sha256.Sum256([]byte(nodeSecret)), nil
}

// DecodeAuthKeyHex decodes the 64-character hex SHA-256 digest stored in SQLite
// nodes.secret_hash into the 32-byte shared root key K.
func DecodeAuthKeyHex(secretHashHex string) ([AuthKeyBytes]byte, error) {
	var zero [AuthKeyBytes]byte
	trimmed := strings.TrimSpace(secretHashHex)
	if len(trimmed) != AuthKeyBytes*2 {
		return zero, fmt.Errorf("decode auth key hex: invalid length %d: %w", len(trimmed), ErrInvalidAuthKey)
	}
	raw, err := hex.DecodeString(trimmed)
	if err != nil || len(raw) != AuthKeyBytes {
		return zero, fmt.Errorf("decode auth key hex: %w", ErrInvalidAuthKey)
	}
	var key [AuthKeyBytes]byte
	copy(key[:], raw)
	return key, nil
}

// GenerateNonceHex generates a cryptographically random 32-byte nonce encoded
// as a 64-character lowercase hexadecimal string.
func GenerateNonceHex() (string, error) {
	var raw [AuthNonceBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate auth nonce: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// ValidateNonceHex validates that nonce is an exact 64-character hex string
// representing 32 random bytes.
func ValidateNonceHex(nonce string) error {
	if len(nonce) != AuthNonceHexLen {
		return fmt.Errorf("validate nonce length %d: %w", len(nonce), ErrInvalidNonce)
	}
	raw, err := hex.DecodeString(nonce)
	if err != nil || len(raw) != AuthNonceBytes {
		return fmt.Errorf("validate nonce hex: %w", ErrInvalidNonce)
	}
	return nil
}

// ValidateCanonicalField rejects empty strings or characters that could inject
// ambiguity into '|'-delimited canonical signing inputs.
func ValidateCanonicalField(name, value string) error {
	if value == "" || strings.ContainsAny(value, "|\r\n") {
		return fmt.Errorf("invalid canonical %s", name)
	}
	return nil
}

// ValidateClockSkew verifies that |localNowMs - peerTimeMs| <= maxSkew.
// Returns ErrClockSkew when the absolute difference exceeds maxSkew or when
// peerTimeMs is non-positive.
func ValidateClockSkew(localNowMs, peerTimeMs int64, maxSkew time.Duration) error {
	if maxSkew <= 0 {
		maxSkew = time.Duration(AuthClockSkewSec) * time.Second
	}
	if peerTimeMs <= 0 {
		return fmt.Errorf("invalid peer timestamp %d: %w", peerTimeMs, ErrClockSkew)
	}
	maxMs := maxSkew.Milliseconds()
	var diff uint64
	if localNowMs >= peerTimeMs {
		diff = uint64(localNowMs - peerTimeMs)
	} else {
		diff = uint64(peerTimeMs - localNowMs)
	}
	if diff > uint64(maxMs) {
		return fmt.Errorf("clock skew %dms exceeds limit %dms: %w", diff, maxMs, ErrClockSkew)
	}
	return nil
}

// ComputeServerProof computes the lowercase hex HMAC-SHA256 server_proof for
// WSS AUTH_CHALLENGE:
//
//	HMAC-SHA256(K, "apis-srv-auth-v1|" + node_id + "|" + client_nonce + "|" + server_nonce + "|" + server_time)
func ComputeServerProof(key [AuthKeyBytes]byte, nodeID, clientNonce, serverNonce string, serverTimeMs int64) string {
	mac := computeAuthHMAC(key, DomainServerAuthV1, nodeID, strings.ToLower(clientNonce), strings.ToLower(serverNonce), strconv.FormatInt(serverTimeMs, 10))
	return hex.EncodeToString(mac)
}

// VerifyServerProof verifies providedHex against the expected server_proof in
// constant time using crypto/subtle.ConstantTimeCompare.
func VerifyServerProof(key [AuthKeyBytes]byte, nodeID, clientNonce, serverNonce string, serverTimeMs int64, providedHex string) bool {
	if ValidateCanonicalField("node_id", nodeID) != nil ||
		ValidateNonceHex(clientNonce) != nil ||
		ValidateNonceHex(serverNonce) != nil {
		return false
	}
	provided, ok := decodeProofHex(providedHex)
	if !ok {
		return false
	}
	expected := computeAuthHMAC(key, DomainServerAuthV1, nodeID, strings.ToLower(clientNonce), strings.ToLower(serverNonce), strconv.FormatInt(serverTimeMs, 10))
	return subtle.ConstantTimeCompare(expected, provided) == 1
}

// ComputeClientProof computes the lowercase hex HMAC-SHA256 client_proof for
// WSS AUTH_REQ:
//
//	HMAC-SHA256(K, "apis-cli-auth-v1|" + node_id + "|" + client_nonce + "|" + server_nonce + "|" + server_time)
func ComputeClientProof(key [AuthKeyBytes]byte, nodeID, clientNonce, serverNonce string, serverTimeMs int64) string {
	mac := computeAuthHMAC(key, DomainClientAuthV1, nodeID, strings.ToLower(clientNonce), strings.ToLower(serverNonce), strconv.FormatInt(serverTimeMs, 10))
	return hex.EncodeToString(mac)
}

// VerifyClientProof verifies providedHex against the expected client_proof in
// constant time using crypto/subtle.ConstantTimeCompare.
func VerifyClientProof(key [AuthKeyBytes]byte, nodeID, clientNonce, serverNonce string, serverTimeMs int64, providedHex string) bool {
	if ValidateCanonicalField("node_id", nodeID) != nil ||
		ValidateNonceHex(clientNonce) != nil ||
		ValidateNonceHex(serverNonce) != nil {
		return false
	}
	provided, ok := decodeProofHex(providedHex)
	if !ok {
		return false
	}
	expected := computeAuthHMAC(key, DomainClientAuthV1, nodeID, strings.ToLower(clientNonce), strings.ToLower(serverNonce), strconv.FormatInt(serverTimeMs, 10))
	return subtle.ConstantTimeCompare(expected, provided) == 1
}

// ComputeHTTPRequestSignature computes the lowercase hex HMAC-SHA256 signature
// for LongPoll HTTP requests (X-APIS-Signature):
//
//	HMAC-SHA256(K, "apis-http-req-v1|" + METHOD + "|" + path + "|" + node_id + "|" + ts_ms + "|" + nonce + "|" + hex(SHA256(body)))
func ComputeHTTPRequestSignature(key [AuthKeyBytes]byte, method, urlPath, nodeID, timestampStr, nonce string, body []byte) string {
	bodySum := sha256.Sum256(body)
	mac := computeAuthHMAC(
		key,
		DomainHTTPReqV1,
		strings.ToUpper(strings.TrimSpace(method)),
		urlPath,
		nodeID,
		strings.TrimSpace(timestampStr),
		strings.ToLower(nonce),
		hex.EncodeToString(bodySum[:]),
	)
	return hex.EncodeToString(mac)
}

// VerifyHTTPRequestSignature verifies providedHex against the expected LongPoll
// request signature in constant time using crypto/subtle.ConstantTimeCompare.
func VerifyHTTPRequestSignature(key [AuthKeyBytes]byte, method, urlPath, nodeID, timestampStr, nonce string, body []byte, providedHex string) bool {
	if ValidateCanonicalField("method", strings.TrimSpace(method)) != nil ||
		ValidateCanonicalField("path", urlPath) != nil ||
		ValidateCanonicalField("node_id", nodeID) != nil ||
		ValidateCanonicalField("timestamp", strings.TrimSpace(timestampStr)) != nil ||
		ValidateNonceHex(nonce) != nil {
		return false
	}
	provided, ok := decodeProofHex(providedHex)
	if !ok {
		return false
	}
	bodySum := sha256.Sum256(body)
	expected := computeAuthHMAC(
		key,
		DomainHTTPReqV1,
		strings.ToUpper(strings.TrimSpace(method)),
		urlPath,
		nodeID,
		strings.TrimSpace(timestampStr),
		strings.ToLower(nonce),
		hex.EncodeToString(bodySum[:]),
	)
	return subtle.ConstantTimeCompare(expected, provided) == 1
}

// ComputeHTTPResponseProof computes the lowercase hex HMAC-SHA256 server proof
// for LongPoll HTTP responses (X-APIS-Server-Proof), binding the response
// status and body to the originating request's method, path, node_id, timestamp,
// and random nonce to prevent forgery, tampering, and cross-request replay:
//
//	HMAC-SHA256(K, "apis-http-resp-v1|" + METHOD + "|" + path + "|" + node_id + "|" + req_ts_ms + "|" + req_nonce + "|" + status_code + "|" + hex(SHA256(resp_body)))
func ComputeHTTPResponseProof(key [AuthKeyBytes]byte, reqMethod, reqPath, nodeID, reqTimestampStr, reqNonce string, statusCode int, respBody []byte) string {
	respSum := sha256.Sum256(respBody)
	mac := computeAuthHMAC(
		key,
		DomainHTTPRespV1,
		strings.ToUpper(strings.TrimSpace(reqMethod)),
		reqPath,
		nodeID,
		strings.TrimSpace(reqTimestampStr),
		strings.ToLower(reqNonce),
		strconv.Itoa(statusCode),
		hex.EncodeToString(respSum[:]),
	)
	return hex.EncodeToString(mac)
}

// VerifyHTTPResponseProof verifies providedHex against the expected LongPoll
// response proof in constant time using crypto/subtle.ConstantTimeCompare.
func VerifyHTTPResponseProof(key [AuthKeyBytes]byte, reqMethod, reqPath, nodeID, reqTimestampStr, reqNonce string, statusCode int, respBody []byte, providedHex string) bool {
	if ValidateCanonicalField("method", strings.TrimSpace(reqMethod)) != nil ||
		ValidateCanonicalField("path", reqPath) != nil ||
		ValidateCanonicalField("node_id", nodeID) != nil ||
		ValidateCanonicalField("timestamp", strings.TrimSpace(reqTimestampStr)) != nil ||
		ValidateNonceHex(reqNonce) != nil {
		return false
	}
	provided, ok := decodeProofHex(providedHex)
	if !ok {
		return false
	}
	respSum := sha256.Sum256(respBody)
	expected := computeAuthHMAC(
		key,
		DomainHTTPRespV1,
		strings.ToUpper(strings.TrimSpace(reqMethod)),
		reqPath,
		nodeID,
		strings.TrimSpace(reqTimestampStr),
		strings.ToLower(reqNonce),
		strconv.Itoa(statusCode),
		hex.EncodeToString(respSum[:]),
	)
	return subtle.ConstantTimeCompare(expected, provided) == 1
}

func computeAuthHMAC(key [AuthKeyBytes]byte, parts ...string) []byte {
	h := hmac.New(sha256.New, key[:])
	for i, part := range parts {
		if i > 0 {
			_, _ = h.Write([]byte{'|'})
		}
		_, _ = h.Write([]byte(part))
	}
	return h.Sum(nil)
}

func decodeProofHex(proofHex string) ([]byte, bool) {
	if len(proofHex) != sha256.Size*2 {
		return nil, false
	}
	raw, err := hex.DecodeString(proofHex)
	if err != nil || len(raw) != sha256.Size {
		return nil, false
	}
	return raw, true
}
