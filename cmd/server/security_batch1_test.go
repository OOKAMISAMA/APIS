package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OOKAMISAMA/APIS/scripts"
)

func TestBatch1_SEC08_InstallScriptPubkeyLiteralPrecedence(t *testing.T) {
	rawScript := string(scripts.InstallAgentScript)
	if strings.Contains(rawScript, "\r\n") {
		t.Fatal("scripts/install-agent.sh must use LF line endings")
	}

	// Static check: must support explicit --signing-pubkey-file and must NOT blindly run `[ -f "$key_input" ]` before Base64 check.
	if !strings.Contains(rawScript, "--signing-pubkey-file") {
		t.Errorf("scripts/install-agent.sh must expose dedicated --signing-pubkey-file parameter")
	}

	fnIdx := strings.Index(rawScript, "prepare_signing_pubkey_pem()")
	if fnIdx < 0 {
		t.Fatal("prepare_signing_pubkey_pem() not found")
	}
	fnEnd := strings.Index(rawScript[fnIdx:], "\nverify_sha256sums_signature()")
	if fnEnd < 0 {
		t.Fatal("end of prepare_signing_pubkey_pem() not found")
	}
	fnBody := rawScript[fnIdx : fnIdx+fnEnd]

	b64CheckIdx := strings.Index(fnBody, `^[A-Za-z0-9+/]{43}=$`)
	fileCheckIdx := strings.Index(fnBody, `[ -f "$key_input" ]`)
	if b64CheckIdx < 0 {
		t.Fatal("Base64 regex check missing from prepare_signing_pubkey_pem")
	}
	if fileCheckIdx >= 0 && fileCheckIdx < b64CheckIdx {
		t.Fatalf("SECURITY FAILURE (SEC-08): [ -f \"$key_input\" ] appears BEFORE Base64 literal check in prepare_signing_pubkey_pem")
	}

	// Dynamic shell check when POSIX sh is available: shadow built-in pubkey with a same-named file in cwd.
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Log("sh not available on PATH; skipping dynamic prepare_signing_pubkey_pem shadow test")
		return
	}
	tmpDir := t.TempDir()
	builtInKey := "XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340="
	attackerPEM := "-----BEGIN PUBLIC KEY-----\nATTACKER_SHADOW_KEY_PAYLOAD\n-----END PUBLIC KEY-----\n"
	if err := os.WriteFile(filepath.Join(tmpDir, builtInKey), []byte(attackerPEM), 0o644); err != nil {
		t.Fatalf("write shadow file: %v", err)
	}

	// Extract everything up to main invocation so we can source functions and invoke prepare_signing_pubkey_pem.
	scriptWithoutMain := strings.Replace(rawScript, "\nmain \"$@\"\n", "\n", 1)
	harness := scriptWithoutMain + "\nout_pem=\"$1\"\nprepare_signing_pubkey_pem \"$out_pem\"\n"
	harnessPath := filepath.Join(tmpDir, "harness.sh")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o700); err != nil {
		t.Fatalf("write harness: %v", err)
	}
	outPEMPath := filepath.Join(tmpDir, "out.pem")

	cmd := exec.Command(shPath, harnessPath, outPEMPath)
	cmd.Dir = tmpDir
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("prepare_signing_pubkey_pem harness failed: %v\noutput: %s", runErr, string(out))
	}
	gotPEM, err := os.ReadFile(outPEMPath)
	if err != nil {
		t.Fatalf("read out.pem: %v", err)
	}
	if bytes.Contains(gotPEM, []byte("ATTACKER_SHADOW_KEY_PAYLOAD")) {
		t.Fatalf("SECURITY FAILURE (SEC-08): cwd file named after built-in pubkey hijacked prepare_signing_pubkey_pem:\n%s", string(gotPEM))
	}
	wantLine := "MCowBQYDK2VwAyEA" + builtInKey
	if !bytes.Contains(gotPEM, []byte(wantLine)) {
		t.Fatalf("expected RFC 8410 SPKI PEM containing %q, got:\n%s", wantLine, string(gotPEM))
	}
}

func TestBatch1_SEC09_And_SEC01_InstallScriptUserModePermissionsAndWorkingDir(t *testing.T) {
	rawScript := string(scripts.InstallAgentScript)

	// 1. SEC-09: CONFIG_DIR must NEVER be chowned to RUN_USER.
	if strings.Contains(rawScript, `chown "${RUN_USER}:${RUN_GROUP}" "$CONFIG_DIR"`) {
		t.Fatal("SECURITY FAILURE (SEC-09): install-agent.sh still chowns CONFIG_DIR to RUN_USER")
	}

	// 2. SEC-09: Must keep root:<run-group> ownership with 0750 dir and 0640 config.yaml, and guard symlinks.
	requiredSec09 := []string{
		`[ -L "$CONFIG_DIR" ]`,
		`chown -h`,
		`0750`,
		`0640`,
		`0:${RUN_GROUP}`,
	}
	for _, want := range requiredSec09 {
		if !strings.Contains(rawScript, want) {
			t.Errorf("scripts/install-agent.sh missing required SEC-09 hardening snippet %q", want)
		}
	}

	// 3. SEC-01: Both systemd unit templates must set an explicit non-'/' WorkingDirectory.
	if strings.Count(rawScript, "WorkingDirectory=") < 2 {
		t.Fatalf("SECURITY FAILURE (SEC-01): expected WorkingDirectory= in both non-root and root systemd unit templates, found %d", strings.Count(rawScript, "WorkingDirectory="))
	}
	if strings.Contains(rawScript, "WorkingDirectory=/\n") {
		t.Fatal("SECURITY FAILURE (SEC-01): WorkingDirectory must not be '/'")
	}
}
