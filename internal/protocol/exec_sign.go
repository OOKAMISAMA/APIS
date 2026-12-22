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
	DomainExecReqV1       = "apis-exec-v1"
	DomainExecCancelV1    = "apis-exec-cancel-v1"
	DomainWSRevokeV1      = "apis-revoke-v1"
	DomainHTTPRevokeV1    = "apis-http-revoke-v1"
	DomainUpgradeReqV1    = "apis-upgrade-v1"
	DomainUpgradeReqV2    = "apis-upgrade-v2"
	DomainUpgradeCancelV1 = "apis-upgrade-cancel-v1"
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

// ValidateUpgradeID ensures upgradeID is safe for canonical signing inputs and
// relative URL paths (forbidding path separators, traversal, queries, fragments,
// whitespace, percent-encoding, and control characters).
func ValidateUpgradeID(upgradeID string) error {
	if err := ValidateCanonicalField("upgrade_id", upgradeID); err != nil {
		return err
	}
	if upgradeID == "." || upgradeID == ".." || strings.Contains(upgradeID, "..") {
		return fmt.Errorf("invalid upgrade_id %q", upgradeID)
	}
	if strings.ContainsAny(upgradeID, `/\?#%`) {
		return fmt.Errorf("invalid upgrade_id %q", upgradeID)
	}
	for i := 0; i < len(upgradeID); i++ {
		c := upgradeID[i]
		if c <= 0x20 || c >= 0x7f {
			return fmt.Errorf("invalid upgrade_id %q", upgradeID)
		}
	}
	return nil
}

// ExpectedUpgradeDownloadPath returns the single permitted relative download
// path for upgradeID.
func ExpectedUpgradeDownloadPath(upgradeID string) string {
	return "/api/v1/agent/upgrades/" + upgradeID + "/binary"
}

func isLowerHexSHA256(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func validateUpgradeReqBase(nodeID string, req UpgradeReqPayload) (releaseManifestSHA, releaseSumsSHA, releaseSig, allowDowngradeStr string, err error) {
	if err = ValidateCanonicalField("node_id", nodeID); err != nil {
		return "", "", "", "", err
	}
	if err = ValidateUpgradeID(req.UpgradeID); err != nil {
		return "", "", "", "", err
	}
	if req.IssuedAt <= 0 {
		return "", "", "", "", fmt.Errorf("invalid upgrade_req issued_at %d", req.IssuedAt)
	}
	if req.ExpiresAt <= req.IssuedAt {
		return "", "", "", "", fmt.Errorf("invalid upgrade_req expires_at %d <= issued_at %d", req.ExpiresAt, req.IssuedAt)
	}
	if req.ExpiresAt-req.IssuedAt > int64(MaxUpgradeExpireSec)*1000 {
		return "", "", "", "", fmt.Errorf("upgrade_req expiry window %dms exceeds max %dms", req.ExpiresAt-req.IssuedAt, int64(MaxUpgradeExpireSec)*1000)
	}
	if err = ValidateNonceHex(req.Nonce); err != nil {
		return "", "", "", "", err
	}
	if err = ValidateCanonicalField("target_version", req.TargetVersion); err != nil {
		return "", "", "", "", err
	}
	if err = ValidateCanonicalField("target_os", req.TargetOS); err != nil {
		return "", "", "", "", err
	}
	if err = ValidateCanonicalField("target_arch", req.TargetArch); err != nil {
		return "", "", "", "", err
	}
	if !isLowerHexSHA256(req.SHA256) {
		return "", "", "", "", fmt.Errorf("invalid upgrade_req sha256 (must be 64 lowercase hex chars)")
	}
	if req.FileSize <= 0 || req.FileSize > MaxUpgradeBinaryBytes {
		return "", "", "", "", fmt.Errorf("invalid upgrade_req file_size %d", req.FileSize)
	}
	if err = ValidateCanonicalField("download_path", req.DownloadPath); err != nil {
		return "", "", "", "", err
	}
	if req.DownloadPath != ExpectedUpgradeDownloadPath(req.UpgradeID) {
		return "", "", "", "", fmt.Errorf("invalid upgrade_req download_path %q", req.DownloadPath)
	}
	if len(req.ReleaseManifestText) > MaxReleaseManifestBytes {
		return "", "", "", "", fmt.Errorf("release_manifest_text length %d exceeds max %d", len(req.ReleaseManifestText), MaxReleaseManifestBytes)
	}
	if len(req.ReleaseSumsText) > MaxReleaseSumsBytes {
		return "", "", "", "", fmt.Errorf("release_sums_text length %d exceeds max %d", len(req.ReleaseSumsText), MaxReleaseSumsBytes)
	}
	if strings.IndexByte(req.ReleaseManifestText, 0) >= 0 {
		return "", "", "", "", fmt.Errorf("release_manifest_text contains NUL byte")
	}
	if strings.IndexByte(req.ReleaseSumsText, 0) >= 0 {
		return "", "", "", "", fmt.Errorf("release_sums_text contains NUL byte")
	}

	if req.ReleaseManifestText != "" {
		sum := sha256.Sum256([]byte(req.ReleaseManifestText))
		releaseManifestSHA = hex.EncodeToString(sum[:])
	}
	if req.ReleaseSumsText != "" {
		sum := sha256.Sum256([]byte(req.ReleaseSumsText))
		releaseSumsSHA = hex.EncodeToString(sum[:])
	}
	releaseSig = strings.TrimSpace(req.ReleaseSumsSigB64)
	if releaseSig != "" {
		if err = ValidateCanonicalField("release_sums_sig_b64", releaseSig); err != nil {
			return "", "", "", "", err
		}
	}

	allowDowngradeStr = "0"
	if req.AllowDowngrade {
		allowDowngradeStr = "1"
	}
	return releaseManifestSHA, releaseSumsSHA, releaseSig, allowDowngradeStr, nil
}

func appendUpgradeReqBaseFields(b *strings.Builder, domain, nodeID string, req UpgradeReqPayload, allowDowngradeStr, releaseManifestSHA, releaseSumsSHA, releaseSig string) {
	b.WriteString(domain)
	b.WriteByte('|')
	b.WriteString(nodeID)
	b.WriteByte('|')
	b.WriteString(req.UpgradeID)
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(req.IssuedAt, 10))
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(req.ExpiresAt, 10))
	b.WriteByte('|')
	b.WriteString(strings.ToLower(req.Nonce))
	b.WriteByte('|')
	b.WriteString(req.TargetVersion)
	b.WriteByte('|')
	b.WriteString(req.TargetOS)
	b.WriteByte('|')
	b.WriteString(req.TargetArch)
	b.WriteByte('|')
	b.WriteString(req.SHA256)
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(req.FileSize, 10))
	b.WriteByte('|')
	b.WriteString(req.DownloadPath)
	b.WriteByte('|')
	b.WriteString(allowDowngradeStr)
	b.WriteByte('|')
	b.WriteString(releaseManifestSHA)
	b.WriteByte('|')
	b.WriteString(releaseSumsSHA)
	b.WriteByte('|')
	b.WriteString(releaseSig)
}

// ValidateUpgradeReqDrainFields validates BusyPolicy and DrainTimeoutSec strictly
// so invalid or out-of-bounds values are rejected before signing or execution.
func ValidateUpgradeReqDrainFields(req UpgradeReqPayload) (string, int, error) {
	rawPolicy := strings.ToLower(strings.TrimSpace(req.BusyPolicy))
	switch rawPolicy {
	case "", UpgradeBusyPolicyReject:
		rawPolicy = UpgradeBusyPolicyReject
	case UpgradeBusyPolicyDrain:
		rawPolicy = UpgradeBusyPolicyDrain
	default:
		return "", 0, fmt.Errorf("invalid upgrade_req busy_policy %q", req.BusyPolicy)
	}
	if req.DrainTimeoutSec < 0 || req.DrainTimeoutSec > MaxUpgradeDrainSec {
		return "", 0, fmt.Errorf("invalid upgrade_req drain_timeout_sec %d (must be 0..%d)", req.DrainTimeoutSec, MaxUpgradeDrainSec)
	}
	return rawPolicy, req.EffectiveDrainTimeoutSec(), nil
}

// BuildUpgradeReqSigningInputV1 builds the legacy v1 canonical signing input
// (16 pipe-delimited fields, domain "apis-upgrade-v1") retained exclusively so
// the Hub can smoothly upgrade existing pre-v2 (v1.6.0) Agents.
func BuildUpgradeReqSigningInputV1(nodeID string, req UpgradeReqPayload) ([]byte, error) {
	releaseManifestSHA, releaseSumsSHA, releaseSig, allowDowngradeStr, err := validateUpgradeReqBase(nodeID, req)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	appendUpgradeReqBaseFields(&b, DomainUpgradeReqV1, nodeID, req, allowDowngradeStr, releaseManifestSHA, releaseSumsSHA, releaseSig)
	return []byte(b.String()), nil
}

// BuildUpgradeReqSigningInput builds the exact v2 canonical byte string signed
// by the central server for UPGRADE_REQ (18 pipe-delimited fields, SEC-16):
//
//	"apis-upgrade-v2|" + node_id + "|" + upgrade_id + "|" + issued_at + "|" + expires_at + "|" + nonce + "|" + target_version + "|" + target_os + "|" + target_arch + "|" + sha256 + "|" + file_size + "|" + download_path + "|" + allow_downgrade + "|" + release_manifest_sha256 + "|" + release_sums_sha256 + "|" + release_sig_b64 + "|" + busy_policy + "|" + drain_timeout_sec
func BuildUpgradeReqSigningInput(nodeID string, req UpgradeReqPayload) ([]byte, error) {
	releaseManifestSHA, releaseSumsSHA, releaseSig, allowDowngradeStr, err := validateUpgradeReqBase(nodeID, req)
	if err != nil {
		return nil, err
	}
	busyPolicy, drainTimeoutSec, err := ValidateUpgradeReqDrainFields(req)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	appendUpgradeReqBaseFields(&b, DomainUpgradeReqV2, nodeID, req, allowDowngradeStr, releaseManifestSHA, releaseSumsSHA, releaseSig)
	b.WriteByte('|')
	b.WriteString(busyPolicy)
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(drainTimeoutSec))
	return []byte(b.String()), nil
}

// SignUpgradeReq computes the standard Base64 Ed25519 v2 signature (apis-upgrade-v2)
// for req targeted at nodeID, covering BusyPolicy and DrainTimeoutSec (SEC-16).
func SignUpgradeReq(priv ed25519.PrivateKey, nodeID string, req UpgradeReqPayload) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", fmt.Errorf("sign upgrade_req: invalid private key length %d: %w", len(priv), ErrInvalidPrivateKey)
	}
	input, err := BuildUpgradeReqSigningInput(nodeID, req)
	if err != nil {
		return "", fmt.Errorf("sign upgrade_req: %w", err)
	}
	sig := ed25519.Sign(priv, input)
	return base64.StdEncoding.EncodeToString(sig), nil
}

// SignUpgradeReqV1 computes the legacy apis-upgrade-v1 signature solely for
// Hub backward-compatibility when upgrading legacy Agents that do not yet
// advertise CapUpgradeSigV2.
func SignUpgradeReqV1(priv ed25519.PrivateKey, nodeID string, req UpgradeReqPayload) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", fmt.Errorf("sign upgrade_req v1: invalid private key length %d: %w", len(priv), ErrInvalidPrivateKey)
	}
	input, err := BuildUpgradeReqSigningInputV1(nodeID, req)
	if err != nil {
		return "", fmt.Errorf("sign upgrade_req v1: %w", err)
	}
	sig := ed25519.Sign(priv, input)
	return base64.StdEncoding.EncodeToString(sig), nil
}

// VerifyUpgradeReq strictly verifies req.ServerSig against the v2 canonical
// domain (apis-upgrade-v2) covering BusyPolicy and DrainTimeoutSec.
// Legacy v1 signatures are always rejected by new Agents (no downgrade).
func VerifyUpgradeReq(pubKeys []ed25519.PublicKey, nodeID string, req UpgradeReqPayload) error {
	sigBytes, err := decodeEd25519Signature(req.ServerSig)
	if err != nil {
		return fmt.Errorf("verify upgrade_req: %w", err)
	}
	input, err := BuildUpgradeReqSigningInput(nodeID, req)
	if err != nil {
		return fmt.Errorf("verify upgrade_req: %v: %w", err, ErrInvalidSignature)
	}
	if !verifyWithAnyKey(pubKeys, input, sigBytes) {
		return fmt.Errorf("verify upgrade_req: signature mismatch: %w", ErrInvalidSignature)
	}
	return nil
}

// VerifyUpgradeReqV1 verifies legacy apis-upgrade-v1 signatures (used in tests
// to validate Hub backward-compatibility fallback for pre-v2 Agents).
func VerifyUpgradeReqV1(pubKeys []ed25519.PublicKey, nodeID string, req UpgradeReqPayload) error {
	sigBytes, err := decodeEd25519Signature(req.ServerSig)
	if err != nil {
		return fmt.Errorf("verify upgrade_req v1: %w", err)
	}
	input, err := BuildUpgradeReqSigningInputV1(nodeID, req)
	if err != nil {
		return fmt.Errorf("verify upgrade_req v1: %v: %w", err, ErrInvalidSignature)
	}
	if !verifyWithAnyKey(pubKeys, input, sigBytes) {
		return fmt.Errorf("verify upgrade_req v1: signature mismatch: %w", ErrInvalidSignature)
	}
	return nil
}

// BuildUpgradeCancelSigningInput builds the canonical byte string signed by the
// central server for UPGRADE_CANCEL:
//
//	"apis-upgrade-cancel-v1|" + node_id + "|" + upgrade_id + "|" + issued_at + "|" + nonce
func BuildUpgradeCancelSigningInput(nodeID string, cancel UpgradeCancelPayload) ([]byte, error) {
	if err := ValidateCanonicalField("node_id", nodeID); err != nil {
		return nil, err
	}
	if err := ValidateUpgradeID(cancel.UpgradeID); err != nil {
		return nil, err
	}
	if cancel.IssuedAt <= 0 {
		return nil, fmt.Errorf("invalid upgrade_cancel issued_at %d", cancel.IssuedAt)
	}
	if err := ValidateNonceHex(cancel.Nonce); err != nil {
		return nil, err
	}

	var b strings.Builder
	b.WriteString(DomainUpgradeCancelV1)
	b.WriteByte('|')
	b.WriteString(nodeID)
	b.WriteByte('|')
	b.WriteString(cancel.UpgradeID)
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(cancel.IssuedAt, 10))
	b.WriteByte('|')
	b.WriteString(strings.ToLower(cancel.Nonce))
	return []byte(b.String()), nil
}

// SignUpgradeCancel computes the standard Base64 Ed25519 signature for cancel targeted at nodeID.
func SignUpgradeCancel(priv ed25519.PrivateKey, nodeID string, cancel UpgradeCancelPayload) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", fmt.Errorf("sign upgrade_cancel: invalid private key length %d: %w", len(priv), ErrInvalidPrivateKey)
	}
	input, err := BuildUpgradeCancelSigningInput(nodeID, cancel)
	if err != nil {
		return "", fmt.Errorf("sign upgrade_cancel: %w", err)
	}
	sig := ed25519.Sign(priv, input)
	return base64.StdEncoding.EncodeToString(sig), nil
}

// VerifyUpgradeCancel verifies cancel.ServerSig against any of the pinned Ed25519 pubKeys.
func VerifyUpgradeCancel(pubKeys []ed25519.PublicKey, nodeID string, cancel UpgradeCancelPayload) error {
	sigBytes, err := decodeEd25519Signature(cancel.ServerSig)
	if err != nil {
		return fmt.Errorf("verify upgrade_cancel: %w", err)
	}
	input, err := BuildUpgradeCancelSigningInput(nodeID, cancel)
	if err != nil {
		return fmt.Errorf("verify upgrade_cancel: %v: %w", err, ErrInvalidSignature)
	}
	if !verifyWithAnyKey(pubKeys, input, sigBytes) {
		return fmt.Errorf("verify upgrade_cancel: signature mismatch: %w", ErrInvalidSignature)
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
