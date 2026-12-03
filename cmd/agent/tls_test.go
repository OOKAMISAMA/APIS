package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/agent/client"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/coder/websocket"
)

type testCertBundle struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	der     []byte
	pemData []byte
}

func generateTestCA(t *testing.T, commonName string) testCertBundle {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatalf("generate CA serial: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-1 * time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            2,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA cert %q: %v", commonName, err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA cert %q: %v", commonName, err)
	}
	return testCertBundle{
		cert:    cert,
		key:     key,
		der:     der,
		pemData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

func generateTestIntermediateCA(t *testing.T, commonName string, parent testCertBundle) testCertBundle {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate intermediate key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatalf("generate intermediate serial: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-1 * time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent.cert, &key.PublicKey, parent.key)
	if err != nil {
		t.Fatalf("create intermediate cert %q: %v", commonName, err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse intermediate cert %q: %v", commonName, err)
	}
	return testCertBundle{
		cert:    cert,
		key:     key,
		der:     der,
		pemData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

func generateTestServerLeaf(t *testing.T, commonName string, dnsNames []string, ips []net.IP, parent testCertBundle) testCertBundle {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatalf("generate leaf serial: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-1 * time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent.cert, &key.PublicKey, parent.key)
	if err != nil {
		t.Fatalf("create leaf cert %q: %v", commonName, err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse leaf cert %q: %v", commonName, err)
	}
	return testCertBundle{
		cert:    cert,
		key:     key,
		der:     der,
		pemData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

func spkiSHA256Bytes(cert *x509.Certificate) [sha256.Size]byte {
	return sha256.Sum256(cert.RawSubjectPublicKeyInfo)
}

func spkiSHA256Base64(cert *x509.Certificate) string {
	sum := spkiSHA256Bytes(cert)
	return base64.StdEncoding.EncodeToString(sum[:])
}

func spkiSHA256Hex(cert *x509.Certificate) string {
	sum := spkiSHA256Bytes(cert)
	return hex.EncodeToString(sum[:])
}

func spkiSHA256ColonHex(cert *x509.Certificate) string {
	h := strings.ToUpper(spkiSHA256Hex(cert))
	parts := make([]string, 0, sha256.Size)
	for i := 0; i < len(h); i += 2 {
		parts = append(parts, h[i:i+2])
	}
	return strings.Join(parts, ":")
}

func startTLSServerWithCert(t *testing.T, cert tls.Certificate) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func dialTLSHandshake(addr string, tlsCfg *tls.Config, serverName string) error {
	cfg := tlsCfg.Clone()
	cfg.ServerName = serverName
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	conn, err := tls.DialWithDialer(dialer, "tcp", addr, cfg)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

func writeTempPEM(t *testing.T, name string, pemData []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, pemData, 0o600); err != nil {
		t.Fatalf("write temp PEM %s: %v", name, err)
	}
	return p
}

func TestBuildTLSConfig_PrivateCAIsolation(t *testing.T) {
	caA := generateTestCA(t, "APIS-Test-CA-A")
	caB := generateTestCA(t, "APIS-Test-CA-B")

	dnsNames := []string{"apis.local"}
	ips := []net.IP{net.ParseIP("127.0.0.1")}

	leafA := generateTestServerLeaf(t, "apis.local", dnsNames, ips, caA)
	leafB := generateTestServerLeaf(t, "apis.local", dnsNames, ips, caB)

	caAPath := writeTempPEM(t, "ca-a.crt", caA.pemData)

	onlyCAAPool := x509.NewCertPool()
	if !onlyCAAPool.AppendCertsFromPEM(caA.pemData) {
		t.Fatal("failed to populate onlyCAAPool")
	}

	// Default: append_system_ca=false -> strictly isolated to CA-A only.
	isolatedTLS, err := buildTLSConfig(AgentTLSConfig{
		CAFile:         caAPath,
		AppendSystemCA: false,
	})
	if err != nil {
		t.Fatalf("buildTLSConfig(isolated): %v", err)
	}
	if isolatedTLS.RootCAs == nil {
		t.Fatal("isolatedTLS.RootCAs must not be nil")
	}
	if !isolatedTLS.RootCAs.Equal(onlyCAAPool) {
		t.Fatal("isolatedTLS.RootCAs.Equal(onlyCAAPool) = false, want true (system cert pool must not be merged)")
	}

	// Handshake with server signed by CA-A must succeed.
	srvA := startTLSServerWithCert(t, tls.Certificate{
		Certificate: [][]byte{leafA.der},
		PrivateKey:  leafA.key,
	})
	if err := dialTLSHandshake(srvA.Listener.Addr().String(), isolatedTLS, "apis.local"); err != nil {
		t.Fatalf("expected handshake with CA-A signed server to succeed, got: %v", err)
	}

	// Handshake with server signed by CA-B (identical hostname & IP SANs) MUST fail.
	srvB := startTLSServerWithCert(t, tls.Certificate{
		Certificate: [][]byte{leafB.der},
		PrivateKey:  leafB.key,
	})
	err = dialTLSHandshake(srvB.Listener.Addr().String(), isolatedTLS, "apis.local")
	if err == nil {
		t.Fatal("expected handshake with CA-B signed server to fail when trusting only CA-A, got nil")
	}
	var unknownAuthErr x509.UnknownAuthorityError
	if !errors.As(err, &unknownAuthErr) {
		t.Fatalf("handshake error with CA-B = %v, want x509.UnknownAuthorityError", err)
	}

	// Explicit append_system_ca=true merges SystemCertPool() with CA-A.
	mergedTLS, err := buildTLSConfig(AgentTLSConfig{
		CAFile:         caAPath,
		AppendSystemCA: true,
	})
	if err != nil {
		t.Fatalf("buildTLSConfig(append_system_ca=true): %v", err)
	}
	if mergedTLS.RootCAs == nil {
		t.Fatal("mergedTLS.RootCAs must not be nil")
	}
	if sysPool, sysErr := x509.SystemCertPool(); sysErr == nil && sysPool != nil && !sysPool.Equal(x509.NewCertPool()) {
		if mergedTLS.RootCAs.Equal(onlyCAAPool) {
			t.Fatal("mergedTLS.RootCAs.Equal(onlyCAAPool) = true, want false when append_system_ca=true and system cert pool is non-empty")
		}
	}
	if err := dialTLSHandshake(srvA.Listener.Addr().String(), mergedTLS, "apis.local"); err != nil {
		t.Fatalf("expected handshake with CA-A signed server to succeed with append_system_ca=true, got: %v", err)
	}
	if err := dialTLSHandshake(srvB.Listener.Addr().String(), mergedTLS, "apis.local"); err == nil {
		t.Fatal("expected handshake with untrusted CA-B signed server to still fail with append_system_ca=true")
	}
}

func TestBuildTLSConfig_SPKIPinning(t *testing.T) {
	rootCA := generateTestCA(t, "APIS-Root-CA")
	interCA := generateTestIntermediateCA(t, "APIS-Intermediate-CA", rootCA)
	decoyCA := generateTestCA(t, "APIS-Decoy-CA")

	dnsNames := []string{"apis.local"}
	ips := []net.IP{net.ParseIP("127.0.0.1")}

	leafDirect := generateTestServerLeaf(t, "apis.local", dnsNames, ips, rootCA)
	leafViaInter := generateTestServerLeaf(t, "apis.local", dnsNames, ips, interCA)
	otherLeaf := generateTestServerLeaf(t, "apis.local", dnsNames, ips, rootCA)

	rootCAPath := writeTempPEM(t, "root-ca.crt", rootCA.pemData)

	srvDirect := startTLSServerWithCert(t, tls.Certificate{
		Certificate: [][]byte{leafDirect.der},
		PrivateKey:  leafDirect.key,
	})
	srvThreeTier := startTLSServerWithCert(t, tls.Certificate{
		Certificate: [][]byte{leafViaInter.der, interCA.der},
		PrivateKey:  leafViaInter.key,
	})
	// Attacker server presents an unpinned leaf signed by rootCA plus an
	// unrelated decoy cert appended to the TLS handshake Certificate message.
	srvWithDecoy := startTLSServerWithCert(t, tls.Certificate{
		Certificate: [][]byte{leafDirect.der, decoyCA.der},
		PrivateKey:  leafDirect.key,
	})

	t.Run("leaf SPKI match across all supported encodings", func(t *testing.T) {
		pinFormats := []struct {
			name string
			pin  string
		}{
			{name: "sha256_slash_base64", pin: "sha256/" + spkiSHA256Base64(leafDirect.cert)},
			{name: "sha256_double_slash_base64", pin: "sha256//" + spkiSHA256Base64(leafDirect.cert)},
			{name: "raw_base64_no_pad", pin: strings.TrimRight(spkiSHA256Base64(leafDirect.cert), "=")},
			{name: "sha256_colon_hex", pin: "sha256:" + spkiSHA256Hex(leafDirect.cert)},
			{name: "colon_separated_upper_hex", pin: spkiSHA256ColonHex(leafDirect.cert)},
			{name: "bare_hex", pin: spkiSHA256Hex(leafDirect.cert)},
		}

		for _, tc := range pinFormats {
			t.Run(tc.name, func(t *testing.T) {
				tlsCfg, err := buildTLSConfig(AgentTLSConfig{
					CAFile:           rootCAPath,
					ServerSPKISHA256: []string{tc.pin},
				})
				if err != nil {
					t.Fatalf("buildTLSConfig(%s): %v", tc.name, err)
				}
				if err := dialTLSHandshake(srvDirect.Listener.Addr().String(), tlsCfg, "apis.local"); err != nil {
					t.Fatalf("handshake failed for matching pin %s: %v", tc.name, err)
				}
			})
		}
	})

	t.Run("rotation list allows active pin alongside backup pin", func(t *testing.T) {
		tlsCfg, err := buildTLSConfig(AgentTLSConfig{
			CAFile: rootCAPath,
			ServerSPKISHA256: []string{
				"sha256/" + spkiSHA256Base64(otherLeaf.cert),
				"sha256/" + spkiSHA256Base64(leafDirect.cert),
			},
		})
		if err != nil {
			t.Fatalf("buildTLSConfig: %v", err)
		}
		if err := dialTLSHandshake(srvDirect.Listener.Addr().String(), tlsCfg, "apis.local"); err != nil {
			t.Fatalf("handshake failed with backup+active pin list: %v", err)
		}
	})

	t.Run("intermediate CA SPKI match passes in three-tier chain", func(t *testing.T) {
		tlsCfg, err := buildTLSConfig(AgentTLSConfig{
			CAFile:           rootCAPath,
			ServerSPKISHA256: []string{"sha256/" + spkiSHA256Base64(interCA.cert)},
		})
		if err != nil {
			t.Fatalf("buildTLSConfig: %v", err)
		}
		if err := dialTLSHandshake(srvThreeTier.Listener.Addr().String(), tlsCfg, "apis.local"); err != nil {
			t.Fatalf("handshake failed for matching intermediate CA SPKI pin: %v", err)
		}
	})

	t.Run("root CA SPKI alone does not satisfy leaf-or-intermediate pin check", func(t *testing.T) {
		tlsCfg, err := buildTLSConfig(AgentTLSConfig{
			CAFile:           rootCAPath,
			ServerSPKISHA256: []string{"sha256/" + spkiSHA256Base64(rootCA.cert)},
		})
		if err != nil {
			t.Fatalf("buildTLSConfig: %v", err)
		}
		err = dialTLSHandshake(srvThreeTier.Listener.Addr().String(), tlsCfg, "apis.local")
		if err == nil {
			t.Fatal("expected handshake to fail when only root CA SPKI is pinned, got nil")
		}
		if !errors.Is(err, errSPKIPinMismatch) {
			t.Fatalf("err = %v, want errors.Is(_, errSPKIPinMismatch)", err)
		}
	})

	t.Run("mismatched SPKI rejects even valid CA-signed cert", func(t *testing.T) {
		tlsCfg, err := buildTLSConfig(AgentTLSConfig{
			CAFile:           rootCAPath,
			ServerSPKISHA256: []string{"sha256/" + spkiSHA256Base64(otherLeaf.cert)},
		})
		if err != nil {
			t.Fatalf("buildTLSConfig: %v", err)
		}
		err = dialTLSHandshake(srvDirect.Listener.Addr().String(), tlsCfg, "apis.local")
		if err == nil {
			t.Fatal("expected handshake to fail for mismatched SPKI pin, got nil")
		}
		if !errors.Is(err, errSPKIPinMismatch) {
			t.Fatalf("err = %v, want errors.Is(_, errSPKIPinMismatch)", err)
		}
	})

	t.Run("unverified extra decoy cert in TLS handshake cannot bypass SPKI pin", func(t *testing.T) {
		tlsCfg, err := buildTLSConfig(AgentTLSConfig{
			CAFile:           rootCAPath,
			ServerSPKISHA256: []string{"sha256/" + spkiSHA256Base64(decoyCA.cert)},
		})
		if err != nil {
			t.Fatalf("buildTLSConfig: %v", err)
		}
		err = dialTLSHandshake(srvWithDecoy.Listener.Addr().String(), tlsCfg, "apis.local")
		if err == nil {
			t.Fatal("expected handshake to reject unverified decoy cert SPKI, got nil")
		}
		if !errors.Is(err, errSPKIPinMismatch) {
			t.Fatalf("err = %v, want errors.Is(_, errSPKIPinMismatch)", err)
		}
	})
}

func TestBuildTLSConfig_InvalidSPKIPinRejected(t *testing.T) {
	badPins := []string{
		"",
		"   ",
		"sha256/",
		"sha256/not-valid-base64!!!",
		"sha256/AAAA", // too short
		"sha256:deadbeef",
		"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
	}
	for _, bad := range badPins {
		if _, err := buildTLSConfig(AgentTLSConfig{ServerSPKISHA256: []string{bad}}); err == nil {
			t.Fatalf("expected buildTLSConfig to reject invalid pin %q, got nil", bad)
		}
	}
}

func TestParseSPKISHA256Pin_Base64StartingWithSlash(t *testing.T) {
	// First byte 0xff produces Base64 starting with '/' ("/w...=").
	var want [sha256.Size]byte
	for i := range want {
		want[i] = byte(0xff - i)
	}
	b64 := base64.StdEncoding.EncodeToString(want[:])
	if !strings.HasPrefix(b64, "/") {
		t.Fatalf("expected test digest base64 to start with '/', got %q", b64)
	}
	rawB64 := strings.TrimRight(b64, "=")

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "sha256_slash_padded", raw: "sha256/" + b64},
		{name: "sha256_double_slash_padded", raw: "sha256//" + b64},
		{name: "sha256_slash_unpadded", raw: "sha256/" + rawB64},
		{name: "sha256_double_slash_unpadded", raw: "sha256//" + rawB64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSPKISHA256Pin(tc.raw)
			if err != nil {
				t.Fatalf("parseSPKISHA256Pin(%q): %v", tc.raw, err)
			}
			if got != want {
				t.Fatalf("decoded digest mismatch for %q", tc.raw)
			}
		})
	}
}

func TestBuildTLSConfig_SPKIPinPreservedAcrossClientClone(t *testing.T) {
	caA := generateTestCA(t, "APIS-Client-CA-A")
	leafA := generateTestServerLeaf(t, "127.0.0.1", nil, []net.IP{net.ParseIP("127.0.0.1")}, caA)
	otherLeaf := generateTestServerLeaf(t, "127.0.0.1", nil, []net.IP{net.ParseIP("127.0.0.1")}, caA)
	caAPath := writeTempPEM(t, "client-ca-a.crt", caA.pemData)

	authDone := make(chan struct{}, 2)
	var httpUpgradeHits atomic.Int32
	wssSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpUpgradeHits.Add(1)
		if r.URL.Path != "/api/v1/agent/ws" {
			http.NotFound(w, r)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()

		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		env, err := protocol.UnmarshalEnvelope(data)
		if err != nil || env.Type != protocol.TypeAuthHello {
			return
		}
		var hello protocol.AuthHelloPayload
		if err := env.DecodePayload(&hello); err != nil {
			return
		}
		key, err := protocol.DeriveAuthKey("sec-pin-ok")
		if err != nil {
			return
		}
		srvNonce, _ := protocol.GenerateNonceHex()
		srvTime := time.Now().UnixMilli()
		chEnv, _ := protocol.NewEnvelope("ch-1", protocol.TypeAuthChallenge, srvTime, protocol.AuthChallengePayload{
			ServerNonce: srvNonce,
			ServerTime:  srvTime,
			ServerProof: protocol.ComputeServerProof(key, hello.NodeID, hello.ClientNonce, srvNonce, srvTime),
		})
		rawCh, _ := protocol.MarshalEnvelope(chEnv)
		if err := conn.Write(r.Context(), websocket.MessageText, rawCh); err != nil {
			return
		}
		_, reqData, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		reqEnv, err := protocol.UnmarshalEnvelope(reqData)
		if err != nil || reqEnv.Type != protocol.TypeAuthReq {
			return
		}
		var authReq protocol.AuthReqPayload
		if err := reqEnv.DecodePayload(&authReq); err != nil {
			return
		}
		if !protocol.VerifyClientProof(key, hello.NodeID, hello.ClientNonce, srvNonce, srvTime, authReq.ClientProof) {
			return
		}
		ack, _ := protocol.NewEnvelope("ack-1", protocol.TypeAuthAck, time.Now().UnixMilli(), protocol.AuthAckPayload{
			OK:                   true,
			HeartbeatIntervalSec: 15,
			ServerTime:           time.Now().UnixMilli(),
			AuthMode:             protocol.AuthModeChallengeV1,
		})
		rawAck, _ := protocol.MarshalEnvelope(ack)
		_ = conn.Write(r.Context(), websocket.MessageText, rawAck)
		select {
		case authDone <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	wssSrv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{leafA.der}, PrivateKey: leafA.key}},
	}
	wssSrv.StartTLS()
	defer wssSrv.Close()

	wssURL := "wss" + strings.TrimPrefix(wssSrv.URL, "https") + "/api/v1/agent/ws"

	// 1) Matching SPKI pin must allow WSS authentication through client.New (after TLSConfig.Clone).
	matchingTLS, err := buildTLSConfig(AgentTLSConfig{
		CAFile:           caAPath,
		ServerSPKISHA256: []string{"sha256/" + spkiSHA256Base64(leafA.cert)},
	})
	if err != nil {
		t.Fatalf("buildTLSConfig(matching): %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	authOK := make(chan struct{}, 1)
	testPubKey := testEd25519PubKeyB64(t)
	cli, err := client.New(client.Config{
		ServerURL:        wssURL,
		NodeID:           "node-pin-ok",
		NodeSecret:       "sec-pin-ok",
		ServerPublicKeys: []string{testPubKey},
		TLSConfig:        matchingTLS,
		OnAuthSuccess: func(protocol.AuthAckPayload) {
			select {
			case authOK <- struct{}{}:
			default:
			}
			cancel()
		},
	})
	if err != nil {
		t.Fatalf("client.New(matching): %v", err)
	}
	_ = cli.Run(ctx)
	select {
	case <-authOK:
	default:
		t.Fatal("expected WSS client with matching SPKI pin to authenticate successfully")
	}
	if hits := httpUpgradeHits.Load(); hits < 1 {
		t.Fatalf("expected at least 1 HTTP/WS upgrade request for matching SPKI pin, got %d", hits)
	}

	// 2) Mismatched SPKI pin must reject at TLS handshake BEFORE any HTTP/WS upgrade
	//    even when cli2 holds the valid matching NodeSecret ("sec-pin-ok").
	httpUpgradeHits.Store(0)
	wrongTLS, err := buildTLSConfig(AgentTLSConfig{
		CAFile:           caAPath,
		ServerSPKISHA256: []string{"sha256/" + spkiSHA256Base64(otherLeaf.cert)},
	})
	if err != nil {
		t.Fatalf("buildTLSConfig(wrong): %v", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel2()

	var authUnexpected bool
	cli2, err := client.New(client.Config{
		ServerURL:               wssURL,
		NodeID:                  "node-pin-bad",
		NodeSecret:              "sec-pin-ok",
		ServerPublicKeys:        []string{testPubKey},
		TLSConfig:               wrongTLS,
		DialTimeout:             300 * time.Millisecond,
		BackoffBase:             200 * time.Millisecond,
		BackoffMax:              200 * time.Millisecond,
		WSSFallbackFailureCount: 10,
		OnAuthSuccess: func(protocol.AuthAckPayload) {
			authUnexpected = true
			cancel2()
		},
	})
	if err != nil {
		t.Fatalf("client.New(wrong): %v", err)
	}
	_ = cli2.Run(ctx2)
	if authUnexpected {
		t.Fatal("SECURITY FAILURE: WSS client authenticated despite mismatched SPKI pin")
	}
	if hits := httpUpgradeHits.Load(); hits != 0 {
		t.Fatalf("SECURITY FAILURE: server received %d HTTP/WS upgrade request(s) despite mismatched SPKI pin; want 0 (must be rejected at TLS handshake)", hits)
	}
}
