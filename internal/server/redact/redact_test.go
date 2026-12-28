package redact

import (
	"fmt"
	"strings"
	"testing"
)

func TestRedactText_CoversAllSecretClassesAndIsIdempotent(t *testing.T) {
	pemKey := strings.Join([]string{
		"-----BEGIN RSA PRIVATE KEY-----",
		"MIIEowIBAAKCAQEAtestFakePrivateKeyBody0000111122223333",
		"444455556666777788889999aaaabbbbccccddddeeeeffff",
		"-----END RSA PRIVATE KEY-----",
	}, "\n")
	unclosedPEM := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSj"

	secrets := []string{
		"MIIEowIBAAKCAQEAtestFakePrivateKeyBody0000111122223333",
		"MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSj",
		"tok_bearer_secret_9999",
		"dXNlcjpwYXNzMTIz", // user:pass123
		"YWRtaW46c2VjcmV0", // admin:secret
		"eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyXzEyMyJ9.fakeSigPayload0000",
		"sk-ant-api03-testFakeClaudeKey00001111",
		"sk-proj-testFakeOpenAIKey00001111",
		"AIzaSyFakeGeminiKey0000111122223333",
		"ghp_1234567890abcdef1234567890abcdef",
		"github_pat_11ABCDEF0123456789_abcdefghijklmnop",
		"glpat-abcdef1234567890xyz",
		"AKIAIOSFODNN7EXAMPLE",
		"v1:YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXo=",
		"PgSuperSecret99",
		"RedisPass88",
		"OracleTiger77",
		"MyLogPassword1",
		"MyJsonSecret2",
		"MyYamlToken3",
		"MyApiKeyValue4",
	}

	input := strings.Join([]string{
		"PEM block:",
		pemKey,
		"Truncated PEM:",
		unclosedPEM,
		"Authorization: Bearer tok_bearer_secret_9999",
		"Authorization: Basic dXNlcjpwYXNzMTIz",
		"Standalone Basic YWRtaW46c2VjcmV0",
		"jwt=eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyXzEyMyJ9.fakeSigPayload0000",
		"claude=sk-ant-api03-testFakeClaudeKey00001111",
		"openai=sk-proj-testFakeOpenAIKey00001111",
		"gemini=AIzaSyFakeGeminiKey0000111122223333",
		"gh=ghp_1234567890abcdef1234567890abcdef",
		"gh_fine=github_pat_11ABCDEF0123456789_abcdefghijklmnop",
		"gl=glpat-abcdef1234567890xyz",
		"aws=AKIAIOSFODNN7EXAMPLE",
		"cipher=v1:YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXo=",
		"dsn=postgres://appuser:PgSuperSecret99@10.20.30.40:5432/orders?sslmode=disable",
		"redis=redis://:RedisPass88@10.20.30.41:6379/0",
		"oracle=jdbc:oracle:thin:scott/OracleTiger77@10.20.30.42:1521/orcl",
		"db_password=MyLogPassword1 host=db-01.prod.internal",
		`{"client_secret": "MyJsonSecret2", "api_key": "MyApiKeyValue4", "status": 500}`,
		"access_token: MyYamlToken3",
	}, "\n")

	redacted, count := RedactText(input)
	if count < 18 {
		t.Fatalf("expected >= 18 redactions, got %d\noutput:\n%s", count, redacted)
	}

	for _, s := range secrets {
		if strings.Contains(redacted, s) {
			t.Errorf("RedactText leaked secret %q in output:\n%s", s, redacted)
		}
	}

	// Preserve non-secret structural details around URI / JDBC / JSON / Bearer.
	mustPreserve := []string{
		"Authorization: Bearer [REDACTED]",
		"Authorization: Basic [REDACTED]",
		"Standalone Basic [REDACTED]",
		"postgres://appuser:[REDACTED]@10.20.30.40:5432/orders?sslmode=disable",
		"redis://:[REDACTED]@10.20.30.41:6379/0",
		"jdbc:oracle:thin:scott/[REDACTED]@10.20.30.42:1521/orcl",
		"db_password=[REDACTED] host=db-01.prod.internal",
		`"client_secret": "[REDACTED]"`,
		`"api_key": "[REDACTED]"`,
		`"status": 500`,
		"access_token: [REDACTED]",
		RedactedPrivateKeyPlaceholder,
	}
	for _, want := range mustPreserve {
		if !strings.Contains(redacted, want) {
			t.Errorf("expected output to contain %q, got:\n%s", want, redacted)
		}
	}

	// Second call must be strictly idempotent with count == 0.
	second, secondCount := RedactText(redacted)
	if second != redacted || secondCount != 0 {
		t.Fatalf("RedactText is not idempotent: secondCount=%d\nfirst:\n%s\nsecond:\n%s", secondCount, redacted, second)
	}
}

func TestRedactText_DoesNotFalsePositiveOpsDiagnostics(t *testing.T) {
	opsLog := strings.Join([]string{
		"2026-12-28 10:12:01 ERROR [web-01.prod.internal] 10.20.30.40:8080 -> 192.168.1.55:5432 connection refused",
		"2026-12-28 10:12:02 ERROR [ipv6-node] [2001:db8::1]:443 HTTP/1.1 502 Bad Gateway",
		"2026-12-28 10:12:03 ERROR ORA-01555: snapshot too old: rollback segment number 12 with name \"_SYSSMU12$\" too small",
		"2026-12-28 10:12:04 ERROR ORA-01017: invalid username/password; logon denied",
		"2026-12-28 10:12:05 WARN Basic authentication check skipped for health endpoint /healthz",
		"2026-12-28 10:12:06 ERROR open /var/run/secrets/kubernetes.io/serviceaccount/token: permission denied",
		`2026-12-28 10:12:07 ERROR open C:\etc\apis\secret: access denied`,
		"2026-12-28 10:12:08 ERROR path=/v1/chat/completions status=503 max_tokens=4096 token_count=128 password_length=16",
		"2026-12-28 10:12:09 INFO password=null token=false secret=none",
		"    at com.example.auth.TokenVerifier.verify(TokenVerifier.java:142)",
		"    goroutine 42 [running]: internal/server/auth/token.go:88 +0x1a4",
		"-----BEGIN CERTIFICATE-----",
		"MIICertificateDataNotPrivateKey1234567890abcdef",
		"-----END CERTIFICATE-----",
	}, "\n")

	redacted, count := RedactText(opsLog)
	if count != 0 || redacted != opsLog {
		t.Fatalf("unexpected redaction on clean ops log (count=%d):\nwant:\n%s\ngot:\n%s", count, opsLog, redacted)
	}
}

func TestRedactSecrets_EmptyAndProperties(t *testing.T) {
	if got, count := RedactText(""); got != "" || count != 0 {
		t.Fatalf("RedactText(\"\") = (%q, %d), want (\"\", 0)", got, count)
	}
	if got := RedactSecrets(""); got != "" {
		t.Fatalf("RedactSecrets(\"\") = %q, want \"\"", got)
	}

	line := "spring.datasource.password=SuperSecretDB123 url=jdbc:mysql://app:MySqlPass@10.0.0.8:3306/prod"
	got, count := RedactText(line)
	want := fmt.Sprintf("spring.datasource.password=%s url=jdbc:mysql://app:%s@10.0.0.8:3306/prod", RedactedPlaceholder, RedactedPlaceholder)
	if got != want || count != 2 {
		t.Fatalf("got (%q, %d), want (%q, 2)", got, count, want)
	}
	if again, count2 := RedactText(got); again != got || count2 != 0 {
		t.Fatalf("not idempotent: (%q, %d)", again, count2)
	}
}
