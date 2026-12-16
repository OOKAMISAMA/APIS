package client

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

func genUpgradeTestKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	b64, err := protocol.EncodeServerPublicKey(pub)
	if err != nil {
		t.Fatalf("encode pubkey: %v", err)
	}
	return pub, priv, b64
}

func makeSignedUpgradeReq(t *testing.T, priv ed25519.PrivateKey, nodeID, upgradeID string, now time.Time) protocol.UpgradeReqPayload {
	t.Helper()
	nonce, err := protocol.GenerateNonceHex()
	if err != nil {
		t.Fatalf("GenerateNonceHex: %v", err)
	}
	req := protocol.UpgradeReqPayload{
		UpgradeID:           upgradeID,
		TargetVersion:       "1.2.0",
		TargetOS:            "linux",
		TargetArch:          "amd64",
		SHA256:              strings.Repeat("a", 64),
		FileSize:            1024,
		DownloadPath:        protocol.ExpectedUpgradeDownloadPath(upgradeID),
		ReleaseManifestText: `{"schema_version":1,"version":"1.2.0","assets":[{"os":"linux","arch":"amd64","filename":"apis-agent-linux-amd64","size_bytes":1024,"sha256":"` + strings.Repeat("a", 64) + `"}]}`,
		ReleaseSumsText:     strings.Repeat("a", 64) + "  apis-agent-linux-amd64\n",
		ReleaseSumsSigB64:   base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)),
		IssuedAt:            now.UnixMilli(),
		ExpiresAt:           now.Add(10 * time.Minute).UnixMilli(),
		Nonce:               nonce,
	}
	if priv != nil {
		sig, err := protocol.SignUpgradeReq(priv, nodeID, req)
		if err != nil {
			t.Fatalf("SignUpgradeReq: %v", err)
		}
		req.ServerSig = sig
	}
	return req
}

// TestSecurityRegression_F08_UpgradeSignatureAndAntiReplay verifies Audit F-08:
// forged/missing Ed25519 signatures, tampered fields, expired tickets, cross-node
// signatures, replayed (upgrade_id, nonce), and namespace isolation between
// EXEC_REQ / UPGRADE_REQ / UPGRADE_CANCEL.
func TestSecurityRegression_F08_UpgradeSignatureAndAntiReplay(t *testing.T) {
	_, priv, pubB64 := genUpgradeTestKey(t)
	_, roguePriv, _ := genUpgradeTestKey(t)

	fixedNow := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	var dispatched atomic.Int32
	var cancelDispatched atomic.Int32

	cli, err := New(Config{
		ServerURL:              "https://apis.example.test/api/v1/agent/ws",
		NodeID:                 "node_target",
		NodeSecret:             "secret-value-for-f08",
		ServerPublicKeys:       []string{pubB64},
		Now:                    func() time.Time { return fixedNow },
		OnUpgradeReq:           func(context.Context, protocol.UpgradeReqPayload) { dispatched.Add(1) },
		OnUpgradeCancel:        func(context.Context, protocol.UpgradeCancelPayload) { cancelDispatched.Add(1) },
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}

	// 1. Valid signed UPGRADE_REQ passes.
	validReq := makeSignedUpgradeReq(t, priv, "node_target", "upg_01", fixedNow)
	if err := cli.verifyUpgradeReq("m1", validReq); err != nil {
		t.Fatalf("valid UPGRADE_REQ rejected: %v", err)
	}

	// 2. Replay of exact same (upgrade_id, nonce) MUST be rejected.
	if err := cli.verifyUpgradeReq("m2", validReq); !errors.Is(err, ErrUpgradeReplayDetected) {
		t.Fatalf("replayed UPGRADE_REQ = %v, want ErrUpgradeReplayDetected", err)
	}

	// 3. Namespace isolation: UPGRADE_CANCEL with same upgrade_id & nonce succeeds once, then replays fail.
	cancelReq := protocol.UpgradeCancelPayload{
		UpgradeID: "upg_01",
		IssuedAt:  fixedNow.UnixMilli(),
		Nonce:     validReq.Nonce,
	}
	cancelSig, err := protocol.SignUpgradeCancel(priv, "node_target", cancelReq)
	if err != nil {
		t.Fatalf("SignUpgradeCancel: %v", err)
	}
	cancelReq.ServerSig = cancelSig
	if err := cli.verifyUpgradeCancel("m3", cancelReq); err != nil {
		t.Fatalf("valid UPGRADE_CANCEL rejected despite distinct namespace: %v", err)
	}
	if err := cli.verifyUpgradeCancel("m4", cancelReq); !errors.Is(err, ErrUpgradeReplayDetected) {
		t.Fatalf("replayed UPGRADE_CANCEL = %v, want ErrUpgradeReplayDetected", err)
	}

	// 4. Forged / missing / cross-node / tampered / expired UPGRADE_REQ all rejected via dispatchInbound (0 callbacks).
	rogueReq := makeSignedUpgradeReq(t, roguePriv, "node_target", "upg_rogue", fixedNow)
	unsignedReq := makeSignedUpgradeReq(t, nil, "node_target", "upg_unsigned", fixedNow)
	crossNodeReq := makeSignedUpgradeReq(t, priv, "node_other", "upg_cross", fixedNow)
	tamperedSHA := makeSignedUpgradeReq(t, priv, "node_target", "upg_tamper", fixedNow)
	tamperedSHA.SHA256 = strings.Repeat("f", 64)
	expiredReq := makeSignedUpgradeReq(t, priv, "node_target", "upg_expired", fixedNow.Add(-5*time.Minute))
	expiredReq.ExpiresAt = fixedNow.Add(-1 * time.Second).UnixMilli()
	if sig, serr := protocol.SignUpgradeReq(priv, "node_target", expiredReq); serr == nil {
		expiredReq.ServerSig = sig
	}

	for _, bad := range []protocol.UpgradeReqPayload{rogueReq, unsignedReq, crossNodeReq, tamperedSHA, expiredReq} {
		env, err := protocol.NewEnvelope("msg_bad", protocol.TypeUpgradeReq, fixedNow.UnixMilli(), bad)
		if err != nil {
			t.Fatalf("NewEnvelope: %v", err)
		}
		cli.dispatchInbound(context.Background(), env)
	}
	time.Sleep(30 * time.Millisecond)
	if dispatched.Load() != 0 {
		t.Fatalf("rejected UPGRADE_REQs triggered %d callbacks, want 0", dispatched.Load())
	}
}

func TestDoSignedAgentGET_HardeningAndRedirectBlock(t *testing.T) {
	_, _, pubB64 := genUpgradeTestKey(t)

	var redirectTargetHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	var capturedHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedHeaders = r.Header.Clone()
		if r.URL.Path == "/api/v1/agent/upgrades/upg_redir/binary" {
			http.Redirect(w, r, evilSrv.URL+"/steal", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("binary-data"))
	}))
	defer srv.Close()

	cli, err := New(Config{
		ServerURL:              srv.URL + "/api/v1/agent/ws",
		NodeID:                 "node_dl",
		NodeSecret:             "secret-dl",
		ServerPublicKeys:       []string{pubB64},
		AllowInsecureTransport: true,
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}

	// Valid relative download path sends HMAC headers and succeeds.
	resp, err := cli.DoSignedAgentGET(context.Background(), "/api/v1/agent/upgrades/upg_ok/binary")
	if err != nil {
		t.Fatalf("DoSignedAgentGET(valid): %v", err)
	}
	_ = resp.Body.Close()
	if capturedHeaders.Get(protocol.HeaderNodeID) != "node_dl" ||
		capturedHeaders.Get(protocol.HeaderSignature) == "" ||
		capturedHeaders.Get(protocol.HeaderNonce) == "" {
		t.Fatalf("missing HMAC headers on DoSignedAgentGET: %+v", capturedHeaders)
	}

	// 302 redirect is strictly blocked with zero hits to redirect target.
	if resp, err := cli.DoSignedAgentGET(context.Background(), "/api/v1/agent/upgrades/upg_redir/binary"); !errors.Is(err, ErrRedirectBlocked) {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("expected ErrRedirectBlocked, got %v", err)
	}
	if redirectTargetHits.Load() != 0 {
		t.Fatalf("redirect target received %d hits, want 0", redirectTargetHits.Load())
	}

	// Disallowed relative paths (external URL, traversal, query) rejected before network.
	for _, bad := range []string{
		"https://evil.test/bin",
		"/downloads/apis-agent-linux-amd64",
		"/api/v1/agent/upgrades/../secret",
		"/api/v1/agent/upgrades/upg_1/binary?x=1",
	} {
		if resp, err := cli.DoSignedAgentGET(context.Background(), bad); !errors.Is(err, ErrInvalidDownloadPath) {
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Fatalf("path %q = %v, want ErrInvalidDownloadPath", bad, err)
		}
	}
}
