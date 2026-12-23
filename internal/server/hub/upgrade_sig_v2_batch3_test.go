package hub_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
)

func TestBatch3_SEC16_DispatchUpgradeNegotiatesV2AndLogsV1Fallback(t *testing.T) {
	st := openTestStore(t)
	seedNode(t, st, "node-v2", "sec-v2-123456", protocol.ConnectModeDirect, "", "")
	seedNode(t, st, "node-v1", "sec-v1-123456", protocol.ConnectModeDirect, "", "")

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	h, ts := startTestHubServer(t, st, hub.Config{
		AuthTimeout: 2 * time.Second,
		Logger:      logger,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Connect v2 Agent (advertises CapUpgradeSigV2).
	wsV2, _ := dialAndAuthWS(t, ctx, wsURL(ts), "node-v2", "sec-v2-123456", protocol.AgentMeta{
		AgentVersion: "1.6.1",
		OS:           "linux",
		Arch:         "amd64",
		ConnectMode:  protocol.ConnectModeDirect,
		Capabilities: []string{protocol.CapSelfUpdateV1, protocol.CapUpgradeSigV2},
	})
	defer wsV2.CloseNow()

	// Connect legacy v1.6.0 Agent (does NOT advertise CapUpgradeSigV2).
	wsV1, _ := dialAndAuthWS(t, ctx, wsURL(ts), "node-v1", "sec-v1-123456", protocol.AgentMeta{
		AgentVersion: "1.6.0",
		OS:           "linux",
		Arch:         "amd64",
		ConnectMode:  protocol.ConnectModeDirect,
		Capabilities: []string{protocol.CapSelfUpdateV1},
	})
	defer wsV1.CloseNow()

	baseReq := func(id string) protocol.UpgradeReqPayload {
		return protocol.UpgradeReqPayload{
			UpgradeID:       id,
			TargetVersion:   "1.7.0",
			TargetOS:        "linux",
			TargetArch:      "amd64",
			SHA256:          strings.Repeat("a", 64),
			FileSize:        4096,
			BusyPolicy:      protocol.UpgradeBusyPolicyDrain,
			DrainTimeoutSec: 180,
		}
	}

	pubKeys := []ed25519.PublicKey{h.ServerPublicKey()}

	// 1. Dispatch to v2 Agent -> MUST be signed with apis-upgrade-v2 (covering BusyPolicy & DrainTimeoutSec).
	if err := h.DispatchUpgrade(ctx, "node-v2", baseReq("upg_v2_test")); err != nil {
		t.Fatalf("DispatchUpgrade(node-v2): %v", err)
	}
	_, rawV2, err := wsV2.Read(ctx)
	if err != nil {
		t.Fatalf("read wsV2: %v", err)
	}
	envV2, err := protocol.UnmarshalEnvelope(rawV2)
	if err != nil || envV2.Type != protocol.TypeUpgradeReq {
		t.Fatalf("unexpected v2 envelope: %v err=%v", envV2, err)
	}
	var gotV2 protocol.UpgradeReqPayload
	if err := envV2.DecodePayload(&gotV2); err != nil {
		t.Fatalf("decode v2 payload: %v", err)
	}
	if err := protocol.VerifyUpgradeReq(pubKeys, "node-v2", gotV2); err != nil {
		t.Fatalf("v2 agent UPGRADE_REQ failed v2 verification: %v", err)
	}
	tampered := gotV2
	tampered.BusyPolicy = protocol.UpgradeBusyPolicyReject
	if err := protocol.VerifyUpgradeReq(pubKeys, "node-v2", tampered); !errors.Is(err, protocol.ErrInvalidSignature) {
		t.Fatalf("SECURITY FAILURE (SEC-16): tampered BusyPolicy passed v2 verification: %v", err)
	}

	// 2. Dispatch to legacy v1.6.0 Agent -> falls back to apis-upgrade-v1 with WARN log so v1.6.0 can self-upgrade.
	if err := h.DispatchUpgrade(ctx, "node-v1", baseReq("upg_v1_test")); err != nil {
		t.Fatalf("DispatchUpgrade(node-v1): %v", err)
	}
	_, rawV1, err := wsV1.Read(ctx)
	if err != nil {
		t.Fatalf("read wsV1: %v", err)
	}
	envV1, err := protocol.UnmarshalEnvelope(rawV1)
	if err != nil || envV1.Type != protocol.TypeUpgradeReq {
		t.Fatalf("unexpected v1 envelope: %v err=%v", envV1, err)
	}
	var gotV1 protocol.UpgradeReqPayload
	if err := envV1.DecodePayload(&gotV1); err != nil {
		t.Fatalf("decode v1 payload: %v", err)
	}
	if err := protocol.VerifyUpgradeReqV1(pubKeys, "node-v1", gotV1); err != nil {
		t.Fatalf("legacy v1 agent UPGRADE_REQ failed v1 verification: %v", err)
	}
	if err := protocol.VerifyUpgradeReq(pubKeys, "node-v1", gotV1); !errors.Is(err, protocol.ErrInvalidSignature) {
		t.Fatalf("v1 fallback signature must NOT verify as v2: %v", err)
	}
	if !strings.Contains(logBuf.String(), "upgrade_req_legacy_v1_sig_fallback") {
		t.Fatalf("expected warning audit log for v1 fallback, got logs:\n%s", logBuf.String())
	}
}

func TestBatch4_R16_StrictModeDisablesLegacyV1Fallback(t *testing.T) {
	st := openTestStore(t)
	seedNode(t, st, "node-v2-strict", "sec-v2-strict-1234", protocol.ConnectModeDirect, "", "")
	seedNode(t, st, "node-v1-strict", "sec-v1-strict-1234", protocol.ConnectModeDirect, "", "")

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	h, ts := startTestHubServer(t, st, hub.Config{
		AuthTimeout:               2 * time.Second,
		DisableLegacyUpgradeSigV1: true,
		Logger:                    logger,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsV2, _ := dialAndAuthWS(t, ctx, wsURL(ts), "node-v2-strict", "sec-v2-strict-1234", protocol.AgentMeta{
		AgentVersion: "1.6.1",
		OS:           "linux",
		Arch:         "amd64",
		ConnectMode:  protocol.ConnectModeDirect,
		Capabilities: []string{protocol.CapSelfUpdateV1, protocol.CapUpgradeSigV2},
	})
	defer wsV2.CloseNow()

	wsV1, _ := dialAndAuthWS(t, ctx, wsURL(ts), "node-v1-strict", "sec-v1-strict-1234", protocol.AgentMeta{
		AgentVersion: "1.6.0",
		OS:           "linux",
		Arch:         "amd64",
		ConnectMode:  protocol.ConnectModeDirect,
		Capabilities: []string{protocol.CapSelfUpdateV1},
	})
	defer wsV1.CloseNow()

	req := protocol.UpgradeReqPayload{
		UpgradeID:       "upg_r16_strict",
		TargetVersion:   "1.7.0",
		TargetOS:        "linux",
		TargetArch:      "amd64",
		SHA256:          strings.Repeat("b", 64),
		FileSize:        4096,
		BusyPolicy:      protocol.UpgradeBusyPolicyDrain,
		DrainTimeoutSec: 180,
	}

	// Legacy v1 agent MUST be rejected when strict v2 mode is enabled.
	err := h.DispatchUpgrade(ctx, "node-v1-strict", req)
	if !errors.Is(err, hub.ErrLegacyUpgradeSigDisabled) {
		t.Fatalf("R-16 FAILURE: expected ErrLegacyUpgradeSigDisabled for legacy agent in strict mode, got %v", err)
	}
	if !strings.Contains(logBuf.String(), "upgrade_req_legacy_v1_sig_rejected") {
		t.Fatalf("R-16 FAILURE: expected audit rejection log, got:\n%s", logBuf.String())
	}

	// v2-capable agent MUST still succeed cleanly.
	req.UpgradeID = "upg_r16_v2_ok"
	if err := h.DispatchUpgrade(ctx, "node-v2-strict", req); err != nil {
		t.Fatalf("R-16 FAILURE: v2 agent dispatch failed in strict mode: %v", err)
	}
}

func TestBatch5_R16_DockerComposePassesThroughLegacyUpgradeSigFlag(t *testing.T) {
	t.Parallel()
	composePath := filepath.Join("..", "..", "..", "docker-compose.yml")
	raw, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatalf("read docker-compose.yml: %v", err)
	}
	want := "APIS_ALLOW_LEGACY_UPGRADE_SIG_V1: ${APIS_ALLOW_LEGACY_UPGRADE_SIG_V1:-true}"
	if !strings.Contains(string(raw), want) {
		t.Fatalf("R-16 FAILURE: docker-compose.yml does not pass through %q", want)
	}
}
