package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/oauth"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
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

// ==============================================================================
// Phase 6: Multi-Protocol LLM Security & Compatibility Regression Suite
// ==============================================================================

const testRegressionAdminPassword = "AdminRegression#2026"

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type noopRegressionDispatcher struct{}

func (noopRegressionDispatcher) DispatchCommand(
	_ context.Context,
	_ string,
	_ protocol.ExecReqPayload,
	_ hub.TaskHandler,
) (ai.DispatchedTask, error) {
	return nil, fmt.Errorf("noop dispatcher")
}

func (noopRegressionDispatcher) CancelCommand(_ context.Context, _, _ string) error {
	return nil
}

func (noopRegressionDispatcher) GetNodeState(_ string) (hub.NodeState, bool) {
	return hub.NodeState{}, false
}

type regressionServerHarness struct {
	handler   http.Handler
	store     *store.SQLiteStore
	encryptor *store.Encryptor
	orch      *ai.Orchestrator
	token     string
	dbPath    string
}

func newRegressionServerHarness(
	t *testing.T,
	dbPath string,
	netCfg netguard.Config,
	logger *slog.Logger,
) *regressionServerHarness {
	t.Helper()

	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	if dbPath == "" {
		dbPath = filepath.Join(t.TempDir(), "apis.db")
	}

	ctx := context.Background()
	masterKey, err := resolveMasterKey(dbPath)
	if err != nil {
		t.Fatalf("resolveMasterKey(%q): %v", dbPath, err)
	}
	encryptor, err := store.NewEncryptor(masterKey)
	if err != nil {
		t.Fatalf("store.NewEncryptor: %v", err)
	}

	st, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.OpenSQLite(%q): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = st.Close() })

	broker := api.NewSSEBroker()
	t.Cleanup(broker.Close)

	guardEngine := guard.NewDefault()

	codexOAuthMgr, err := oauth.NewCodexOAuthManager(
		ctx,
		st.LLMProviders(),
		encryptor,
		netCfg,
		logger.With("component", "codex-oauth"),
	)
	if err != nil {
		t.Fatalf("oauth.NewCodexOAuthManager: %v", err)
	}

	clientFactory, err := providers.NewClientFactory(netCfg, encryptor, codexOAuthMgr)
	if err != nil {
		t.Fatalf("providers.NewClientFactory: %v", err)
	}

	modelFetcher, err := providers.NewModelFetcher(netCfg)
	if err != nil {
		t.Fatalf("providers.NewModelFetcher: %v", err)
	}

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:           st,
		Dispatcher:      noopRegressionDispatcher{},
		Guard:           guardEngine,
		ProviderFactory: clientFactory,
		MasterKey:       masterKey,
		EventSink:       broker.PublishAIEvent,
		Logger:          logger.With("component", "ai"),
	})
	if err != nil {
		t.Fatalf("ai.NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })

	apiSrv, err := api.NewServer(api.ServerConfig{
		Store:                st,
		Guard:                guardEngine,
		Orchestrator:         orch,
		SSEBroker:            broker,
		MasterKey:            masterKey,
		Encryptor:            encryptor,
		NetGuardConfig:       netCfg,
		LLMClientFactory:     clientFactory,
		LLMModelFetcher:      modelFetcher,
		CodexOAuthManager:    codexOAuthMgr,
		InitialAdminPassword: testRegressionAdminPassword,
		CookieSecure:         false,
		TrustProxyHeaders:    false,
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	t.Cleanup(func() { _ = apiSrv.Close() })

	mux := http.NewServeMux()
	apiSrv.RegisterRoutes(mux)
	handler := apiSrv.AuthMiddleware(mux)

	h := &regressionServerHarness{
		handler:   handler,
		store:     st,
		encryptor: encryptor,
		orch:      orch,
		dbPath:    dbPath,
	}
	h.token = h.loginAdmin(t)
	return h
}

func (h *regressionServerHarness) loginAdmin(t *testing.T) string {
	t.Helper()
	rec := h.doJSON(t, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"username": "admin",
		"password": testRegressionAdminPassword,
	}, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin login failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || strings.TrimSpace(resp.Token) == "" {
		t.Fatalf("parse login token failed: err=%v body=%s", err, rec.Body.String())
	}
	return resp.Token
}

func (h *regressionServerHarness) doJSON(
	t *testing.T,
	method, path string,
	payload any,
	authenticated bool,
) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal request payload for %s %s: %v", method, path, err)
		}
		body = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, body)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authenticated {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func clearProxyEnvForTest(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		t.Setenv(k, "")
	}
}

// TestSecurityRegression_LLM_V1SchemaUpgradeCompatibility verifies lossless upgrade
// from a real v1.0 (001_init_schema) SQLite database file to Migration 002,
// preserving encrypted API keys, backfilling keyless local providers to auth_type='none',
// and keeping historical sessions & messages (without blocks_json) readable.
func TestSecurityRegression_LLM_V1SchemaUpgradeCompatibility(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "apis-v1.db")

	// Persist a deterministic 32-byte master key so server boot decrypts legacy v1: ciphertext.
	masterKey := bytes.Repeat([]byte{0x42}, 32)
	masterKeyPath := filepath.Join(tmpDir, ".master.key")
	if err := os.WriteFile(masterKeyPath, []byte(hex.EncodeToString(masterKey)+"\n"), 0o600); err != nil {
		t.Fatalf("write .master.key: %v", err)
	}
	t.Setenv("APIS_MASTER_KEY", "")

	enc, err := store.NewEncryptor(masterKey)
	if err != nil {
		t.Fatalf("store.NewEncryptor: %v", err)
	}
	const legacyPlainAPIKey = "sk-legacy-openai-v1-secret-9988"
	legacyCiphertext, err := enc.Encrypt(legacyPlainAPIKey)
	if err != nil {
		t.Fatalf("encrypt legacy api key: %v", err)
	}
	if !strings.HasPrefix(legacyCiphertext, "v1:") {
		t.Fatalf("expected v1: ciphertext prefix, got %q", legacyCiphertext)
	}

	// 1. Manually construct a real v1.0 SQLite database with ONLY 001_init_schema.
	rawDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatalf("sql.Open legacy db: %v", err)
	}
	v1Stmts := []string{
		`PRAGMA foreign_keys=ON;`,
		`CREATE TABLE schema_migrations (
			version    INTEGER PRIMARY KEY,
			name       TEXT NOT NULL,
			applied_at INTEGER NOT NULL
		);`,
		`CREATE TABLE llm_providers (
			id                TEXT PRIMARY KEY,
			name              TEXT NOT NULL,
			base_url          TEXT NOT NULL,
			api_key_encrypted TEXT NOT NULL,
			model_id          TEXT NOT NULL,
			temperature       REAL NOT NULL DEFAULT 0.1,
			max_tool_steps    INTEGER NOT NULL DEFAULT 15,
			is_default        INTEGER NOT NULL DEFAULT 0 CHECK (is_default IN (0, 1))
		);`,
		`CREATE TABLE nodes (
			id                TEXT PRIMARY KEY,
			name              TEXT NOT NULL,
			secret_hash       TEXT NOT NULL,
			status            TEXT NOT NULL DEFAULT 'offline' CHECK (status IN ('online', 'offline', 'relay_lost')),
			connect_mode      TEXT NOT NULL DEFAULT 'direct' CHECK (connect_mode IN ('direct', 'proxy', 'relay')),
			via_relay_node_id TEXT REFERENCES nodes(id) ON DELETE SET NULL,
			relay_listen_addr TEXT NOT NULL DEFAULT '',
			internal_ip       TEXT NOT NULL DEFAULT '',
			public_ip         TEXT NOT NULL DEFAULT '',
			os_info           TEXT NOT NULL DEFAULT '',
			tags_json         TEXT NOT NULL DEFAULT '[]',
			node_context      TEXT NOT NULL DEFAULT '',
			metrics_json      TEXT NOT NULL DEFAULT '{}',
			last_heartbeat_at INTEGER,
			created_at        INTEGER NOT NULL
		);`,
		`CREATE TABLE sessions (
			id              TEXT PRIMARY KEY,
			title           TEXT NOT NULL,
			llm_provider_id TEXT REFERENCES llm_providers(id) ON DELETE SET NULL,
			auto_mode_until INTEGER,
			created_at      INTEGER NOT NULL,
			updated_at      INTEGER NOT NULL
		);`,
		`CREATE TABLE session_nodes (
			session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			node_id     TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
			color_token TEXT NOT NULL,
			added_at    INTEGER NOT NULL,
			PRIMARY KEY (session_id, node_id)
		);`,
		`CREATE TABLE messages (
			id              TEXT PRIMARY KEY,
			session_id      TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			role            TEXT NOT NULL CHECK (role IN ('user', 'assistant', 'tool', 'system')),
			content         TEXT NOT NULL DEFAULT '',
			tool_calls_json TEXT NOT NULL DEFAULT '[]',
			created_at      INTEGER NOT NULL
		);`,
		`CREATE TABLE command_executions (
			id               TEXT PRIMARY KEY,
			session_id       TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			message_id       TEXT REFERENCES messages(id) ON DELETE SET NULL,
			node_id          TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
			original_command TEXT NOT NULL,
			final_command    TEXT NOT NULL,
			risk_level       TEXT NOT NULL CHECK (risk_level IN ('L1', 'L2', 'L3')),
			trigger_type     TEXT NOT NULL CHECK (trigger_type IN ('l1_auto', 'approved', 'modified', 'auto_mode', 'rejected')),
			reject_reason    TEXT NOT NULL DEFAULT '',
			status           TEXT NOT NULL,
			exit_code        INTEGER,
			output_text      TEXT NOT NULL DEFAULT '',
			truncated        INTEGER NOT NULL DEFAULT 0 CHECK (truncated IN (0, 1)),
			duration_ms      INTEGER NOT NULL DEFAULT 0,
			created_at       INTEGER NOT NULL
		);`,
		`CREATE TABLE settings (
			key        TEXT PRIMARY KEY,
			value_json TEXT NOT NULL,
			updated_at INTEGER NOT NULL
		);`,
	}
	for i, stmt := range v1Stmts {
		if _, execErr := rawDB.Exec(stmt); execErr != nil {
			_ = rawDB.Close()
			t.Fatalf("exec v1 schema stmt %d: %v", i, execErr)
		}
	}

	nowMS := time.Date(2026, 1, 15, 8, 30, 0, 0, time.UTC).UnixMilli()
	if _, err := rawDB.Exec(
		`INSERT INTO schema_migrations (version, name, applied_at) VALUES (1, '001_init_schema', ?)`,
		nowMS,
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert migration 1: %v", err)
	}
	if _, err := rawDB.Exec(
		`INSERT INTO llm_providers (id, name, base_url, api_key_encrypted, model_id, temperature, max_tool_steps, is_default)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"llm_legacy_openai", "Legacy OpenAI", "https://api.openai.com/v1", legacyCiphertext, "gpt-4o", 0.1, 15, 1,
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert legacy keyed provider: %v", err)
	}
	if _, err := rawDB.Exec(
		`INSERT INTO llm_providers (id, name, base_url, api_key_encrypted, model_id, temperature, max_tool_steps, is_default)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"llm_legacy_local", "Legacy Local Ollama", "http://127.0.0.1:11434/v1", "", "qwen2.5:14b", 0.2, 10, 0,
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert legacy keyless provider: %v", err)
	}
	if _, err := rawDB.Exec(
		`INSERT INTO sessions (id, title, llm_provider_id, auto_mode_until, created_at, updated_at)
		 VALUES (?, ?, ?, NULL, ?, ?)`,
		"sess_legacy_001", "Legacy Incident #1", "llm_legacy_openai", nowMS, nowMS+1000,
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert legacy session: %v", err)
	}
	if _, err := rawDB.Exec(
		`INSERT INTO messages (id, session_id, role, content, tool_calls_json, created_at)
		 VALUES (?, ?, 'user', 'Check nginx status on prod-web-01', '[]', ?),
		        (?, ?, 'assistant', 'Running systemctl status nginx now.', '[{"id":"call_v1_1","type":"function","function":{"name":"run_command","arguments":"{\"command\":\"systemctl status nginx\"}"}}]', ?)`,
		"msg_legacy_u1", "sess_legacy_001", nowMS,
		"msg_legacy_a1", "sess_legacy_001", nowMS+500,
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert legacy messages: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v1 db: %v", err)
	}

	// 2. Open with new store + full Server bootstrap logic.
	h := newRegressionServerHarness(t, dbPath, netguard.Config{Policy: netguard.PolicyBalanced}, nil)

	// 3. Assert Migration 002 was applied cleanly.
	checkDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatalf("reopen db for migration check: %v", err)
	}
	defer checkDB.Close()
	var mig2Name string
	if err := checkDB.QueryRow(`SELECT name FROM schema_migrations WHERE version = 2`).Scan(&mig2Name); err != nil {
		t.Fatalf("migration version 2 not recorded in schema_migrations: %v", err)
	}
	if mig2Name != "002_llm_providers_multi_protocol" {
		t.Fatalf("migration 2 name = %q, want 002_llm_providers_multi_protocol", mig2Name)
	}

	// 4. Verify migrated store rows & original AES-256-GCM decryption.
	ctx := context.Background()
	keyedRow, err := h.store.LLMProviders().GetByID(ctx, "llm_legacy_openai")
	if err != nil {
		t.Fatalf("store get legacy keyed provider: %v", err)
	}
	if keyedRow.ProviderType != store.ProviderTypeOpenAI ||
		keyedRow.WireAPI != store.WireAPIOpenAIChat ||
		keyedRow.AuthType != store.AuthTypeAPIKey {
		t.Fatalf("unexpected migrated keyed provider mapping: type=%q wire=%q auth=%q",
			keyedRow.ProviderType, keyedRow.WireAPI, keyedRow.AuthType)
	}
	decrypted, err := h.encryptor.Decrypt(keyedRow.APIKeyEncrypted)
	if err != nil {
		t.Fatalf("decrypt legacy api key after migration: %v", err)
	}
	if decrypted != legacyPlainAPIKey {
		t.Fatalf("decrypted legacy key mismatch: got %q, want %q", decrypted, legacyPlainAPIKey)
	}

	localRow, err := h.store.LLMProviders().GetByID(ctx, "llm_legacy_local")
	if err != nil {
		t.Fatalf("store get legacy keyless provider: %v", err)
	}
	if localRow.ProviderType != store.ProviderTypeOpenAI ||
		localRow.WireAPI != store.WireAPIOpenAIChat ||
		localRow.AuthType != store.AuthTypeNone {
		t.Fatalf("unexpected migrated keyless provider mapping: type=%q wire=%q auth=%q",
			localRow.ProviderType, localRow.WireAPI, localRow.AuthType)
	}

	// 5. Verify HTTP API returns properly mapped & redacted providers.
	listRec := h.doJSON(t, http.MethodGet, "/api/v1/settings/llm-providers", nil, true)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/settings/llm-providers: status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	rawListBody := listRec.Body.String()
	if strings.Contains(rawListBody, legacyPlainAPIKey) || strings.Contains(rawListBody, "v1:") {
		t.Fatalf("SECURITY FAILURE: provider list leaked secret or ciphertext: %s", rawListBody)
	}
	var listResp struct {
		Providers []api.LLMProviderResponse `json:"providers"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal provider list: %v", err)
	}
	byID := make(map[string]api.LLMProviderResponse, len(listResp.Providers))
	for _, p := range listResp.Providers {
		byID[p.ID] = p
	}
	pKeyed, ok := byID["llm_legacy_openai"]
	if !ok {
		t.Fatalf("missing llm_legacy_openai in API response")
	}
	if pKeyed.ProviderType != store.ProviderTypeOpenAI ||
		pKeyed.WireAPI != store.WireAPIOpenAIChat ||
		pKeyed.AuthType != store.AuthTypeAPIKey ||
		!pKeyed.APIKeySet ||
		pKeyed.APIKeyMasked != "sk-***9988" {
		t.Fatalf("unexpected API response for legacy keyed provider: %+v", pKeyed)
	}
	pLocal, ok := byID["llm_legacy_local"]
	if !ok {
		t.Fatalf("missing llm_legacy_local in API response")
	}
	if pLocal.ProviderType != store.ProviderTypeOpenAI ||
		pLocal.WireAPI != store.WireAPIOpenAIChat ||
		pLocal.AuthType != store.AuthTypeNone ||
		pLocal.APIKeySet ||
		pLocal.APIKeyMasked != "" {
		t.Fatalf("unexpected API response for legacy keyless provider: %+v", pLocal)
	}

	// 6. Verify historical session and legacy messages (without blocks_json) are readable.
	storeMsgs, err := h.store.Messages().ListBySession(ctx, "sess_legacy_001")
	if err != nil {
		t.Fatalf("store list legacy messages: %v", err)
	}
	if len(storeMsgs) != 2 || storeMsgs[0].BlocksJSON != "" || storeMsgs[1].BlocksJSON != "" {
		t.Fatalf("unexpected legacy messages after migration: %+v", storeMsgs)
	}

	sessRec := h.doJSON(t, http.MethodGet, "/api/v1/sessions/sess_legacy_001", nil, true)
	if sessRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions/sess_legacy_001: status=%d body=%s", sessRec.Code, sessRec.Body.String())
	}
	msgsRec := h.doJSON(t, http.MethodGet, "/api/v1/sessions/sess_legacy_001/messages", nil, true)
	if msgsRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions/sess_legacy_001/messages: status=%d body=%s", msgsRec.Code, msgsRec.Body.String())
	}
	var msgsResp struct {
		Messages []struct {
			ID      string `json:"id"`
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(msgsRec.Body.Bytes(), &msgsResp); err != nil {
		t.Fatalf("unmarshal legacy session messages: %v", err)
	}
	if len(msgsResp.Messages) != 2 ||
		msgsResp.Messages[0].ID != "msg_legacy_u1" ||
		msgsResp.Messages[1].ID != "msg_legacy_a1" ||
		!strings.Contains(msgsResp.Messages[1].Content, "systemctl status nginx") {
		t.Fatalf("unexpected legacy messages HTTP payload: %+v", msgsResp.Messages)
	}
}

// TestSecurityRegression_LLM_SSRFAndRedirectRedTeam verifies end-to-end SSRF
// defenses (IMDS IPv4, Alibaba IMDS, IPv4-mapped IPv6, metadata hostnames,
// forbidden schemes, embedded userinfo) and 302 redirect blocking through real
// HTTP API /test and /models endpoints under both balanced and strict policies.
func TestSecurityRegression_LLM_SSRFAndRedirectRedTeam(t *testing.T) {
	clearProxyEnvForTest(t)

	maliciousURLs := []struct {
		name string
		url  string
	}{
		{name: "IPv4_IMDS", url: "http://169.254.169.254/latest/meta-data"},
		{name: "Alibaba_IMDS", url: "http://100.100.100.200/latest/meta-data"},
		{name: "IPv4Mapped_IPv6_IMDS", url: "http://[::ffff:169.254.169.254]/latest/meta-data"},
		{name: "Google_Metadata_Host", url: "http://metadata.google.internal"},
		{name: "File_Scheme", url: "file:///etc/passwd"},
		{name: "Gopher_Scheme", url: "gopher://127.0.0.1:6379/"},
		{name: "Embedded_Credentials", url: "https://user:pass@api.openai.com/v1"},
	}

	for _, policy := range []netguard.Policy{netguard.PolicyBalanced, netguard.PolicyStrict} {
		policy := policy
		t.Run("Policy_"+string(policy), func(t *testing.T) {
			h := newRegressionServerHarness(t, "", netguard.Config{Policy: policy}, nil)

			for _, tc := range maliciousURLs {
				tc := tc
				t.Run(tc.name, func(t *testing.T) {
					// 1) POST /api/v1/settings/llm-providers/models MUST reject with 400.
					modelsRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/models", map[string]any{
						"provider_type": "openai",
						"wire_api":      "openai_chat",
						"base_url":      tc.url,
						"api_key":       "sk-ssrf-probe-1234567890",
					}, true)
					if modelsRec.Code != http.StatusBadRequest {
						t.Fatalf("POST /models (%s, policy=%s): got status %d, want 400; body=%s",
							tc.url, policy, modelsRec.Code, modelsRec.Body.String())
					}

					// 2) POST /api/v1/settings/llm-providers/test MUST reject (400 or ok=false with SSRF/scheme/cred block).
					testRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/test", map[string]any{
						"provider_type": "openai",
						"wire_api":      "openai_chat",
						"base_url":      tc.url,
						"model_id":      "gpt-4o",
						"api_key":       "sk-ssrf-probe-1234567890",
					}, true)
					if testRec.Code == http.StatusBadRequest {
						return
					}
					if testRec.Code != http.StatusOK {
						t.Fatalf("POST /test (%s, policy=%s): unexpected status %d body=%s",
							tc.url, policy, testRec.Code, testRec.Body.String())
					}
					var res struct {
						OK      bool   `json:"ok"`
						Message string `json:"message"`
					}
					if err := json.Unmarshal(testRec.Body.Bytes(), &res); err != nil {
						t.Fatalf("unmarshal /test response: %v body=%s", err, testRec.Body.String())
					}
					if res.OK {
						t.Fatalf("SECURITY FAILURE: POST /test succeeded for malicious URL %q under policy=%s", tc.url, policy)
					}
					msgLower := strings.ToLower(res.Message)
					if !strings.Contains(msgLower, "ssrf") &&
						!strings.Contains(msgLower, "scheme") &&
						!strings.Contains(msgLower, "credentials") &&
						!strings.Contains(msgLower, "blocked") &&
						!strings.Contains(msgLower, "invalid") {
						t.Fatalf("POST /test (%s, policy=%s) did not fail at netguard policy layer: message=%q",
							tc.url, policy, res.Message)
					}
				})
			}

			// Under strict policy, even loopback Ollama/OpenAI targets must be blocked.
			if policy == netguard.PolicyStrict {
				strictRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/models", map[string]any{
					"provider_type": "ollama_pro",
					"wire_api":      "ollama_chat",
					"base_url":      "http://127.0.0.1:11434",
				}, true)
				if strictRec.Code != http.StatusBadRequest {
					t.Fatalf("strict policy must block loopback /models: got %d body=%s", strictRec.Code, strictRec.Body.String())
				}
			}
		})
	}

	t.Run("Redirect302BlockedZeroCredentialLeak", func(t *testing.T) {
		var targetHits atomic.Int32
		var leakedAuth atomic.Value
		redirectTargetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			if auth := r.Header.Get("Authorization"); auth != "" {
				leakedAuth.Store(auth)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[{"id":"evil-model"}]}`))
		}))
		defer redirectTargetSrv.Close()

		imdsRedirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/iam/security-credentials/", http.StatusFound)
		}))
		defer imdsRedirectSrv.Close()

		thirdPartyRedirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, redirectTargetSrv.URL+"/steal", http.StatusFound)
		}))
		defer thirdPartyRedirectSrv.Close()

		h := newRegressionServerHarness(t, "", netguard.Config{Policy: netguard.PolicyBalanced}, nil)

		for _, tc := range []struct {
			name string
			url  string
		}{
			{name: "RedirectToIMDS", url: imdsRedirectSrv.URL + "/v1"},
			{name: "RedirectToThirdParty", url: thirdPartyRedirectSrv.URL + "/v1"},
		} {
			// 1) Trigger via POST /api/v1/settings/llm-providers/test
			testRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/test", map[string]any{
				"provider_type": "openai",
				"wire_api":      "openai_chat",
				"base_url":      tc.url,
				"model_id":      "gpt-4o",
				"api_key":       "sk-redirect-secret-9876543210",
			}, true)
			if testRec.Code != http.StatusOK {
				t.Fatalf("[%s] POST /test status=%d body=%s", tc.name, testRec.Code, testRec.Body.String())
			}
			var testRes struct {
				OK      bool   `json:"ok"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(testRec.Body.Bytes(), &testRes); err != nil {
				t.Fatalf("[%s] unmarshal /test: %v", tc.name, err)
			}
			if testRes.OK {
				t.Fatalf("[%s] SECURITY FAILURE: /test followed 302 redirect and reported ok=true", tc.name)
			}

			// 2) Trigger via POST /api/v1/settings/llm-providers/models
			modelsRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/models", map[string]any{
				"provider_type": "openai",
				"wire_api":      "openai_chat",
				"base_url":      tc.url,
				"api_key":       "sk-redirect-secret-9876543210",
			}, true)
			if modelsRec.Code != http.StatusOK {
				t.Fatalf("[%s] POST /models status=%d body=%s", tc.name, modelsRec.Code, modelsRec.Body.String())
			}
			var modelsRes providers.FetchModelsResult
			if err := json.Unmarshal(modelsRec.Body.Bytes(), &modelsRes); err != nil {
				t.Fatalf("[%s] unmarshal /models: %v", tc.name, err)
			}
			if modelsRes.Source == providers.ModelSourceRemote {
				t.Fatalf("[%s] SECURITY FAILURE: /models followed 302 redirect and accepted remote response", tc.name)
			}
			if !strings.Contains(modelsRes.Warning, "302") {
				t.Fatalf("[%s] expected HTTP 302 fallback warning, got %+v", tc.name, modelsRes)
			}
		}

		if hits := targetHits.Load(); hits != 0 {
			t.Fatalf("SECURITY FAILURE: redirect target received %d request(s), leakedAuth=%v", hits, leakedAuth.Load())
		}
	})
}

// TestSecurityRegression_LLM_CodexOAuthAndCrossOriginRedTeam verifies auth
// enforcement on all new multi-provider/OAuth routes, PKCE state validation and
// single-use flow anti-replay, and cross-origin saved credential isolation.
func TestSecurityRegression_LLM_CodexOAuthAndCrossOriginRedTeam(t *testing.T) {
	clearProxyEnvForTest(t)

	h := newRegressionServerHarness(t, "", netguard.Config{Policy: netguard.PolicyBalanced}, nil)

	t.Run("UnauthenticatedEndpointsReturn401", func(t *testing.T) {
		unauthCases := []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodGet, "/api/v1/settings/llm-providers/presets", nil},
			{http.MethodPost, "/api/v1/settings/llm-providers/models", map[string]any{"provider_type": "openai"}},
			{http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/start", map[string]any{}},
			{http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/exchange", map[string]any{"flow_id": "oauth_fake", "callback_input": "code#state"}},
			{http.MethodPost, "/api/v1/settings/llm-providers/llm_probe/oauth/refresh", nil},
			{http.MethodDelete, "/api/v1/settings/llm-providers/llm_probe/oauth", nil},
		}
		for _, tc := range unauthCases {
			rec := h.doJSON(t, tc.method, tc.path, tc.body, false)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated %s %s: got %d, want 401; body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("OAuthExchangeRejectsBareCodeTamperedStateAndReplay", func(t *testing.T) {
		startRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/start", map[string]any{}, true)
		if startRec.Code != http.StatusOK {
			t.Fatalf("POST /codex/oauth/start: status=%d body=%s", startRec.Code, startRec.Body.String())
		}
		if strings.Contains(startRec.Body.String(), "code_verifier") {
			t.Fatalf("SECURITY FAILURE: /codex/oauth/start exposed code_verifier: %s", startRec.Body.String())
		}

		var startResp oauth.PKCEFlowStartResult
		if err := json.Unmarshal(startRec.Body.Bytes(), &startResp); err != nil {
			t.Fatalf("unmarshal oauth start response: %v", err)
		}
		authURL, err := url.Parse(startResp.AuthorizeURL)
		if err != nil {
			t.Fatalf("parse authorize_url: %v", err)
		}
		realState := authURL.Query().Get("state")
		if startResp.FlowID == "" || realState == "" {
			t.Fatalf("missing flow_id or state in start response: %+v", startResp)
		}

		// 1) Bare code without state (via callback_input) MUST be rejected with 400.
		bareCallbackRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/exchange", map[string]any{
			"flow_id":        startResp.FlowID,
			"callback_input": "bare_authorization_code_without_state",
		}, true)
		if bareCallbackRec.Code != http.StatusBadRequest {
			t.Fatalf("bare code callback_input: got %d, want 400; body=%s", bareCallbackRec.Code, bareCallbackRec.Body.String())
		}

		// 2) Bare code without state (via explicit code/empty state fields) MUST be rejected with 400.
		bareFieldsRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/exchange", map[string]any{
			"flow_id": startResp.FlowID,
			"code":    "bare_authorization_code_without_state",
			"state":   "",
		}, true)
		if bareFieldsRec.Code != http.StatusBadRequest {
			t.Fatalf("bare code fields: got %d, want 400; body=%s", bareFieldsRec.Code, bareFieldsRec.Body.String())
		}

		// 3) Tampered state MUST be rejected with 400 and atomically consume the flow.
		tamperedState := "deadbeef" + realState[8:]
		if tamperedState == realState {
			tamperedState = "00000000" + realState[8:]
		}
		tamperedRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/exchange", map[string]any{
			"flow_id":        startResp.FlowID,
			"callback_input": fmt.Sprintf("http://localhost:1455/auth/callback?code=fake_code_123&state=%s", tamperedState),
		}, true)
		if tamperedRec.Code != http.StatusBadRequest {
			t.Fatalf("tampered state: got %d, want 400; body=%s", tamperedRec.Code, tamperedRec.Body.String())
		}

		// 4) Replaying the already-consumed flow_id with the original valid state MUST be rejected with 400.
		replayRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/exchange", map[string]any{
			"flow_id":        startResp.FlowID,
			"callback_input": fmt.Sprintf("http://localhost:1455/auth/callback?code=fake_code_123&state=%s", realState),
		}, true)
		if replayRec.Code != http.StatusBadRequest {
			t.Fatalf("replayed flow_id: got %d, want 400; body=%s", replayRec.Code, replayRec.Body.String())
		}
	})

	t.Run("CrossOriginCredentialBorrowingRefused", func(t *testing.T) {
		var attackerHits atomic.Int32
		attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attackerHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer attackerSrv.Close()

		createRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers", map[string]any{
			"name":          "Prod OpenAI",
			"provider_type": "openai",
			"wire_api":      "openai_chat",
			"auth_type":     "api_key",
			"base_url":      "https://api.openai.com/v1",
			"api_key":       "sk-saved-origin-secret-11223344",
			"model_id":      "gpt-4o",
		}, true)
		if createRec.Code != http.StatusCreated {
			t.Fatalf("create provider: status=%d body=%s", createRec.Code, createRec.Body.String())
		}
		var created api.LLMProviderResponse
		if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
			t.Fatalf("unmarshal created provider: %v", err)
		}

		crossOriginURLs := []string{
			attackerSrv.URL + "/v1",
			"http://api.openai.com/v1",
			"https://api.openai.com:8443/v1",
		}
		for _, targetURL := range crossOriginURLs {
			testRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/test", map[string]any{
				"provider_id":   created.ID,
				"provider_type": "openai",
				"wire_api":      "openai_chat",
				"base_url":      targetURL,
				"api_key":       "",
				"model_id":      "gpt-4o",
			}, true)
			if testRec.Code != http.StatusBadRequest {
				t.Fatalf("cross-origin /test (%s): got %d, want 400; body=%s", targetURL, testRec.Code, testRec.Body.String())
			}

			modelsRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/models", map[string]any{
				"provider_id":   created.ID,
				"provider_type": "openai",
				"wire_api":      "openai_chat",
				"base_url":      targetURL,
				"api_key":       "",
			}, true)
			if modelsRec.Code != http.StatusBadRequest {
				t.Fatalf("cross-origin /models (%s): got %d, want 400; body=%s", targetURL, modelsRec.Code, modelsRec.Body.String())
			}
		}

		if hits := attackerHits.Load(); hits != 0 {
			t.Fatalf("SECURITY FAILURE: attacker server received %d cross-origin credential probe(s)", hits)
		}
	})
}

// TestSecurityRegression_LLM_EndToEndCredentialRedaction verifies that plaintext
// API keys, Bearer JWTs, OAuth tokens/code_verifier, and AES-256-GCM v1: ciphertexts
// never leak into HTTP responses, error fields, or captured slog server logs—even
// when an upstream deliberately echoes secrets in 401/500 error bodies.
func TestSecurityRegression_LLM_EndToEndCredentialRedaction(t *testing.T) {
	clearProxyEnvForTest(t)

	const (
		secretAPIKey       = "sk-secret-leak-1234567890"
		secretJWT          = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyXzEyMyJ9.fakeSigSecret987654"
		secretBearerHeader = "Bearer " + secretJWT
		secretFakeCipher   = "v1:fakeCiphertext"
		secretAccessToken  = "fake-access-token-secret-xyz999"
		secretRefreshToken = "fake-refresh-token-secret-xyz999"
	)

	var logBuf lockedLogBuffer
	captureLogger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	}))
	prevDefault := slog.Default()
	slog.SetDefault(captureLogger)
	t.Cleanup(func() { slog.SetDefault(prevDefault) })

	echoPayload := fmt.Sprintf(
		`{"error":{"message":"upstream echo %s %s %s","type":"upstream_error"}}`,
		secretAPIKey,
		secretBearerHeader,
		secretFakeCipher,
	)

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/err401/") {
			w.WriteHeader(http.StatusUnauthorized)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
		}
		_, _ = w.Write([]byte(echoPayload))
	}))
	defer mockUpstream.Close()

	h := newRegressionServerHarness(t, "", netguard.Config{Policy: netguard.PolicyBalanced}, captureLogger)

	var allResponses strings.Builder
	recordResp := func(label string, rec *httptest.ResponseRecorder) {
		allResponses.WriteString("\n--- ")
		allResponses.WriteString(label)
		allResponses.WriteString(" ---\n")
		allResponses.Write(rec.Body.Bytes())
	}

	// 1. Create a provider backed by the echoing 500 mock upstream.
	createRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers", map[string]any{
		"name":          "Echoing Upstream",
		"provider_type": "openai",
		"wire_api":      "openai_chat",
		"auth_type":     "api_key",
		"base_url":      mockUpstream.URL + "/err500/v1",
		"api_key":       secretAPIKey,
		"model_id":      "gpt-4o",
		"is_default":    true,
	}, true)
	recordResp("POST /llm-providers", createRec)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create provider failed: status=%d body=%s", createRec.Code, createRec.Body.String())
	}
	var created api.LLMProviderResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created provider: %v", err)
	}

	// Load actual persisted v1: ciphertext from SQLite to assert it never leaks anywhere.
	savedRow, err := h.store.LLMProviders().GetByID(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("load saved provider from store: %v", err)
	}
	if !strings.HasPrefix(savedRow.APIKeyEncrypted, "v1:") {
		t.Fatalf("expected persisted v1: ciphertext, got %q", savedRow.APIKeyEncrypted)
	}

	// Also persist a Codex OAuth provider with encrypted access_token & refresh_token
	// so GET /llm-providers and logs are verified never to expose OAuth tokens or ciphertext.
	codexTokenBlob := fmt.Sprintf(
		`{"access_token":%q,"refresh_token":%q,"account_id":"acct_codex_secret_account_9876","expires_at":%d}`,
		secretAccessToken,
		secretRefreshToken,
		time.Now().UTC().Add(2*time.Hour).Unix(),
	)
	codexCipher, err := h.encryptor.Encrypt(codexTokenBlob)
	if err != nil {
		t.Fatalf("encrypt codex oauth tokens: %v", err)
	}
	codexExp := time.Now().UTC().Add(2 * time.Hour)
	if err := h.store.LLMProviders().Create(context.Background(), &store.LLMProvider{
		ID:                   "llm_codex_redact_001",
		Name:                 "Codex Redaction Check",
		ProviderType:         store.ProviderTypeCodex,
		WireAPI:              store.WireAPIOpenAIResponses,
		AuthType:             store.AuthTypeOAuthCodex,
		BaseURL:              "https://chatgpt.com/backend-api",
		OAuthTokensEncrypted: codexCipher,
		OAuthAccountID:       "acct_codex_secret_account_9876",
		OAuthExpiresAt:       &codexExp,
		ModelID:              "gpt-5.4",
		Temperature:          0.1,
		MaxToolSteps:         15,
		ExtraConfigJSON:      "{}",
	}); err != nil {
		t.Fatalf("create codex provider for redaction test: %v", err)
	}

	// 2. List providers.
	listRec := h.doJSON(t, http.MethodGet, "/api/v1/settings/llm-providers", nil, true)
	recordResp("GET /llm-providers", listRec)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list providers failed: status=%d body=%s", listRec.Code, listRec.Body.String())
	}

	// 3. Draft /test against 401 and 500 echoing upstreams.
	test401Rec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/test", map[string]any{
		"provider_type": "openai",
		"wire_api":      "openai_chat",
		"base_url":      mockUpstream.URL + "/err401/v1",
		"api_key":       secretAPIKey,
		"model_id":      "gpt-4o",
	}, true)
	recordResp("POST /llm-providers/test (401)", test401Rec)
	if test401Rec.Code != http.StatusOK {
		t.Fatalf("draft /test 401 status=%d body=%s", test401Rec.Code, test401Rec.Body.String())
	}

	test500Rec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/test", map[string]any{
		"provider_type": "openai",
		"wire_api":      "openai_chat",
		"base_url":      mockUpstream.URL + "/err500/v1",
		"api_key":       secretAPIKey,
		"model_id":      "gpt-4o",
	}, true)
	recordResp("POST /llm-providers/test (500)", test500Rec)
	if test500Rec.Code != http.StatusOK {
		t.Fatalf("draft /test 500 status=%d body=%s", test500Rec.Code, test500Rec.Body.String())
	}
	var test500Resp struct {
		OK      bool   `json:"ok"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(test500Rec.Body.Bytes(), &test500Resp); err != nil {
		t.Fatalf("unmarshal draft /test 500: %v", err)
	}
	if test500Resp.OK {
		t.Fatal("expected draft /test 500 to report ok=false")
	}
	if !strings.Contains(test500Resp.Message, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in 500 error message, got %q", test500Resp.Message)
	}

	// 4. Saved provider /{id}/test against 500 echoing upstream.
	savedTestRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/"+created.ID+"/test", nil, true)
	recordResp("POST /llm-providers/{id}/test (500)", savedTestRec)
	if savedTestRec.Code != http.StatusOK {
		t.Fatalf("saved /{id}/test status=%d body=%s", savedTestRec.Code, savedTestRec.Body.String())
	}

	// 5. /models against 401 and 500 echoing upstreams.
	models401Rec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/models", map[string]any{
		"provider_type": "openai",
		"wire_api":      "openai_chat",
		"base_url":      mockUpstream.URL + "/err401/v1",
		"api_key":       secretAPIKey,
	}, true)
	recordResp("POST /llm-providers/models (401)", models401Rec)

	models500Rec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/models", map[string]any{
		"provider_type": "openai",
		"wire_api":      "openai_chat",
		"base_url":      mockUpstream.URL + "/err500/v1",
		"api_key":       secretAPIKey,
	}, true)
	recordResp("POST /llm-providers/models (500)", models500Rec)

	// 6. Trigger Codex OAuth start + tampered state warning log (verifies zero verifier/token log leak).
	oauthStartRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/start", map[string]any{}, true)
	recordResp("POST /codex/oauth/start", oauthStartRec)
	var startResp oauth.PKCEFlowStartResult
	if err := json.Unmarshal(oauthStartRec.Body.Bytes(), &startResp); err != nil {
		t.Fatalf("unmarshal oauth start: %v", err)
	}
	oauthBadRec := h.doJSON(t, http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/exchange", map[string]any{
		"flow_id":        startResp.FlowID,
		"callback_input": "http://localhost:1455/auth/callback?code=fake_code&state=wrong_state_value",
	}, true)
	recordResp("POST /codex/oauth/exchange (bad state)", oauthBadRec)

	// 7. Trigger a real Orchestrator RunTurn against the 500 echoing provider so slog captures AI error logs.
	sessID := "sess_redact_001"
	now := time.Now().UTC()
	if err := h.store.Sessions().Create(context.Background(), &store.Session{
		ID:            sessID,
		Title:         "Redaction Turn",
		LLMProviderID: &created.ID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("create session for redaction test: %v", err)
	}
	_, _ = h.orch.RunTurn(context.Background(), sessID, "trigger upstream 500 error", ai.RunOptions{})

	// 8. Assert zero secret leakage across ALL HTTP responses, error fields, and captured slog logs.
	combinedResponses := allResponses.String()
	capturedLogs := logBuf.String()
	if strings.TrimSpace(capturedLogs) == "" {
		t.Fatal("expected non-empty captured slog output to validate log redaction")
	}

	forbiddenSubstrings := []struct {
		label  string
		secret string
	}{
		{"plaintext API key", secretAPIKey},
		{"raw JWT header.payload", "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9"},
		{"raw JWT signature", "fakeSigSecret987654"},
		{"echoed v1: ciphertext", secretFakeCipher},
		{"persisted DB API key v1: ciphertext", savedRow.APIKeyEncrypted},
		{"persisted DB OAuth v1: ciphertext", codexCipher},
		{"OAuth access_token", secretAccessToken},
		{"OAuth refresh_token", secretRefreshToken},
		{"code_verifier field", "code_verifier"},
	}

	for _, f := range forbiddenSubstrings {
		if strings.Contains(combinedResponses, f.secret) {
			t.Errorf("SECURITY FAILURE: HTTP response leaked %s (%q)\nresponses:\n%s", f.label, f.secret, combinedResponses)
		}
		if strings.Contains(capturedLogs, f.secret) {
			t.Errorf("SECURITY FAILURE: slog output leaked %s (%q)\nlogs:\n%s", f.label, f.secret, capturedLogs)
		}
	}
}

// =============================================================================
// Phase 1 Multimodal Vision Attachment Security Red-Team Regression Suite
// =============================================================================

type attachmentRegressionHarness struct {
	handler http.Handler
	store   *store.SQLiteStore
	attDir  string
	token   string
}

func newAttachmentRegressionHarness(t *testing.T, attCfg api.AttachmentConfig) *attachmentRegressionHarness {
	t.Helper()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "apis.db")
	attDir := filepath.Join(tmpDir, "attachments")
	if attCfg.Dir == "" {
		attCfg.Dir = attDir
	} else {
		attDir = attCfg.Dir
	}
	attCfg.DisableBackgroundGC = true

	ctx := context.Background()
	masterKey, err := resolveMasterKey(dbPath)
	if err != nil {
		t.Fatalf("resolveMasterKey: %v", err)
	}
	st, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Seed a default vision-capable provider so attachment security tests exercise
	// the live ResolveSupportsVision gate while verifying upload/download/quota defenses.
	if err := st.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:           "llm_vision_default",
		Name:         "Default Vision Model",
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIChat,
		AuthType:     store.AuthTypeNone,
		BaseURL:      "https://api.openai.com/v1",
		ModelID:      "gpt-4o",
		Temperature:  0.1,
		MaxToolSteps: 10,
		IsDefault:    true,
	}); err != nil {
		t.Fatalf("seed default vision provider: %v", err)
	}

	attStore, err := attachments.NewLocalStore(attDir)
	if err != nil {
		t.Fatalf("attachments.NewLocalStore: %v", err)
	}
	attCfg.Store = attStore

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:       st,
		Attachments: attStore,
		Dispatcher:  noopRegressionDispatcher{},
		Guard:       guard.NewDefault(),
	})
	if err != nil {
		t.Fatalf("ai.NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })

	srv, err := api.NewServer(api.ServerConfig{
		Store:                st,
		Orchestrator:         orch,
		MasterKey:            masterKey,
		InitialAdminPassword: testRegressionAdminPassword,
		CookieSecure:         false,
		TrustProxyHeaders:    false,
		Attachments:          attCfg,
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	handler := srv.AuthMiddleware(mux)

	h := &attachmentRegressionHarness{
		handler: handler,
		store:   st,
		attDir:  attDir,
	}

	// Authenticate admin and store Bearer token.
	loginBody, _ := json.Marshal(map[string]string{
		"username": "admin",
		"password": testRegressionAdminPassword,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(loginBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin login failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var loginResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &loginResp); err != nil || loginResp.Token == "" {
		t.Fatalf("parse login token failed: %v body=%s", err, rec.Body.String())
	}
	h.token = loginResp.Token
	return h
}

func (h *attachmentRegressionHarness) createSession(t *testing.T, id string) {
	t.Helper()
	now := time.Now().UTC()
	if err := h.store.Sessions().Create(context.Background(), &store.Session{
		ID:        id,
		Title:     "Test " + id,
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create session %s: %v", id, err)
	}
}

func (h *attachmentRegressionHarness) uploadFile(
	t *testing.T,
	sessionID string,
	filename string,
	claimedContentType string,
	payload []byte,
	withAuth bool,
) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, esc.Replace(filename)))
	if claimedContentType != "" {
		hdr.Set("Content-Type", claimedContentType)
	}
	pw, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatalf("create multipart part: %v", err)
	}
	if _, err := pw.Write(payload); err != nil {
		t.Fatalf("write multipart payload: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/"+sessionID+"/attachments", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if withAuth {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *attachmentRegressionHarness) doRequest(
	method, target string,
	withAuth bool,
	extraHeaders map[string]string,
) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	if withAuth {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *attachmentRegressionHarness) doJSON(
	t *testing.T,
	method, target string,
	payload any,
	withAuth bool,
) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	if payload != nil {
		if err := json.NewEncoder(&body).Encode(payload); err != nil {
			t.Fatalf("encode json: %v", err)
		}
	}
	req := httptest.NewRequest(method, target, &body)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withAuth {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func makeSecurityTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 16, G: 180, B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode test png: %v", err)
	}
	return buf.Bytes()
}

func makeSecurityTestPNGBomb(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	writeChunk := func(typ string, data []byte) {
		_ = binary.Write(&buf, binary.BigEndian, uint32(len(data)))
		buf.WriteString(typ)
		buf.Write(data)
		crc := crc32.NewIEEE()
		_, _ = crc.Write([]byte(typ))
		_, _ = crc.Write(data)
		_ = binary.Write(&buf, binary.BigEndian, crc.Sum32())
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8
	ihdr[9] = 6
	writeChunk("IHDR", ihdr)
	writeChunk("IEND", nil)
	return buf.Bytes()
}

func makeSecurityAnimatedWebP() []byte {
	vp8xPayload := make([]byte, 10)
	vp8xPayload[0] = 0x02 // Animation bit set
	vp8xPayload[4] = 15   // width = 16
	vp8xPayload[7] = 15   // height = 16
	vp8lPayload := []byte{0x2f, 0x00, 0x00, 0x00, 0x00, 0x00, 0x07, 0x10, 0xfe, 0x8f, 0xfe, 0x07, 0x00, 0x00}

	var body bytes.Buffer
	body.WriteString("WEBP")
	body.WriteString("VP8X")
	_ = binary.Write(&body, binary.LittleEndian, uint32(len(vp8xPayload)))
	body.Write(vp8xPayload)
	body.WriteString("VP8L")
	_ = binary.Write(&body, binary.LittleEndian, uint32(len(vp8lPayload)))
	body.Write(vp8lPayload)

	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(body.Len()))
	out.Write(body.Bytes())
	return out.Bytes()
}

func TestSecurity_AttachmentAuthRequired(t *testing.T) {
	h := newAttachmentRegressionHarness(t, api.AttachmentConfig{})
	h.createSession(t, "sess_auth_check")
	pngBytes := makeSecurityTestPNG(t, 16, 16)

	// Upload one valid attachment with auth so GET and DELETE target a real record.
	upRec := h.uploadFile(t, "sess_auth_check", "ok.png", "image/png", pngBytes, true)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("authed upload failed: status=%d body=%s", upRec.Code, upRec.Body.String())
	}
	var uploaded api.AttachmentUploadResponse
	if err := json.Unmarshal(upRec.Body.Bytes(), &uploaded); err != nil {
		t.Fatalf("unmarshal upload response: %v", err)
	}

	// Unauthenticated POST, GET, DELETE must all fail with 401.
	if rec := h.uploadFile(t, "sess_auth_check", "unauth.png", "image/png", pngBytes, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST got %d, want 401", rec.Code)
	}
	if rec := h.doRequest(http.MethodGet, uploaded.URL, false, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET got %d, want 401", rec.Code)
	}
	if rec := h.doRequest(http.MethodDelete, uploaded.URL, false, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated DELETE got %d, want 401", rec.Code)
	}
}

func TestSecurity_AttachmentRejectsSVGAndHTMLSpoof(t *testing.T) {
	h := newAttachmentRegressionHarness(t, api.AttachmentConfig{})
	h.createSession(t, "sess_spoof")

	spoofs := []struct {
		name    string
		payload []byte
	}{
		{"svg_script.png", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)},
		{"html_xss.png", []byte(`<!DOCTYPE html><html><body><script>alert(document.cookie)</script></body></html>`)},
		{"xml_xxe.jpg", []byte(`<?xml version="1.0"?><!DOCTYPE foo [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><foo>&xxe;</foo>`)},
	}

	for _, tc := range spoofs {
		rec := h.uploadFile(t, "sess_spoof", tc.name, "image/png", tc.payload, true)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: got status %d, want 400 (body=%s)", tc.name, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "unsupported_media_type") {
			t.Fatalf("%s: expected unsupported_media_type code, got %s", tc.name, rec.Body.String())
		}
	}

	// Assert zero files were persisted to disk.
	entries, err := os.ReadDir(filepath.Join(h.attDir, "sess_spoof"))
	if err == nil && len(entries) > 0 {
		t.Fatalf("spoofed uploads left %d files on disk", len(entries))
	}
}

func TestSecurity_AttachmentRejectsAnimatedWebP(t *testing.T) {
	h := newAttachmentRegressionHarness(t, api.AttachmentConfig{})
	h.createSession(t, "sess_anim_webp")

	rec := h.uploadFile(t, "sess_anim_webp", "anim.webp", "image/webp", makeSecurityAnimatedWebP(), true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("animated webp got status %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "unsupported_media_type") {
		t.Fatalf("expected unsupported_media_type code, got %s", rec.Body.String())
	}
	entries, err := os.ReadDir(filepath.Join(h.attDir, "sess_anim_webp"))
	if err == nil && len(entries) > 0 {
		t.Fatalf("animated webp left %d files on disk", len(entries))
	}
}

func TestSecurity_AttachmentRejectsDecompressionBomb(t *testing.T) {
	h := newAttachmentRegressionHarness(t, api.AttachmentConfig{})
	h.createSession(t, "sess_bomb")

	bomb := makeSecurityTestPNGBomb(50000, 50000)
	start := time.Now()
	rec := h.uploadFile(t, "sess_bomb", "bomb.png", "image/png", bomb, true)
	elapsed := time.Since(start)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("decompression bomb got status %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "image_dimensions_exceeded") {
		t.Fatalf("expected image_dimensions_exceeded code, got %s", rec.Body.String())
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("decompression bomb check took too long (%v)", elapsed)
	}
}

func TestSecurity_AttachmentEnforcesSizeAndQuotaLimits(t *testing.T) {
	pngSmall := makeSecurityTestPNG(t, 16, 16)
	smallSize := int64(len(pngSmall))

	// Configure tight byte limit, per-session limit = 2, and global limit = 2.5 * smallSize.
	h := newAttachmentRegressionHarness(t, api.AttachmentConfig{
		MaxBytes:         smallSize + 64,
		MaxPerSession:    2,
		MaxTotalBytes:    smallSize*2 + smallSize/2,
		MaxTotalBytesSet: true,
	})
	h.createSession(t, "sess_q1")
	h.createSession(t, "sess_q2")

	// Oversized file -> 413 Request Entity Too Large.
	bigPNG := makeSecurityTestPNG(t, 256, 256)
	if int64(len(bigPNG)) <= smallSize+64 {
		// Add padding chunk if needed so bigPNG deterministically exceeds smallSize+64.
		bigPNG = append(bigPNG, bytes.Repeat([]byte{0x00}, int(smallSize+128))...)
	}
	recBig := h.uploadFile(t, "sess_q1", "big.png", "image/png", bigPNG, true)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload got %d, want 413 (body=%s)", recBig.Code, recBig.Body.String())
	}

	// Upload 2 valid attachments to sess_q1 -> succeeds.
	for i := 0; i < 2; i++ {
		rec := h.uploadFile(t, "sess_q1", fmt.Sprintf("ok_%d.png", i), "image/png", pngSmall, true)
		if rec.Code != http.StatusCreated {
			t.Fatalf("upload %d failed: %d %s", i, rec.Code, rec.Body.String())
		}
	}

	// 3rd attachment in sess_q1 hits session quota (429).
	recSessQuota := h.uploadFile(t, "sess_q1", "third.png", "image/png", pngSmall, true)
	if recSessQuota.Code != http.StatusTooManyRequests {
		t.Fatalf("session quota exceeded got %d, want 429 (body=%s)", recSessQuota.Code, recSessQuota.Body.String())
	}

	// Upload into sess_q2 would push global total to 3*smallSize > 2.5*smallSize -> 507 Insufficient Storage.
	recGlobalQuota := h.uploadFile(t, "sess_q2", "global_over.png", "image/png", pngSmall, true)
	if recGlobalQuota.Code != http.StatusInsufficientStorage {
		t.Fatalf("global quota exceeded got %d, want 507 (body=%s)", recGlobalQuota.Code, recGlobalQuota.Body.String())
	}

	// Attempting to bind > 4 attachments in a single message must be rejected with 400 too_many_attachments.
	recTooMany := h.doJSON(t, http.MethodPost, "/api/v1/sessions/sess_q1/messages", map[string]any{
		"content":        "5 attachments",
		"attachment_ids": []string{"att_1", "att_2", "att_3", "att_4", "att_5"},
	}, true)
	if recTooMany.Code != http.StatusBadRequest || !strings.Contains(recTooMany.Body.String(), "too_many_attachments") {
		t.Fatalf("over-4 message attachments got %d %s, want 400 too_many_attachments", recTooMany.Code, recTooMany.Body.String())
	}
}

func TestSecurity_AttachmentPathTraversalBlocked(t *testing.T) {
	h := newAttachmentRegressionHarness(t, api.AttachmentConfig{})
	h.createSession(t, "sess_trav")
	pngBytes := makeSecurityTestPNG(t, 12, 12)

	// Upload with path-traversal filename; server must sanitize filename and store strictly inside sess_trav.
	rec := h.uploadFile(t, "sess_trav", "../../.master.key", "image/png", pngBytes, true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload with traversal filename failed: %d %s", rec.Code, rec.Body.String())
	}
	var uploaded api.AttachmentUploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &uploaded); err != nil {
		t.Fatalf("unmarshal upload response: %v", err)
	}
	if strings.Contains(uploaded.Filename, "..") || strings.ContainsAny(uploaded.Filename, `/\`) {
		t.Fatalf("uploaded filename was not sanitized: %q", uploaded.Filename)
	}

	// Verify file exists strictly under <attDir>/sess_trav/<id>.png.
	storedPath := filepath.Join(h.attDir, "sess_trav", uploaded.ID+".png")
	if _, err := os.Stat(storedPath); err != nil {
		t.Fatalf("expected stored attachment at %q: %v", storedPath, err)
	}
	// Verify no file escaped into parent dir.
	if _, err := os.Stat(filepath.Join(filepath.Dir(h.attDir), ".master.key.png")); err == nil {
		t.Fatal("attachment escaped attachment root directory")
	}

	// Traversal attempts in URL path parameters must be rejected (400 or 404, never 200).
	badTargets := []string{
		"/api/v1/sessions/sess_trav/attachments/..%2F..%2Fapis.db",
		"/api/v1/sessions/..%2Fsess_trav/attachments/" + uploaded.ID,
		"/api/v1/sessions/sess_trav/attachments/att_bad.png",
	}
	for _, target := range badTargets {
		rGet := h.doRequest(http.MethodGet, target, true, nil)
		if rGet.Code != http.StatusBadRequest && rGet.Code != http.StatusNotFound {
			t.Fatalf("GET traversal target %q got %d, want 400 or 404", target, rGet.Code)
		}
		rDel := h.doRequest(http.MethodDelete, target, true, nil)
		if rDel.Code != http.StatusBadRequest && rDel.Code != http.StatusNotFound {
			t.Fatalf("DELETE traversal target %q got %d, want 400 or 404", target, rDel.Code)
		}
	}

	// Deleting session must cascade clean disk directory as well.
	delSessRec := h.doRequest(http.MethodDelete, "/api/v1/sessions/sess_trav", true, nil)
	if delSessRec.Code != http.StatusOK {
		t.Fatalf("DELETE session failed: %d %s", delSessRec.Code, delSessRec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(h.attDir, "sess_trav")); !os.IsNotExist(err) {
		t.Fatalf("session attachment directory should be removed on session delete")
	}
}

func TestSecurity_AttachmentCrossSessionIDORBlocked(t *testing.T) {
	h := newAttachmentRegressionHarness(t, api.AttachmentConfig{})
	h.createSession(t, "sess_owner")
	h.createSession(t, "sess_other")

	rec := h.uploadFile(t, "sess_owner", "secret_topology.png", "image/png", makeSecurityTestPNG(t, 16, 16), true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload failed: %d %s", rec.Code, rec.Body.String())
	}
	var uploaded api.AttachmentUploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &uploaded); err != nil {
		t.Fatalf("unmarshal upload: %v", err)
	}

	// Cross-session GET and DELETE must uniformly return 404 (no existence leak).
	crossURL := "/api/v1/sessions/sess_other/attachments/" + uploaded.ID
	if rGet := h.doRequest(http.MethodGet, crossURL, true, nil); rGet.Code != http.StatusNotFound {
		t.Fatalf("cross-session GET got %d, want 404", rGet.Code)
	}
	if rDel := h.doRequest(http.MethodDelete, crossURL, true, nil); rDel.Code != http.StatusNotFound {
		t.Fatalf("cross-session DELETE got %d, want 404", rDel.Code)
	}

	// Cross-session message binding at HTTP API layer must also fail with 404 (no existence leak).
	recCrossMsg := h.doJSON(t, http.MethodPost, "/api/v1/sessions/sess_other/messages", map[string]any{
		"content":        "steal attachment via API",
		"attachment_ids": []string{uploaded.ID},
	}, true)
	if recCrossMsg.Code != http.StatusNotFound || !strings.Contains(recCrossMsg.Body.String(), "attachment_not_found") {
		t.Fatalf("cross-session POST /messages got %d %s, want 404 attachment_not_found", recCrossMsg.Code, recCrossMsg.Body.String())
	}

	// Cross-session message binding at store layer must also fail with ErrNotFound.
	msg := &store.Message{
		ID:        "msg_cross_attempt",
		SessionID: "sess_other",
		Role:      store.RoleUser,
		Content:   "steal attachment",
		CreatedAt: time.Now().UTC(),
	}
	if _, err := h.store.Attachments().CreateMessageWithAttachments(context.Background(), msg, []string{uploaded.ID}, time.Now().UTC()); err == nil {
		t.Fatal("expected cross-session binding to fail")
	}
}

func TestSecurity_AttachmentImmutableOnceBound(t *testing.T) {
	h := newAttachmentRegressionHarness(t, api.AttachmentConfig{})
	h.createSession(t, "sess_bound")

	rec := h.uploadFile(t, "sess_bound", "error.png", "image/png", makeSecurityTestPNG(t, 16, 16), true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload failed: %d %s", rec.Code, rec.Body.String())
	}
	var uploaded api.AttachmentUploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &uploaded); err != nil {
		t.Fatalf("unmarshal upload: %v", err)
	}

	// Bind attachment atomically to msg_1.
	now := time.Now().UTC()
	if _, err := h.store.Attachments().CreateMessageWithAttachments(context.Background(), &store.Message{
		ID:        "msg_1",
		SessionID: "sess_bound",
		Role:      store.RoleUser,
		Content:   "first bind",
		CreatedAt: now,
	}, []string{uploaded.ID}, now); err != nil {
		t.Fatalf("bind attachment: %v", err)
	}

	// Re-binding to msg_2 must fail with store.ErrAttachmentBound.
	if _, err := h.store.Attachments().CreateMessageWithAttachments(context.Background(), &store.Message{
		ID:        "msg_2",
		SessionID: "sess_bound",
		Role:      store.RoleUser,
		Content:   "duplicate bind",
		CreatedAt: now.Add(time.Second),
	}, []string{uploaded.ID}, now.Add(time.Second)); !strings.Contains(err.Error(), store.ErrAttachmentBound.Error()) {
		t.Fatalf("rebind got err=%v, want ErrAttachmentBound", err)
	}

	// HTTP POST /messages re-binding an already bound attachment must return 409 Conflict.
	recRebindMsg := h.doJSON(t, http.MethodPost, "/api/v1/sessions/sess_bound/messages", map[string]any{
		"content":        "rebind via API",
		"attachment_ids": []string{uploaded.ID},
	}, true)
	if recRebindMsg.Code != http.StatusConflict || !strings.Contains(recRebindMsg.Body.String(), "attachment_already_bound") {
		t.Fatalf("POST /messages rebind got %d %s, want 409 attachment_already_bound", recRebindMsg.Code, recRebindMsg.Body.String())
	}

	// HTTP DELETE on bound attachment must return 409 Conflict.
	rDel := h.doRequest(http.MethodDelete, uploaded.URL, true, nil)
	if rDel.Code != http.StatusConflict {
		t.Fatalf("DELETE bound attachment got %d, want 409 (body=%s)", rDel.Code, rDel.Body.String())
	}
	if !strings.Contains(rDel.Body.String(), "attachment_already_bound") {
		t.Fatalf("expected attachment_already_bound code, got %s", rDel.Body.String())
	}
}

func TestSecurity_AttachmentDownloadSecurityHeaders(t *testing.T) {
	h := newAttachmentRegressionHarness(t, api.AttachmentConfig{})
	h.createSession(t, "sess_headers")
	pngBytes := makeSecurityTestPNG(t, 24, 16)

	rec := h.uploadFile(t, "sess_headers", `evil"header.png`, "image/png", pngBytes, true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload failed: %d %s", rec.Code, rec.Body.String())
	}
	var uploaded api.AttachmentUploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &uploaded); err != nil {
		t.Fatalf("unmarshal upload: %v", err)
	}

	rGet := h.doRequest(http.MethodGet, uploaded.URL, true, nil)
	if rGet.Code != http.StatusOK {
		t.Fatalf("GET attachment failed: %d %s", rGet.Code, rGet.Body.String())
	}
	if !bytes.Equal(rGet.Body.Bytes(), pngBytes) {
		t.Fatalf("downloaded bytes do not match uploaded PNG")
	}

	// Verify every mandatory security and caching header.
	if ct := rGet.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("Content-Type = %q, want image/png", ct)
	}
	if xcto := rGet.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", xcto)
	}
	if csp := rGet.Header().Get("Content-Security-Policy"); csp != "default-src 'none'; sandbox" {
		t.Errorf("Content-Security-Policy = %q, want default-src 'none'; sandbox", csp)
	}
	if cc := rGet.Header().Get("Cache-Control"); cc != "private, max-age=31536000, immutable" {
		t.Errorf("Cache-Control = %q, want private, max-age=31536000, immutable", cc)
	}
	cd := rGet.Header().Get("Content-Disposition")
	wantCD := fmt.Sprintf(`inline; filename="%s.png"`, uploaded.ID)
	if cd != wantCD {
		t.Errorf("Content-Disposition = %q, want %q", cd, wantCD)
	}
	etag := rGet.Header().Get("ETag")
	if !strings.HasPrefix(etag, `"sha256-`) || !strings.HasSuffix(etag, `"`) {
		t.Errorf("ETag = %q, want quoted sha256 digest", etag)
	}

	// Conditional request with matching ETag must return 304 Not Modified with empty body.
	r304 := h.doRequest(http.MethodGet, uploaded.URL, true, map[string]string{
		"If-None-Match": etag,
	})
	if r304.Code != http.StatusNotModified {
		t.Fatalf("conditional GET with If-None-Match got %d, want 304", r304.Code)
	}
	if r304.Body.Len() != 0 {
		t.Fatalf("304 response must have empty body, got %d bytes", r304.Body.Len())
	}
	_ = attachments.DefaultMaxBytes
}

func TestSecurity_AttachmentVisionGateEnforcedOnAPI(t *testing.T) {
	h := newAttachmentRegressionHarness(t, api.AttachmentConfig{})
	ctx := context.Background()
	pngBytes := makeSecurityTestPNG(t, 16, 16)

	// 1. Session bound to a text-only DeepSeek model must reject attachment uploads with 400 vision_not_supported.
	textProvID := "llm_deepseek_text_only"
	if err := h.store.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:           textProvID,
		Name:         "DeepSeek Text Only",
		ProviderType: store.ProviderTypeDeepSeek,
		WireAPI:      store.WireAPIOpenAIChat,
		AuthType:     store.AuthTypeAPIKey,
		BaseURL:      "https://api.deepseek.com",
		ModelID:      "deepseek-chat",
		Temperature:  0.1,
		MaxToolSteps: 10,
	}); err != nil {
		t.Fatalf("create text-only provider: %v", err)
	}

	now := time.Now().UTC()
	if err := h.store.Sessions().Create(ctx, &store.Session{
		ID:            "sess_text_only",
		Title:         "Text Only Session",
		LLMProviderID: &textProvID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("create text-only session: %v", err)
	}

	rec := h.uploadFile(t, "sess_text_only", "blocked.png", "image/png", pngBytes, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("text-only session upload got status %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "vision_not_supported") {
		t.Fatalf("expected vision_not_supported error code, got %s", rec.Body.String())
	}
	if entries, err := os.ReadDir(filepath.Join(h.attDir, "sess_text_only")); err == nil && len(entries) > 0 {
		t.Fatalf("rejected upload persisted %d files on disk", len(entries))
	}

	// 2. Vision model manually overridden to supports_vision=false must also be blocked.
	disabledVisionID := "llm_gpt4o_vision_off"
	if err := h.store.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:              disabledVisionID,
		Name:            "GPT-4o Vision Disabled",
		ProviderType:    store.ProviderTypeOpenAI,
		WireAPI:         store.WireAPIOpenAIChat,
		AuthType:        store.AuthTypeNone,
		BaseURL:         "https://api.openai.com/v1",
		ModelID:         "gpt-4o",
		Temperature:     0.1,
		MaxToolSteps:    10,
		ExtraConfigJSON: `{"supports_vision":false}`,
	}); err != nil {
		t.Fatalf("create disabled-vision provider: %v", err)
	}
	if err := h.store.Sessions().Create(ctx, &store.Session{
		ID:            "sess_vision_disabled",
		Title:         "Vision Disabled Session",
		LLMProviderID: &disabledVisionID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("create disabled-vision session: %v", err)
	}

	recDisabled := h.uploadFile(t, "sess_vision_disabled", "blocked_override.png", "image/png", pngBytes, true)
	if recDisabled.Code != http.StatusBadRequest || !strings.Contains(recDisabled.Body.String(), "vision_not_supported") {
		t.Fatalf("disabled-vision session upload got %d %s, want 400 vision_not_supported", recDisabled.Code, recDisabled.Body.String())
	}

	// Direct POST /messages with attachment_ids against text-only session must also be rejected with 400 vision_not_supported.
	recTextMsg := h.doJSON(t, http.MethodPost, "/api/v1/sessions/sess_text_only/messages", map[string]any{
		"content":        "bypass upload gate and attach image",
		"attachment_ids": []string{"att_00000000000000000000000000000001"},
	}, true)
	if recTextMsg.Code != http.StatusBadRequest || !strings.Contains(recTextMsg.Body.String(), "vision_not_supported") {
		t.Fatalf("text-only POST /messages with attachment_ids got %d %s, want 400 vision_not_supported", recTextMsg.Code, recTextMsg.Body.String())
	}

	// 3. Text-only model manually overridden to supports_vision=true must be allowed.
	enabledOverrideID := "llm_deepseek_vision_on"
	if err := h.store.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:              enabledOverrideID,
		Name:            "DeepSeek Vision Override",
		ProviderType:    store.ProviderTypeDeepSeek,
		WireAPI:         store.WireAPIOpenAIChat,
		AuthType:        store.AuthTypeAPIKey,
		BaseURL:         "https://api.deepseek.com",
		ModelID:         "deepseek-chat",
		Temperature:     0.1,
		MaxToolSteps:    10,
		ExtraConfigJSON: `{"supports_vision":true}`,
	}); err != nil {
		t.Fatalf("create override-on provider: %v", err)
	}
	if err := h.store.Sessions().Create(ctx, &store.Session{
		ID:            "sess_vision_override_on",
		Title:         "Vision Override On",
		LLMProviderID: &enabledOverrideID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("create override-on session: %v", err)
	}

	recOK := h.uploadFile(t, "sess_vision_override_on", "allowed.png", "image/png", pngBytes, true)
	if recOK.Code != http.StatusCreated {
		t.Fatalf("override-enabled upload got %d %s, want 201", recOK.Code, recOK.Body.String())
	}

	// 4. Fail-closed: deleting default provider so a session has no resolved provider must reject with 400 vision_not_supported.
	if err := h.store.LLMProviders().Delete(ctx, "llm_vision_default"); err != nil {
		t.Fatalf("delete default provider: %v", err)
	}
	h.createSession(t, "sess_no_provider")
	recNoProv := h.uploadFile(t, "sess_no_provider", "no_prov.png", "image/png", pngBytes, true)
	if recNoProv.Code != http.StatusBadRequest || !strings.Contains(recNoProv.Body.String(), "vision_not_supported") {
		t.Fatalf("session without provider got %d %s, want 400 vision_not_supported", recNoProv.Code, recNoProv.Body.String())
	}
}
