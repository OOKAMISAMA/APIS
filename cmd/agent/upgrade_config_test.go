package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/agent/updater"
	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

func TestParseAgentConfigYAML_UpgradeSectionAndValidation(t *testing.T) {
	raw := `
server:
  addr: "127.0.0.1:8443"
  url: "wss://127.0.0.1:8443/api/v1/agent/ws"

auth:
  node_id: "node_u1"
  node_secret: "secret_u1"
  server_public_key:
    - "` + buildinfo.ReleaseSigningPublicKey + `"

upgrade:
  enabled: false
  verify_release_signature: "server_only"
  release_public_key: "` + buildinfo.ReleaseSigningPublicKey + `"
  allow_downgrade: true
  state_dir: "/var/lib/apis-agent"
`
	cfg, err := parseAgentConfigYAML(raw)
	if err != nil {
		t.Fatalf("parseAgentConfigYAML: %v", err)
	}
	if cfg.Upgrade.EffectiveEnabled() {
		t.Fatal("expected upgrade.enabled=false")
	}
	if cfg.Upgrade.VerifyReleaseSignature != protocol.SelfUpdateVerifyServerOnly {
		t.Fatalf("verify_release_signature = %q", cfg.Upgrade.VerifyReleaseSignature)
	}
	if !cfg.Upgrade.AllowDowngrade || cfg.Upgrade.StateDir != "/var/lib/apis-agent" {
		t.Fatalf("unexpected upgrade config: %+v", cfg.Upgrade)
	}
	if err := cfg.Upgrade.Validate(); err != nil {
		t.Fatalf("Validate valid upgrade config: %v", err)
	}

	// Invalid verify_release_signature fails --check-config validation.
	badCfg := cfg.Upgrade
	badCfg.VerifyReleaseSignature = "none"
	if err := badCfg.Validate(); err == nil {
		t.Fatal("expected invalid verify_release_signature to fail validation")
	}

	// Invalid release_public_key fails validation.
	badKey := cfg.Upgrade
	badKey.ReleasePublicKey = "not-a-valid-ed25519-key"
	if err := badKey.Validate(); err == nil {
		t.Fatal("expected invalid release_public_key to fail validation")
	}
}

// TestSecurityRegression_F11_AgentCLIDisableAndEnvLockdown verifies CLI
// --disable-self-update and APIS_DISABLE_SELF_UPDATE one-way lockdown in cmd/agent.
func TestSecurityRegression_F11_AgentCLIDisableAndEnvLockdown(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "config.yaml")
	content := `
server:
  addr: "127.0.0.1:8443"
  url: "wss://127.0.0.1:8443/api/v1/agent/ws"
auth:
  node_id: "node_f11"
  node_secret: "secret_f11"
  server_public_key:
    - "` + buildinfo.ReleaseSigningPublicKey + `"
upgrade:
  enabled: false
`
	if err := os.WriteFile(cfgFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	// APIS_DISABLE_SELF_UPDATE=false MUST NEVER re-enable upgrade.enabled=false, even with --allow-env-override.
	t.Setenv(updater.EnvDisableSelfUpdate, "false")
	cfg, _, err := loadAgentConfig(cfgFile, true)
	if err != nil {
		t.Fatalf("loadAgentConfig: %v", err)
	}
	policy := cfg.Upgrade.ToUpdaterPolicy(false)
	if !policy.IsLocallyDisabled(nil) {
		t.Fatal("upgrade.enabled=false must stay disabled regardless of APIS_DISABLE_SELF_UPDATE=false or --allow-env-override")
	}

	// Default enabled config + --disable-self-update CLI flag -> disabled_by_config.
	defaultPolicy := (AgentUpgradeConfig{}).ToUpdaterPolicy(true)
	probe := updater.ProbeEnvironment(updater.ProbeConfig{Policy: defaultPolicy, ConfigPath: cfgFile})
	if probe.Capability.Supported || probe.Capability.Reason != updater.ProbeReasonDisabledByConfig {
		t.Fatalf("expected disabled_by_config for --disable-self-update, got %+v", probe.Capability)
	}

	// Default enabled config + APIS_DISABLE_SELF_UPDATE=true -> disabled_by_config.
	t.Setenv(updater.EnvDisableSelfUpdate, "true")
	envPolicy := (AgentUpgradeConfig{}).ToUpdaterPolicy(false)
	probe2 := updater.ProbeEnvironment(updater.ProbeConfig{Policy: envPolicy, ConfigPath: cfgFile})
	if probe2.Capability.Supported || probe2.Capability.Reason != updater.ProbeReasonDisabledByConfig {
		t.Fatalf("expected disabled_by_config for APIS_DISABLE_SELF_UPDATE=true, got %+v", probe2.Capability)
	}
}
