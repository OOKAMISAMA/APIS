package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OOKAMISAMA/APIS/scripts"
)

// TestSecurityRegression_F07_InstallScriptAndReleaseSignature verifies Audit
// F-02/F-03/F-07 & P2-2 hardening across cmd/server download routes,
// scripts/install-agent.sh static invariants, and RFC 8032/8410 Ed25519
// signature interoperability with OpenSSL pkeyutl.
func TestSecurityRegression_F07_InstallScriptAndReleaseSignature(t *testing.T) {
	t.Run("DownloadsAllowlistServesSHA256SUMSSigAndFallback", func(t *testing.T) {
		tmpDir := t.TempDir()
		sigContent := []byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA==\n")
		if err := os.WriteFile(filepath.Join(tmpDir, "SHA256SUMS.sig"), sigContent, 0o644); err != nil {
			t.Fatalf("write SHA256SUMS.sig: %v", err)
		}

		mux := http.NewServeMux()
		registerReleaseAssetRoutes(mux, []string{tmpDir}, "https://releases.example.com/apis/v1.0.0")

		req := httptest.NewRequest(http.MethodGet, "/downloads/SHA256SUMS.sig", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /downloads/SHA256SUMS.sig: got %d, want 200", rec.Code)
		}
		if rec.Body.String() != string(sigContent) {
			t.Fatalf("GET /downloads/SHA256SUMS.sig body mismatch: got %q", rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
			t.Fatalf("GET /downloads/SHA256SUMS.sig Content-Type = %q, want text/plain", ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Fatalf("GET /downloads/SHA256SUMS.sig Cache-Control = %q, want no-cache", cc)
		}

		// When absent locally, /downloads/SHA256SUMS.sig must 302-redirect to upstream release base URL.
		muxFallback := http.NewServeMux()
		registerReleaseAssetRoutes(muxFallback, []string{t.TempDir()}, "https://releases.example.com/apis/v1.0.0")
		req = httptest.NewRequest(http.MethodGet, "/downloads/SHA256SUMS.sig", nil)
		rec = httptest.NewRecorder()
		muxFallback.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("GET /downloads/SHA256SUMS.sig fallback: got %d, want 302", rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "https://releases.example.com/apis/v1.0.0/SHA256SUMS.sig" {
			t.Fatalf("unexpected fallback redirect location: %q", loc)
		}
	})

	t.Run("InstallScriptStaticSecurityInvariants", func(t *testing.T) {
		rawScript := string(scripts.InstallAgentScript)
		if strings.Contains(rawScript, "\r\n") {
			t.Fatal("scripts/install-agent.sh must use LF line endings (found CRLF)")
		}

		requiredSnippets := []string{
			"--allow-http",
			"--proto '=https'",
			"--proto-redir '=https'",
			"--tlsv1.2",
			"--user",
			"NoNewPrivileges=true",
			"PrivateTmp=true",
			"ProtectSystem=full",
			"RELEASE_SIGNING_PUBLIC_KEY=",
			"SHA256SUMS.sig",
			"MCowBQYDK2VwAyEA",
			"tr -d '\\r\\n'",
			"openssl base64 -d -A",
			"openssl pkeyutl -verify -rawin",
		}
		for _, want := range requiredSnippets {
			if !strings.Contains(rawScript, want) {
				t.Errorf("scripts/install-agent.sh missing required hardening snippet %q", want)
			}
		}

		// Verify signature check occurs strictly BEFORE downloading or installing the agent binary.
		sigVerifyIdx := strings.Index(rawScript, `verify_sha256sums_signature "${TMP_DIR}/SHA256SUMS" "${TMP_DIR}/SHA256SUMS.sig"`)
		binDownloadIdx := strings.Index(rawScript, `curl_fetch -fsSL "${DOWNLOAD_BASE}/${BIN_NAME}"`)
		binInstallIdx := strings.Index(rawScript, `install -m 0755 "${TMP_DIR}/${BIN_NAME}" "$BIN_PATH"`)
		if sigVerifyIdx < 0 || binDownloadIdx < 0 || binInstallIdx < 0 {
			t.Fatalf("could not locate expected install pipeline stages (sig=%d dl=%d inst=%d)", sigVerifyIdx, binDownloadIdx, binInstallIdx)
		}
		if !(sigVerifyIdx < binDownloadIdx && binDownloadIdx < binInstallIdx) {
			t.Fatalf("signature verification must precede binary download & install (sig=%d dl=%d inst=%d)", sigVerifyIdx, binDownloadIdx, binInstallIdx)
		}

		// Ensure no bare `curl ` command invocation exists outside curl_fetch().
		inCurlFetch := false
		for lineNo, line := range strings.Split(rawScript, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "curl_fetch()") {
				inCurlFetch = true
				continue
			}
			if inCurlFetch && trimmed == "}" {
				inCurlFetch = false
				continue
			}
			if strings.HasPrefix(trimmed, "#") || inCurlFetch {
				continue
			}
			if strings.HasPrefix(trimmed, "curl ") || strings.Contains(trimmed, "$(curl ") || strings.Contains(trimmed, "| curl ") {
				t.Errorf("line %d invokes bare curl outside curl_fetch(): %s", lineNo+1, trimmed)
			}
		}

		// Guard against H-01 regression: printf format string must never start with '-'.
		if strings.Contains(rawScript, "printf '-----BEGIN PUBLIC KEY-----") {
			t.Error("scripts/install-agent.sh must not pass a leading-dash format string directly to printf")
		}
	})

	t.Run("Ed25519RFC8410PEMInteropAndOpenSSLVerify", func(t *testing.T) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("ed25519.GenerateKey: %v", err)
		}

		rawPubB64 := base64.StdEncoding.EncodeToString(pub)
		if len(rawPubB64) != 44 || !strings.HasSuffix(rawPubB64, "=") {
			t.Fatalf("unexpected raw Ed25519 public key base64 length/padding: %q", rawPubB64)
		}

		// Reconstruct SPKI PEM using the exact RFC 8410 prefix embedded in scripts/install-agent.sh.
		const rfc8410Ed25519SPKIPrefixB64 = "MCowBQYDK2VwAyEA"
		reconstructedPEM := "-----BEGIN PUBLIC KEY-----\n" +
			rfc8410Ed25519SPKIPrefixB64 + rawPubB64 + "\n" +
			"-----END PUBLIC KEY-----\n"

		block, rest := pem.Decode([]byte(reconstructedPEM))
		if block == nil || len(bytes.TrimSpace(rest)) != 0 || block.Type != "PUBLIC KEY" {
			t.Fatalf("pem.Decode failed for RFC 8410 reconstructed PEM")
		}
		parsedAny, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			t.Fatalf("x509.ParsePKIXPublicKey: %v", err)
		}
		parsedPub, ok := parsedAny.(ed25519.PublicKey)
		if !ok || !parsedPub.Equal(pub) {
			t.Fatalf("parsed public key does not match generated ed25519.PublicKey")
		}

		stdlibDER, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			t.Fatalf("x509.MarshalPKIXPublicKey: %v", err)
		}
		if !bytes.Equal(block.Bytes, stdlibDER) {
			t.Fatalf("RFC 8410 reconstructed SPKI DER differs from x509.MarshalPKIXPublicKey")
		}

		sumsBytes := []byte(
			"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  apis-agent-linux-amd64\n" +
				"fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210  apis-agent-linux-arm64\n",
		)
		tamperedSums := bytes.Replace(sumsBytes, []byte("01234567"), []byte("ffffffff"), 1)

		sig := ed25519.Sign(priv, sumsBytes)
		if len(sig) != ed25519.SignatureSize {
			t.Fatalf("signature len = %d, want %d", len(sig), ed25519.SignatureSize)
		}
		sigB64 := base64.StdEncoding.EncodeToString(sig) + "\n"

		decodedSig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sigB64))
		if err != nil {
			t.Fatalf("decode sig base64: %v", err)
		}
		if !ed25519.Verify(parsedPub, sumsBytes, decodedSig) {
			t.Fatal("Go ed25519.Verify failed for valid SHA256SUMS")
		}
		if ed25519.Verify(parsedPub, tamperedSums, decodedSig) {
			t.Fatal("Go ed25519.Verify unexpectedly succeeded for tampered SHA256SUMS")
		}

		// End-to-end OpenSSL pkeyutl interop test when an Ed25519-capable openssl binary is runnable.
		opensslPath, err := exec.LookPath("openssl")
		if err != nil {
			t.Logf("openssl not found in PATH; skipping OpenSSL subprocess interop check")
			return
		}

		tmpDir := t.TempDir()
		pubPEMPath := filepath.Join(tmpDir, "release-signing.pub.pem")
		sumsPath := filepath.Join(tmpDir, "SHA256SUMS")
		tamperedPath := filepath.Join(tmpDir, "SHA256SUMS.tampered")
		sigBinPath := filepath.Join(tmpDir, "SHA256SUMS.sig.bin")

		if err := os.WriteFile(pubPEMPath, []byte(reconstructedPEM), 0o600); err != nil {
			t.Fatalf("write pub PEM: %v", err)
		}
		if err := os.WriteFile(sumsPath, sumsBytes, 0o600); err != nil {
			t.Fatalf("write SHA256SUMS: %v", err)
		}
		if err := os.WriteFile(tamperedPath, tamperedSums, 0o600); err != nil {
			t.Fatalf("write tampered SHA256SUMS: %v", err)
		}

		// Probe that openssl can actually execute and understands Ed25519 SPKI PEM.
		probeCmd := exec.Command(opensslPath, "pkey", "-pubin", "-in", pubPEMPath, "-noout")
		if probeOut, probeErr := probeCmd.CombinedOutput(); probeErr != nil {
			t.Logf("openssl at %s unavailable or lacks Ed25519 support in this environment (%v: %s); skipping OpenSSL subprocess interop check", opensslPath, probeErr, strings.TrimSpace(string(probeOut)))
			return
		}

		// 1) Decode Base64 signature via `openssl base64 -d -A` (mirroring install-agent.sh).
		decodeCmd := exec.Command(opensslPath, "base64", "-d", "-A")
		decodeCmd.Stdin = strings.NewReader(strings.TrimRight(sigB64, "\r\n"))
		decodedByOpenSSL, err := decodeCmd.Output()
		if err != nil {
			t.Fatalf("openssl base64 -d -A failed: %v", err)
		}
		if !bytes.Equal(decodedByOpenSSL, sig) {
			t.Fatalf("openssl base64 -d -A decoded %d bytes, mismatch with Go signature", len(decodedByOpenSSL))
		}
		if err := os.WriteFile(sigBinPath, decodedByOpenSSL, 0o600); err != nil {
			t.Fatalf("write sig bin: %v", err)
		}

		// 2) Valid SHA256SUMS MUST pass `openssl pkeyutl -verify -rawin`.
		verifyOK := exec.Command(opensslPath, "pkeyutl", "-verify", "-rawin", "-pubin",
			"-inkey", pubPEMPath, "-sigfile", sigBinPath, "-in", sumsPath)
		if out, err := verifyOK.CombinedOutput(); err != nil {
			t.Fatalf("openssl pkeyutl -verify -rawin failed for valid Go Ed25519 signature: %v (output=%s)", err, strings.TrimSpace(string(out)))
		}

		// 3) Tampered SHA256SUMS MUST fail `openssl pkeyutl -verify -rawin`.
		verifyTampered := exec.Command(opensslPath, "pkeyutl", "-verify", "-rawin", "-pubin",
			"-inkey", pubPEMPath, "-sigfile", sigBinPath, "-in", tamperedPath)
		if out, err := verifyTampered.CombinedOutput(); err == nil {
			t.Fatalf("SECURITY FAILURE: openssl pkeyutl -verify -rawin succeeded on tampered SHA256SUMS (output=%s)", strings.TrimSpace(string(out)))
		}
	})

	t.Run("InstallScriptRealShellEd25519Verify", func(t *testing.T) {
		opensslPath, err := exec.LookPath("openssl")
		if err != nil {
			t.Skipf("openssl not found in PATH; skipping real shell Ed25519 verification test")
		}

		// Generate an Ed25519 keypair whose Base64 public key exercises '/', '+', and '='.
		var (
			pub       ed25519.PublicKey
			priv      ed25519.PrivateKey
			rawPubB64 string
		)
		for i := 0; i < 1024; i++ {
			p, k, gerr := ed25519.GenerateKey(rand.Reader)
			if gerr != nil {
				t.Fatalf("ed25519.GenerateKey: %v", gerr)
			}
			b64 := base64.StdEncoding.EncodeToString(p)
			if strings.Contains(b64, "/") && strings.Contains(b64, "+") && strings.Contains(b64, "=") {
				pub, priv, rawPubB64 = p, k, b64
				break
			}
		}
		if rawPubB64 == "" {
			t.Fatal("failed to generate Ed25519 public key containing '/', '+', and '=' in Base64")
		}

		const rfc8410Ed25519SPKIPrefixB64 = "MCowBQYDK2VwAyEA"
		expectedPEM := "-----BEGIN PUBLIC KEY-----\n" +
			rfc8410Ed25519SPKIPrefixB64 + rawPubB64 + "\n" +
			"-----END PUBLIC KEY-----\n"

		tmpDir := t.TempDir()
		probePEMPath := filepath.Join(tmpDir, "probe.pub.pem")
		if err := os.WriteFile(probePEMPath, []byte(expectedPEM), 0o600); err != nil {
			t.Fatalf("write probe PEM: %v", err)
		}
		probeCmd := exec.Command(opensslPath, "pkey", "-pubin", "-in", probePEMPath, "-noout")
		if probeOut, probeErr := probeCmd.CombinedOutput(); probeErr != nil {
			t.Skipf("openssl at %s unavailable or lacks Ed25519 support (%v: %s); skipping real shell test",
				opensslPath, probeErr, strings.TrimSpace(string(probeOut)))
		}

		rawScript := string(scripts.InstallAgentScript)
		trimmedScript := strings.TrimRight(rawScript, "\n")
		const mainInvocation = `main "$@"`
		if !strings.HasSuffix(trimmedScript, mainInvocation) {
			t.Fatalf("scripts/install-agent.sh must end with %q", mainInvocation)
		}
		libScript := strings.TrimSuffix(trimmedScript, mainInvocation) + "\n"
		libPath := filepath.Join(tmpDir, "install-agent-lib.sh")
		if err := os.WriteFile(libPath, []byte(libScript), 0o600); err != nil {
			t.Fatalf("write install-agent-lib.sh: %v", err)
		}

		sumsBytes := []byte(
			"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  apis-agent-linux-amd64\n" +
				"fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210  apis-agent-linux-arm64\n",
		)
		tamperedSums := bytes.Replace(sumsBytes, []byte("01234567"), []byte("ffffffff"), 1)
		sig := ed25519.Sign(priv, sumsBytes)
		sigB64 := base64.StdEncoding.EncodeToString(sig) + "\n"

		sumsPath := filepath.Join(tmpDir, "SHA256SUMS")
		tamperedPath := filepath.Join(tmpDir, "SHA256SUMS.tampered")
		sigPath := filepath.Join(tmpDir, "SHA256SUMS.sig")
		for p, data := range map[string][]byte{
			sumsPath:     sumsBytes,
			tamperedPath: tamperedSums,
			sigPath:      []byte(sigB64),
		} {
			if err := os.WriteFile(p, data, 0o600); err != nil {
				t.Fatalf("write %s: %v", filepath.Base(p), err)
			}
		}

		type shellCandidate struct {
			name string
			path string
		}
		var shells []shellCandidate
		for _, name := range []string{"sh", "dash", "bash"} {
			candidates := make([]string, 0, 2)
			if p, lookErr := exec.LookPath(name); lookErr == nil {
				candidates = append(candidates, p)
			}
			// On Windows, PATH may resolve bash.exe to the system32 WSL shim while
			// Git's usr/bin co-locates openssl alongside runnable sh/dash/bash.
			sibling := filepath.Join(filepath.Dir(opensslPath), name)
			if p, lookErr := exec.LookPath(sibling); lookErr == nil {
				dup := false
				for _, c := range candidates {
					if strings.EqualFold(c, p) {
						dup = true
						break
					}
				}
				if !dup {
					candidates = append(candidates, p)
				}
			}
			for _, p := range candidates {
				check := exec.Command(p, "-c", `test -f "$1" && command -v openssl >/dev/null 2>&1`, "_", filepath.ToSlash(libPath))
				if check.Run() == nil {
					shells = append(shells, shellCandidate{name: name, path: p})
					break
				}
			}
		}
		if len(shells) == 0 {
			t.Skipf("no runnable POSIX shell (sh/dash/bash) with openssl access found; skipping real shell test")
		}

		for _, sh := range shells {
			sh := sh
			t.Run(sh.name, func(t *testing.T) {
				// 1) Valid signature + prepare_signing_pubkey_pem with Base64 key containing '/', '+', '='.
				workOK := filepath.Join(tmpDir, "work-"+sh.name+"-ok")
				if err := os.MkdirAll(workOK, 0o700); err != nil {
					t.Fatalf("mkdir %s: %v", workOK, err)
				}
				outPEMPath := filepath.Join(tmpDir, "out-"+sh.name+".pub.pem")
				okCmd := exec.Command(
					sh.path, "-c",
					`. "$1"
TMP_DIR="$2"
SIGNING_PUBKEY="$3"
SKIP_SIG_VERIFY="0"
prepare_signing_pubkey_pem "$4"
verify_sha256sums_signature "$5" "$6"`,
					"_",
					filepath.ToSlash(libPath),
					filepath.ToSlash(workOK),
					rawPubB64,
					filepath.ToSlash(outPEMPath),
					filepath.ToSlash(sumsPath),
					filepath.ToSlash(sigPath),
				)
				if out, err := okCmd.CombinedOutput(); err != nil {
					t.Fatalf("[%s] prepare_signing_pubkey_pem + verify_sha256sums_signature failed for valid signature (pub=%q): %v\noutput:\n%s",
						sh.name, rawPubB64, err, string(out))
				}

				gotPEMBytes, err := os.ReadFile(outPEMPath)
				if err != nil {
					t.Fatalf("[%s] read generated PEM: %v", sh.name, err)
				}
				if string(gotPEMBytes) != expectedPEM {
					t.Fatalf("[%s] generated PEM mismatch:\ngot:\n%q\nwant:\n%q", sh.name, string(gotPEMBytes), expectedPEM)
				}
				block, rest := pem.Decode(gotPEMBytes)
				if block == nil || len(bytes.TrimSpace(rest)) != 0 || block.Type != "PUBLIC KEY" {
					t.Fatalf("[%s] pem.Decode failed on shell-generated PEM", sh.name)
				}
				parsedAny, err := x509.ParsePKIXPublicKey(block.Bytes)
				if err != nil {
					t.Fatalf("[%s] x509.ParsePKIXPublicKey: %v", sh.name, err)
				}
				parsedPub, ok := parsedAny.(ed25519.PublicKey)
				if !ok || !parsedPub.Equal(pub) {
					t.Fatalf("[%s] shell-generated PEM public key mismatch", sh.name)
				}

				// 2) Tampered SHA256SUMS MUST fail Ed25519 verification.
				workBad := filepath.Join(tmpDir, "work-"+sh.name+"-tampered")
				if err := os.MkdirAll(workBad, 0o700); err != nil {
					t.Fatalf("mkdir %s: %v", workBad, err)
				}
				badCmd := exec.Command(
					sh.path, "-c",
					`. "$1"
TMP_DIR="$2"
SIGNING_PUBKEY="$3"
SKIP_SIG_VERIFY="0"
verify_sha256sums_signature "$4" "$5"`,
					"_",
					filepath.ToSlash(libPath),
					filepath.ToSlash(workBad),
					rawPubB64,
					filepath.ToSlash(tamperedPath),
					filepath.ToSlash(sigPath),
				)
				badOut, badErr := badCmd.CombinedOutput()
				if badErr == nil {
					t.Fatalf("[%s] SECURITY FAILURE: verify_sha256sums_signature succeeded on tampered SHA256SUMS\noutput:\n%s",
						sh.name, string(badOut))
				}
				if !strings.Contains(string(badOut), "signature verification FAILED") {
					t.Fatalf("[%s] expected Ed25519 signature verification failure message, got err=%v output=%q",
						sh.name, badErr, string(badOut))
				}

				// 3) M-02 regression: validate_run_user POSIX case gate rejects multiline and invalid '$',
				//    while accepting trailing '$' format; validate_node_name rejects CR/LF/control chars.
				// Pass raw test inputs over stdin (via `cat; printf 'x'` + `${val%x}`) so Windows/MSYS2
				// argv parsing never alters newlines, leading dashes, or slashes before the shell sees them.
				for _, badUser := range []string{
					"nobody\nUser=root",
					"nobody\n",
					"foo$bar",
					"foo$$",
					"$",
					"Root",
					"1user",
					"-user",
				} {
					uCmd := exec.Command(
						sh.path, "-c",
						`. "$1"
val="$(cat; printf 'x')"
RUN_USER="${val%x}"
validate_run_user`,
						"_",
						filepath.ToSlash(libPath),
					)
					uCmd.Stdin = strings.NewReader(badUser)
					uOut, uErr := uCmd.CombinedOutput()
					if uErr == nil {
						t.Fatalf("[%s] validate_run_user unexpectedly accepted %q (output=%q)", sh.name, badUser, string(uOut))
					}
					if !strings.Contains(string(uOut), "invalid --user value") {
						t.Fatalf("[%s] validate_run_user(%q) did not fail at format check: err=%v output=%q",
							sh.name, badUser, uErr, string(uOut))
					}
				}

				// Trailing '$' must pass the POSIX case format check (failing only later at id -u lookup).
				okFmtUserCmd := exec.Command(
					sh.path, "-c",
					`. "$1"
val="$(cat; printf 'x')"
RUN_USER="${val%x}"
validate_run_user`,
					"_",
					filepath.ToSlash(libPath),
				)
				okFmtUserCmd.Stdin = strings.NewReader("apis_nonexistent-1$")
				okFmtOut, okFmtErr := okFmtUserCmd.CombinedOutput()
				if okFmtErr == nil || strings.Contains(string(okFmtOut), "invalid --user value") {
					t.Fatalf("[%s] validate_run_user rejected valid trailing-$ format: err=%v output=%q",
						sh.name, okFmtErr, string(okFmtOut))
				}

				for _, badName := range []string{
					"web01)\n[Service]\nExecStartPre=/tmp/pwn",
					"web01\n",
					"web01\rfoo",
					"web01\tbad",
					"web01\x1b[31m",
				} {
					nCmd := exec.Command(
						sh.path, "-c",
						`. "$1"
val="$(cat; printf 'x')"
NODE_NAME="${val%x}"
validate_node_name`,
						"_",
						filepath.ToSlash(libPath),
					)
					nCmd.Stdin = strings.NewReader(badName)
					nOut, nErr := nCmd.CombinedOutput()
					if nErr == nil {
						t.Fatalf("[%s] validate_node_name unexpectedly accepted %q (output=%q)", sh.name, badName, string(nOut))
					}
					if !strings.Contains(string(nOut), "invalid --name value") {
						t.Fatalf("[%s] validate_node_name(%q) unexpected failure: err=%v output=%q",
							sh.name, badName, nErr, string(nOut))
					}
				}

				goodNameCmd := exec.Command(
					sh.path, "-c",
					`. "$1"
NODE_NAME="$2"
validate_node_name`,
					"_",
					filepath.ToSlash(libPath),
					"prod-web-01 (us-east)",
				)
				if gOut, gErr := goodNameCmd.CombinedOutput(); gErr != nil {
					t.Fatalf("[%s] validate_node_name rejected valid name: %v (output=%q)", sh.name, gErr, string(gOut))
				}
			})
		}
	})
}
