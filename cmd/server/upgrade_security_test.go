package main

import (
	"os"
	"os/exec"
	"path/filepath"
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

// TestSecurityRegression_F15_InstallScriptRelayOptions verifies static and real-shell
// security invariants for scripts/install-agent.sh --enable-relay / --relay-listen /
// --relay-max-connections options.
func TestSecurityRegression_F15_InstallScriptRelayOptions(t *testing.T) {
	raw := string(scripts.InstallAgentScript)
	if strings.Contains(raw, "\r\n") {
		t.Fatal("scripts/install-agent.sh must use LF line endings (found CRLF)")
	}

	requiredSnippets := []string{
		"--enable-relay",
		"--relay-listen",
		"--relay-max-connections",
		"validate_relay_options()",
		`\"relay_listen_addr\"`,
		"  enabled: true",
		"--check-config",
		"online node registration may have already succeeded",
	}
	for _, want := range requiredSnippets {
		if !strings.Contains(raw, want) {
			t.Errorf("scripts/install-agent.sh missing required relay snippet %q", want)
		}
	}

	// Ensure --relay-listen / --relay-max-connections validation runs in main()
	// BEFORE dispatching to do_install/do_upgrade_only/do_uninstall.
	trimmedScript := strings.TrimRight(raw, "\n")
	const mainInvocation = `main "$@"`
	if !strings.HasSuffix(trimmedScript, mainInvocation) {
		t.Fatalf("scripts/install-agent.sh must end with %q", mainInvocation)
	}
	libScript := strings.TrimSuffix(trimmedScript, mainInvocation) + "\n"
	tmpDir := t.TempDir()
	libPath := filepath.Join(tmpDir, "install-agent-lib.sh")
	if err := os.WriteFile(libPath, []byte(libScript), 0o600); err != nil {
		t.Fatalf("write install-agent-lib.sh: %v", err)
	}

	// Locate runnable native POSIX shells (probing `sh -c true` so sandboxed MSYS2
	// environments do not fail on kernel object restrictions).
	type shellCandidate struct {
		name string
		path string
	}
	var shells []shellCandidate
	seen := make(map[string]struct{})
	addShell := func(name, p string) {
		if p == "" {
			return
		}
		key := strings.ToLower(p)
		if _, ok := seen[key]; ok {
			return
		}
		if runtime.GOOS == "windows" && strings.Contains(key, `\system32\`) {
			return
		}
		if err := exec.Command(p, "-c", "true").Run(); err != nil {
			return
		}
		seen[key] = struct{}{}
		shells = append(shells, shellCandidate{name: name, path: p})
	}
	for _, name := range []string{"sh", "dash", "bash"} {
		if p, err := exec.LookPath(name); err == nil {
			addShell(name, p)
		}
		if runtime.GOOS == "windows" {
			cand := filepath.Join(`C:\Program Files\Git\usr\bin`, name+".exe")
			if _, err := os.Stat(cand); err == nil {
				addShell(name, cand)
			}
		}
	}

	// Pure-Go POSIX + Bash AST syntax verification of the extracted library script.
	for _, tc := range []struct {
		name    string
		variant syntax.LangVariant
	}{
		{name: "POSIX", variant: syntax.LangPOSIX},
		{name: "Bash", variant: syntax.LangBash},
	} {
		if _, err := syntax.NewParser(syntax.Variant(tc.variant)).Parse(strings.NewReader(libScript), "install-agent-lib.sh"); err != nil {
			t.Fatalf("%s syntax parse of install-agent-lib.sh failed: %v", tc.name, err)
		}
	}

	// Shell test driver: sources install-agent-lib.sh, runs parse_args + validate_relay_options.
	runShellCase := func(shellPath string, args []string) (string, error) {
		driver := `. "$1"; shift; parse_args "$@"; validate_relay_options`
		cmdArgs := append([]string{"-c", driver, "apis-test", filepath.ToSlash(libPath)}, args...)
		cmd := exec.Command(shellPath, cmdArgs...)
		shellDir := filepath.Dir(shellPath)
		cmd.Env = append(os.Environ(), "PATH="+shellDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	validCases := []struct {
		name     string
		args     []string
		wantWarn string
	}{
		{name: "no relay flags", args: []string{"--server", "https://apis.example.com", "--token", "tok"}},
		{name: "RFC1918 IPv4 default max conns", args: []string{"--enable-relay", "--relay-listen", "10.0.1.10:9443"}},
		{name: "RFC1918 172.16 + custom max conns", args: []string{"--enable-relay", "--relay-listen=172.16.5.2:9443", "--relay-max-connections=64"}},
		{name: "CGNAT 100.64 + boundary 1024", args: []string{"--enable-relay", "--relay-listen", "100.64.0.1:9443", "--relay-max-connections", "1024"}},
		{name: "IPv6 ULA", args: []string{"--enable-relay", "--relay-listen", "[fd00::10]:9443", "--relay-max-connections", "1"}},
		{name: "IPv6 link-local with zone", args: []string{"--enable-relay", "--relay-listen", "[fe80::1%eth0]:9443"}},
		{name: "IPv4 loopback warns", args: []string{"--enable-relay", "--relay-listen", "127.0.0.1:9443"}, wantWarn: "loopback"},
		{name: "IPv6 loopback warns", args: []string{"--enable-relay", "--relay-listen", "[::1]:9443"}, wantWarn: "loopback"},
	}

	invalidCases := []struct {
		name string
		args []string
	}{
		{name: "enable-relay without listen", args: []string{"--enable-relay"}},
		{name: "relay-listen without enable-relay", args: []string{"--relay-listen", "10.0.1.10:9443"}},
		{name: "relay-max-connections without enable-relay", args: []string{"--relay-max-connections", "64"}},
		{name: "upgrade-only with enable-relay", args: []string{"--upgrade-only", "--enable-relay", "--relay-listen", "10.0.1.10:9443"}},
		{name: "uninstall with relay-listen", args: []string{"--uninstall", "--relay-listen", "10.0.1.10:9443"}},
		{name: "wildcard 0.0.0.0", args: []string{"--enable-relay", "--relay-listen", "0.0.0.0:9443"}},
		{name: "wildcard IPv6 ::", args: []string{"--enable-relay", "--relay-listen", "[::]:9443"}},
		{name: "wildcard mapped ::ffff:0.0.0.0", args: []string{"--enable-relay", "--relay-listen", "[::ffff:0.0.0.0]:9443"}},
		{name: "public IPv4 8.8.8.8", args: []string{"--enable-relay", "--relay-listen", "8.8.8.8:9443"}},
		{name: "non-CGNAT 100.63.0.1", args: []string{"--enable-relay", "--relay-listen", "100.63.0.1:9443"}},
		{name: "multicast 224.0.0.1", args: []string{"--enable-relay", "--relay-listen", "224.0.0.1:9443"}},
		{name: "broadcast 255.255.255.255", args: []string{"--enable-relay", "--relay-listen", "255.255.255.255:9443"}},
		{name: "hostname", args: []string{"--enable-relay", "--relay-listen", "gw.local:9443"}},
		{name: "port zero", args: []string{"--enable-relay", "--relay-listen", "10.0.1.10:0"}},
		{name: "port leading zero", args: []string{"--enable-relay", "--relay-listen", "10.0.1.10:09443"}},
		{name: "port overflow", args: []string{"--enable-relay", "--relay-listen", "10.0.1.10:65536"}},
		{name: "newline injection in listen", args: []string{"--enable-relay", "--relay-listen", "10.0.1.10:9443\nevil: true"}},
		{name: "max-conns zero", args: []string{"--enable-relay", "--relay-listen", "10.0.1.10:9443", "--relay-max-connections", "0"}},
		{name: "max-conns 1025", args: []string{"--enable-relay", "--relay-listen", "10.0.1.10:9443", "--relay-max-connections", "1025"}},
		{name: "max-conns leading zero", args: []string{"--enable-relay", "--relay-listen", "10.0.1.10:9443", "--relay-max-connections", "032"}},
		{name: "max-conns newline bypass", args: []string{"--enable-relay", "--relay-listen", "10.0.1.10:9443", "--relay-max-connections", "32\n99"}},
		{name: "max-conns huge overflow", args: []string{"--enable-relay", "--relay-listen", "10.0.1.10:9443", "--relay-max-connections", "999999999999999999999"}},
	}

	if len(shells) == 0 {
		t.Log("native POSIX sh/dash/bash not runnable in current environment; static + mvdan.cc/sh AST checks verified")
		return
	}

	for _, sh := range shells {
		sh := sh
		t.Run("native-"+sh.name, func(t *testing.T) {
			for _, tc := range validCases {
				out, err := runShellCase(sh.path, tc.args)
				if err != nil {
					t.Errorf("valid case %q failed under %s: %v\noutput: %s", tc.name, sh.name, err, out)
					continue
				}
				if tc.wantWarn != "" && !strings.Contains(strings.ToLower(out), tc.wantWarn) {
					t.Errorf("valid case %q expected warning containing %q under %s, got: %s", tc.name, tc.wantWarn, sh.name, out)
				}
			}
			for _, tc := range invalidCases {
				out, err := runShellCase(sh.path, tc.args)
				if err == nil {
					t.Errorf("invalid case %q unexpectedly succeeded under %s\noutput: %s", tc.name, sh.name, out)
				}
			}
		})
	}
}
