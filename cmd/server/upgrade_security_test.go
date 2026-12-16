package main

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OOKAMISAMA/APIS/scripts"
)

// TestSecurityRegression_F13_UpgradeOnlyScriptAndRelayRedline verifies the
// install-agent.sh --upgrade-only security invariants and POSIX/Bash shell syntax.
func TestSecurityRegression_F13_UpgradeOnlyScriptAndRelayRedline(t *testing.T) {
	raw := string(scripts.InstallAgentScript)
	if strings.Contains(raw, "\r\n") {
		t.Fatal("scripts/install-agent.sh must use LF line endings (found CRLF)")
	}

	required := []string{
		"--upgrade-only",
		"do_upgrade_only()",
		"download_and_verify_binary",
		"probe_existing_binary_attrs",
		`--version`,
		"HAS_SYSTEMD_UNIT",
		"STAGE_BIN=",
	}
	for _, want := range required {
		if !strings.Contains(raw, want) {
			t.Errorf("scripts/install-agent.sh missing required --upgrade-only snippet %q", want)
		}
	}

	// Verify inside do_upgrade_only that --version preflight runs strictly BEFORE systemctl stop,
	// and that do_upgrade_only never writes to CONFIG_PATH or SERVICE_PATH.
	startIdx := strings.Index(raw, "do_upgrade_only() {")
	endIdx := strings.Index(raw, "\ndo_install() {")
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatalf("failed to locate do_upgrade_only() block")
	}
	body := raw[startIdx:endIdx]

	verifyIdx := strings.Index(body, "download_and_verify_binary")
	preflightIdx := strings.Index(body, `"${TMP_DIR}/${BIN_NAME}" --version`)
	stopIdx := strings.Index(body, "systemctl stop")
	if verifyIdx < 0 || preflightIdx < 0 || stopIdx < 0 {
		t.Fatalf("do_upgrade_only missing verify/preflight/stop sequence (verify=%d preflight=%d stop=%d)", verifyIdx, preflightIdx, stopIdx)
	}
	if !(verifyIdx < preflightIdx && preflightIdx < stopIdx) {
		t.Fatalf("do_upgrade_only MUST run signature verification (%d) and --version preflight (%d) strictly before systemctl stop (%d)", verifyIdx, preflightIdx, stopIdx)
	}

	// Never touch config.yaml or systemd unit file inside do_upgrade_only.
	for _, forbidden := range []string{
		`> "$CONFIG_PATH"`,
		`> "$SERVICE_PATH"`,
		`cat > "$SERVICE_PATH"`,
		`/api/v1/agent/register`,
		`rm -f "$CONFIG_PATH"`,
		`install -m 0600`,
		`chown "${RUN_USER}`,
		`chown 0:0 "$CONFIG_DIR"`,
		`systemctl daemon-reload`,
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("do_upgrade_only must preserve existing config/unit (found %q)", forbidden)
		}
	}

	// Deterministic pure-Go POSIX sh + Bash AST syntax check (works on Windows/Linux/macOS).
	for _, tc := range []struct {
		name    string
		variant syntax.LangVariant
	}{
		{name: "POSIX", variant: syntax.LangPOSIX},
		{name: "Bash", variant: syntax.LangBash},
	} {
		parser := syntax.NewParser(syntax.Variant(tc.variant))
		if _, err := parser.Parse(strings.NewReader(raw), "scripts/install-agent.sh"); err != nil {
			t.Fatalf("%s syntax parse of scripts/install-agent.sh failed: %v", tc.name, err)
		}
	}

	// On POSIX hosts, also verify with native sh -n / bash -n if present.
	if runtime.GOOS != "windows" {
		for _, shell := range []string{"sh", "bash"} {
			if shellPath, err := exec.LookPath(shell); err == nil {
				cmd := exec.Command(shellPath, "-n")
				cmd.Stdin = strings.NewReader(raw)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s -n scripts/install-agent.sh failed: %v\n%s", shell, err, string(out))
				}
			}
		}
	}
}
