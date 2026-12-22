package protocol

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func sampleUpgradeReq() UpgradeReqPayload {
	manifest := `{"schema_version":1,"version":"1.2.0","assets":[{"os":"linux","arch":"amd64","filename":"apis-agent-linux-amd64","size_bytes":1024,"sha256":"` + strings.Repeat("a", 64) + `"}]}`
	sums := strings.Repeat("a", 64) + "  apis-agent-linux-amd64\n"
	sigB64 := base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
	return UpgradeReqPayload{
		UpgradeID:           "upg_01abc123",
		TargetVersion:       "1.2.0",
		TargetOS:            "linux",
		TargetArch:          "amd64",
		SHA256:              strings.Repeat("a", 64),
		FileSize:            1024,
		DownloadPath:        ExpectedUpgradeDownloadPath("upg_01abc123"),
		BusyPolicy:          UpgradeBusyPolicyReject,
		DrainTimeoutSec:     120,
		AllowDowngrade:      false,
		ReleaseManifestText: manifest,
		ReleaseSumsText:     sums,
		ReleaseSumsSigB64:   sigB64,
		IssuedAt:            1765794000000,
		ExpiresAt:           1765794900000,
		Nonce:               strings.Repeat("ab", 32),
	}
}

func TestBuildUpgradeReqSigningInput_ExactCanonicalFormat(t *testing.T) {
	req := sampleUpgradeReq()
	got, err := BuildUpgradeReqSigningInput("node_01", req)
	if err != nil {
		t.Fatalf("BuildUpgradeReqSigningInput: %v", err)
	}

	mSum := sha256.Sum256([]byte(req.ReleaseManifestText))
	sSum := sha256.Sum256([]byte(req.ReleaseSumsText))
	want := strings.Join([]string{
		DomainUpgradeReqV2,
		"node_01",
		"upg_01abc123",
		"1765794000000",
		"1765794900000",
		strings.Repeat("ab", 32),
		"1.2.0",
		"linux",
		"amd64",
		strings.Repeat("a", 64),
		"1024",
		"/api/v1/agent/upgrades/upg_01abc123/binary",
		"0",
		hex.EncodeToString(mSum[:]),
		hex.EncodeToString(sSum[:]),
		req.ReleaseSumsSigB64,
		"reject",
		"120",
	}, "|")
	if string(got) != want {
		t.Fatalf("canonical v2 input mismatch:\ngot:  %s\nwant: %s", string(got), want)
	}

	gotV1, err := BuildUpgradeReqSigningInputV1("node_01", req)
	if err != nil {
		t.Fatalf("BuildUpgradeReqSigningInputV1: %v", err)
	}
	if !strings.HasPrefix(string(gotV1), DomainUpgradeReqV1+"|") {
		t.Fatalf("expected v1 prefix, got %q", string(gotV1))
	}
}

func TestSignAndVerifyUpgradeReq_TamperAndDualKeyRotation(t *testing.T) {
	pub1, priv1 := generateTestEd25519Key(t)
	pub2, priv2 := generateTestEd25519Key(t)
	pub3, _ := generateTestEd25519Key(t)

	req := sampleUpgradeReq()
	sig, err := SignUpgradeReq(priv1, "node_01", req)
	if err != nil {
		t.Fatalf("SignUpgradeReq: %v", err)
	}
	req.ServerSig = sig

	if err := VerifyUpgradeReq([]ed25519.PublicKey{pub2, pub1}, "node_01", req); err != nil {
		t.Fatalf("VerifyUpgradeReq with dual key rotation: %v", err)
	}
	if err := VerifyUpgradeReq([]ed25519.PublicKey{pub3}, "node_01", req); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("VerifyUpgradeReq with wrong key = %v, want ErrInvalidSignature", err)
	}
	if err := VerifyUpgradeReq([]ed25519.PublicKey{pub1}, "node_02", req); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("VerifyUpgradeReq cross-node = %v, want ErrInvalidSignature", err)
	}

	// Verify signing works with empty offline bundle (server_only mode) too.
	unsignedReq := sampleUpgradeReq()
	unsignedReq.ReleaseManifestText = ""
	unsignedReq.ReleaseSumsText = ""
	unsignedReq.ReleaseSumsSigB64 = ""
	unsignedSig, err := SignUpgradeReq(priv2, "node_01", unsignedReq)
	if err != nil {
		t.Fatalf("SignUpgradeReq(unsigned bundle): %v", err)
	}
	unsignedReq.ServerSig = unsignedSig
	if err := VerifyUpgradeReq([]ed25519.PublicKey{pub2}, "node_01", unsignedReq); err != nil {
		t.Fatalf("VerifyUpgradeReq(unsigned bundle): %v", err)
	}

	// Tampering any signed field MUST fail verification.
	tamperCases := []struct {
		name   string
		mutate func(*UpgradeReqPayload)
	}{
		{"upgrade_id", func(r *UpgradeReqPayload) {
			r.UpgradeID = "upg_tampered"
			r.DownloadPath = ExpectedUpgradeDownloadPath("upg_tampered")
		}},
		{"target_version", func(r *UpgradeReqPayload) { r.TargetVersion = "1.2.1" }},
		{"target_os", func(r *UpgradeReqPayload) { r.TargetOS = "darwin" }},
		{"target_arch", func(r *UpgradeReqPayload) { r.TargetArch = "arm64" }},
		{"sha256", func(r *UpgradeReqPayload) { r.SHA256 = strings.Repeat("b", 64) }},
		{"file_size", func(r *UpgradeReqPayload) { r.FileSize = 2048 }},
		{"download_path", func(r *UpgradeReqPayload) { r.DownloadPath = "https://evil.test/bin" }},
		{"allow_downgrade", func(r *UpgradeReqPayload) { r.AllowDowngrade = true }},
		{"issued_at", func(r *UpgradeReqPayload) { r.IssuedAt++ }},
		{"expires_at", func(r *UpgradeReqPayload) { r.ExpiresAt-- }},
		{"nonce", func(r *UpgradeReqPayload) { r.Nonce = strings.Repeat("cd", 32) }},
		{"release_manifest_text", func(r *UpgradeReqPayload) { r.ReleaseManifestText += " " }},
		{"release_sums_text", func(r *UpgradeReqPayload) { r.ReleaseSumsText += "\n" }},
		{"release_sums_sig_b64", func(r *UpgradeReqPayload) { r.ReleaseSumsSigB64 = "" }},
		{"busy_policy", func(r *UpgradeReqPayload) { r.BusyPolicy = UpgradeBusyPolicyDrain }},
		{"drain_timeout_sec", func(r *UpgradeReqPayload) { r.DrainTimeoutSec = 300 }},
	}
	for _, tc := range tamperCases {
		t.Run("tamper_"+tc.name, func(t *testing.T) {
			mut := req
			tc.mutate(&mut)
			if err := VerifyUpgradeReq([]ed25519.PublicKey{pub1}, "node_01", mut); !errors.Is(err, ErrInvalidSignature) {
				t.Fatalf("tampering %s should fail with ErrInvalidSignature, got %v", tc.name, err)
			}
		})
	}

	// Domain separation: a legacy v1 signature MUST NEVER verify under v2 VerifyUpgradeReq.
	v1Sig, err := SignUpgradeReqV1(priv1, "node_01", req)
	if err != nil {
		t.Fatalf("SignUpgradeReqV1: %v", err)
	}
	v1Req := req
	v1Req.ServerSig = v1Sig
	if err := VerifyUpgradeReq([]ed25519.PublicKey{pub1}, "node_01", v1Req); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("SECURITY FAILURE (SEC-16): v1 signature accepted by v2 VerifyUpgradeReq: %v", err)
	}
	if err := VerifyUpgradeReqV1([]ed25519.PublicKey{pub1}, "node_01", v1Req); err != nil {
		t.Fatalf("VerifyUpgradeReqV1 failed on valid v1 signature: %v", err)
	}
}

func TestBuildUpgradeReqSigningInput_ValidationCaps(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*UpgradeReqPayload)
	}{
		{"manifest_too_large", func(r *UpgradeReqPayload) { r.ReleaseManifestText = strings.Repeat("x", MaxReleaseManifestBytes+1) }},
		{"sums_too_large", func(r *UpgradeReqPayload) { r.ReleaseSumsText = strings.Repeat("x", MaxReleaseSumsBytes+1) }},
		{"manifest_nul", func(r *UpgradeReqPayload) { r.ReleaseManifestText = "abc\x00def" }},
		{"sums_nul", func(r *UpgradeReqPayload) { r.ReleaseSumsText = "abc\x00def" }},
		{"expiry_exceeds_15m", func(r *UpgradeReqPayload) { r.ExpiresAt = r.IssuedAt + int64(MaxUpgradeExpireSec)*1000 + 1 }},
		{"expiry_not_after_issued", func(r *UpgradeReqPayload) { r.ExpiresAt = r.IssuedAt }},
		{"file_size_zero", func(r *UpgradeReqPayload) { r.FileSize = 0 }},
		{"file_size_exceeds_cap", func(r *UpgradeReqPayload) { r.FileSize = MaxUpgradeBinaryBytes + 1 }},
		{"uppercase_sha256", func(r *UpgradeReqPayload) { r.SHA256 = strings.Repeat("A", 64) }},
		{"traversal_upgrade_id", func(r *UpgradeReqPayload) {
			r.UpgradeID = "../etc"
			r.DownloadPath = ExpectedUpgradeDownloadPath("../etc")
		}},
		{"external_download_path", func(r *UpgradeReqPayload) { r.DownloadPath = "https://evil.test/api/v1/agent/upgrades/upg_01abc123/binary" }},
		{"query_download_path", func(r *UpgradeReqPayload) { r.DownloadPath = ExpectedUpgradeDownloadPath(r.UpgradeID) + "?x=1" }},
		{"invalid_busy_policy", func(r *UpgradeReqPayload) { r.BusyPolicy = "force_now" }},
		{"negative_drain_timeout", func(r *UpgradeReqPayload) { r.DrainTimeoutSec = -1 }},
		{"excessive_drain_timeout", func(r *UpgradeReqPayload) { r.DrainTimeoutSec = MaxUpgradeDrainSec + 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := sampleUpgradeReq()
			tc.mutate(&req)
			if _, err := BuildUpgradeReqSigningInput("node_01", req); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestSignAndVerifyUpgradeCancel_AndCrossDomainIsolation(t *testing.T) {
	pub, priv := generateTestEd25519Key(t)

	cancelReq := UpgradeCancelPayload{
		UpgradeID: "upg_01abc123",
		IssuedAt:  1765794000000,
		Nonce:     strings.Repeat("ef", 32),
	}
	sig, err := SignUpgradeCancel(priv, "node_01", cancelReq)
	if err != nil {
		t.Fatalf("SignUpgradeCancel: %v", err)
	}
	cancelReq.ServerSig = sig

	if err := VerifyUpgradeCancel([]ed25519.PublicKey{pub}, "node_01", cancelReq); err != nil {
		t.Fatalf("VerifyUpgradeCancel: %v", err)
	}
	if err := VerifyUpgradeCancel([]ed25519.PublicKey{pub}, "node_02", cancelReq); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("cross-node cancel = %v, want ErrInvalidSignature", err)
	}

	// Cross-domain isolation: an EXEC_CANCEL signature for the exact same ID/ts/nonce MUST NOT verify as UPGRADE_CANCEL.
	execCancel := ExecCancelPayload{
		TaskID:   cancelReq.UpgradeID,
		IssuedAt: cancelReq.IssuedAt,
		Nonce:    cancelReq.Nonce,
	}
	execSig, err := SignExecCancel(priv, "node_01", execCancel)
	if err != nil {
		t.Fatalf("SignExecCancel: %v", err)
	}
	crossDomain := cancelReq
	crossDomain.ServerSig = execSig
	if err := VerifyUpgradeCancel([]ed25519.PublicKey{pub}, "node_01", crossDomain); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("EXEC_CANCEL sig accepted as UPGRADE_CANCEL: got %v", err)
	}
}

func TestUpgradeMessageTypesAndStagesValid(t *testing.T) {
	for _, mt := range []MessageType{TypeUpgradeReq, TypeUpgradeCancel, TypeUpgradeStatus} {
		if !mt.Valid() {
			t.Fatalf("MessageType %q should be valid", mt)
		}
	}
	for _, st := range []UpgradeStage{
		UpgradeStageDownloading, UpgradeStageVerifying, UpgradeStageApplying,
		UpgradeStageRestarting, UpgradeStageFailed, UpgradeStageCanceled, UpgradeStageRolledBack,
	} {
		if !st.Valid() {
			t.Fatalf("UpgradeStage %q should be valid", st)
		}
	}
	if UpgradeStage("unknown").Valid() {
		t.Fatal("unknown UpgradeStage should be invalid")
	}
}
