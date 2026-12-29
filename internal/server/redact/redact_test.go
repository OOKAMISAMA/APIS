package redact

import (
	"fmt"
	"strings"
	"testing"
	"time"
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

// TestRedactText_H01_ConfigKeysJSONEscapesYAMLBlocksAndXML verifies H-01:
//   - camelCase/PascalCase (clientSecret, dbPassword), unseparated env prefixes (PGPASSWORD),
//     and infix sensitive roots (AWS_SECRET_ACCESS_KEY) are redacted.
//   - JSON values with escaped quotes/backslashes (\" / \\) are redacted completely without tail leaks.
//   - YAML block scalars (|, |-, |+, >, >-, >+) redact every indented body line.
//   - XML elements (<password>...</password>) and attributes (<property name="password" value="..."/>,
//     any order/case) are redacted completely.
func TestRedactText_H01_ConfigKeysJSONEscapesYAMLBlocksAndXML(t *testing.T) {
	secrets := []string{
		"OAuthSecretValue_987654321",
		"DbPassw0rd!2026",
		"PgSecretPass!77",
		"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		"cdSecretTail",
		"BackslashTailSecret99",
		"YAMLBlockSecret123",
		"YAMLBlockLineTwo456",
		"YAMLClippedSecret789",
		"YAMLFoldedSecret000",
		"XmlTagSecret111",
		"PropSecretRT120",
		"PropReversedSecret222",
		"XmlAttrSecret333",
		"XmlEntryBodySecret444",
	}

	input := strings.Join([]string{
		`{"clientSecret": "OAuthSecretValue_987654321", "status": "ok"}`,
		`dbPassword=DbPassw0rd!2026`,
		`PGPASSWORD=PgSecretPass!77`,
		`AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY`,
		`{"password":"ab\"cdSecretTail","apiKey":"xy\\BackslashTailSecret99"}`,
		"db:",
		"  password: |",
		"    YAMLBlockSecret123",
		"    YAMLBlockLineTwo456",
		"  clientSecret: |-",
		"    YAMLClippedSecret789",
		"  access_token: >-",
		"    YAMLFoldedSecret000",
		"  host: 10.0.0.5",
		`<config><password>XmlTagSecret111</password></config>`,
		`<property name="password" value="PropSecretRT120"/>`,
		`<property VALUE="PropReversedSecret222" NAME="dbPassword"/>`,
		`<datasource dbPassword="XmlAttrSecret333"/>`,
		`<entry key="clientSecret">XmlEntryBodySecret444</entry>`,
	}, "\n")

	out, count := RedactText(input)
	if count < 14 {
		t.Fatalf("expected >= 14 redactions, got %d\noutput:\n%s", count, out)
	}
	for _, sec := range secrets {
		if strings.Contains(out, sec) {
			t.Errorf("H-01 leaked secret %q in output:\n%s", sec, out)
		}
	}

	mustPreserve := []string{
		`{"clientSecret": "[REDACTED]", "status": "ok"}`,
		`dbPassword=[REDACTED]`,
		`PGPASSWORD=[REDACTED]`,
		`AWS_SECRET_ACCESS_KEY=[REDACTED]`,
		`{"password":"[REDACTED]","apiKey":"[REDACTED]"}`,
		"  host: 10.0.0.5",
		`<config><password>[REDACTED]</password></config>`,
		`<property name="password" value="[REDACTED]"/>`,
		`<property VALUE="[REDACTED]" NAME="dbPassword"/>`,
		`<datasource dbPassword="[REDACTED]"/>`,
		`<entry key="clientSecret">[REDACTED]</entry>`,
	}
	for _, want := range mustPreserve {
		if !strings.Contains(out, want) {
			t.Errorf("expected output to contain %q, got:\n%s", want, out)
		}
	}

	// Strictly idempotent on second call.
	second, count2 := RedactText(out)
	if second != out || count2 != 0 {
		t.Fatalf("H-01 not idempotent: count2=%d\nfirst:\n%s\nsecond:\n%s", count2, out, second)
	}
}

// TestRedactText_H02_PEMStateMachineAllVariants verifies H-02:
// Flattened single-line, literal-\n escaped, unclosed, blank-line-after-header,
// short-wrapped, and truncated PEM private key blocks are fully replaced with
// [REDACTED_PRIVATE_KEY] without leaking any key material.
func TestRedactText_H02_PEMStateMachineAllVariants(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		mustNot   []string
		mustKeep  []string
	}{
		{
			name:     "same_line_flattened_unclosed",
			input:    "key=-----BEGIN RSA PRIVATE KEY-----MIIEowIBAAKCAQEART120KEYMATERIAL99887766",
			mustNot:  []string{"MIIEowIBAAKCAQEART120KEYMATERIAL99887766", "BEGIN RSA PRIVATE KEY"},
			mustKeep: []string{"key=[REDACTED_PRIVATE_KEY]"},
		},
		{
			name:     "same_line_flattened_closed",
			input:    "-----BEGIN EC PRIVATE KEY-----MHcCAQEEISECRETKEYBODY-----END EC PRIVATE KEY----- tail_ok",
			mustNot:  []string{"MHcCAQEEISECRETKEYBODY"},
			mustKeep: []string{"[REDACTED_PRIVATE_KEY] tail_ok"},
		},
		{
			name:     "literal_backslash_n_unclosed",
			input:    `{"pem":"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEART120LINE1\nMIIEowIBAAKCAQEART120LINE2"}`,
			mustNot:  []string{"MIIEowIBAAKCAQEART120LINE1", "MIIEowIBAAKCAQEART120LINE2"},
			mustKeep: []string{`{"pem":"[REDACTED_PRIVATE_KEY]"}`},
		},
		{
			name:     "literal_backslash_n_closed",
			input:    `{"pem":"-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhki\n-----END PRIVATE KEY-----","ok":true}`,
			mustNot:  []string{"MIIEvQIBADANBgkqhki"},
			mustKeep: []string{`{"pem":"[REDACTED_PRIVATE_KEY]","ok":true}`},
		},
		{
			name:     "blank_line_after_header_unclosed",
			input:    "-----BEGIN RSA PRIVATE KEY-----\n\nMIIEowIBAAKCAQEART120BLANKLINE\nNextLineKeyMaterial1234\n2026-12-28 INFO kept",
			mustNot:  []string{"MIIEowIBAAKCAQEART120BLANKLINE", "NextLineKeyMaterial1234"},
			mustKeep: []string{"[REDACTED_PRIVATE_KEY]", "2026-12-28 INFO kept"},
		},
		{
			name:     "short_wrapped_lines_unclosed",
			input:    "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIB\nAAKCAQEA\nRT120KEY\nQ==\n2026-12-28 INFO after",
			mustNot:  []string{"MIIEowIB", "AAKCAQEA", "RT120KEY"},
			mustKeep: []string{"[REDACTED_PRIVATE_KEY]", "2026-12-28 INFO after"},
		},
		{
			name:     "truncated_at_32k_line_marker",
			input:    "-----BEGIN RSA PRIVATE KEY-----MIIEowIBAAKCAQEA1234567890[...line truncated]",
			mustNot:  []string{"MIIEowIBAAKCAQEA1234567890"},
			mustKeep: []string{"[REDACTED_PRIVATE_KEY][...line truncated]"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, count := RedactText(tc.input)
			if count < 1 {
				t.Fatalf("expected redaction count >= 1, got 0 (out=%q)", out)
			}
			for _, leak := range tc.mustNot {
				if strings.Contains(out, leak) {
					t.Errorf("H-02 leaked %q in %q", leak, out)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(out, keep) {
					t.Errorf("expected %q in %q", keep, out)
				}
			}
			second, count2 := RedactText(out)
			if second != out || count2 != 0 {
				t.Fatalf("not idempotent: second=(%q, %d)", second, count2)
			}
		})
	}
}

// TestRedactText_H03_URIAndJDBCSpecialCharacterPasswords verifies H-03:
// Unencoded '/', '@', and '\'' inside URI and Oracle JDBC passwords are redacted in full
// using the last '@' as authority/host delimiter without truncation or tail leakage.
func TestRedactText_H03_URIAndJDBCSpecialCharacterPasswords(t *testing.T) {
	cases := []struct {
		input string
		want  string
		leaks []string
	}{
		{
			input: "postgres://appuser:Pa/ssw0rd@10.0.0.5:5432/prod",
			want:  "postgres://appuser:[REDACTED]@10.0.0.5:5432/prod",
			leaks: []string{"Pa/ssw0rd", "ssw0rd"},
		},
		{
			input: "postgres://appuser:p@ssw0rd@10.0.0.5:5432/prod",
			want:  "postgres://appuser:[REDACTED]@10.0.0.5:5432/prod",
			leaks: []string{"p@ssw0rd", "ssw0rd"},
		},
		{
			input: "postgres://appuser:pa'ssw0rd@10.0.0.5:5432/prod",
			want:  "postgres://appuser:[REDACTED]@10.0.0.5:5432/prod",
			leaks: []string{"pa'ssw0rd", "ssw0rd"},
		},
		{
			input: "jdbc:postgresql://appuser:Pa/ssw0rd@10.0.0.5:5432/prod",
			want:  "jdbc:postgresql://appuser:[REDACTED]@10.0.0.5:5432/prod",
			leaks: []string{"Pa/ssw0rd", "ssw0rd"},
		},
		{
			input: "jdbc:oracle:thin:scott/Tiger@2026@10.0.0.6:1521/orcl",
			want:  "jdbc:oracle:thin:scott/[REDACTED]@10.0.0.6:1521/orcl",
			leaks: []string{"Tiger@2026", "2026@10"},
		},
		{
			input: "redis://:Redis/Pass@10.0.0.7:6379/0",
			want:  "redis://:[REDACTED]@10.0.0.7:6379/0",
			leaks: []string{"Redis/Pass", "Pass@"},
		},
	}

	for _, tc := range cases {
		out, count := RedactText(tc.input)
		if out != tc.want || count != 1 {
			t.Errorf("RedactText(%q) = (%q, %d), want (%q, 1)", tc.input, out, count, tc.want)
		}
		for _, leak := range tc.leaks {
			if strings.Contains(out, leak) {
				t.Errorf("H-03 leaked %q in %q", leak, out)
			}
		}
		second, count2 := RedactText(out)
		if second != out || count2 != 0 {
			t.Errorf("H-03 not idempotent for %q: (%q, %d)", tc.input, second, count2)
		}
	}

	// Non-credential HTTP URL with email in path/query must not be falsely redacted.
	safeURL := "https://example.com:8080/users/ops@example.com?contact=ops@example.com"
	if out, count := RedactText(safeURL); out != safeURL || count != 0 {
		t.Errorf("false positive on safe URL: got (%q, %d)", out, count)
	}
}

// TestRedactText_M02_UnifiedTelegramFeishuAndQuerySecrets verifies M-02:
// Telegram bot paths/raw tokens, Feishu hook tokens, and query signature/key/sig/token
// parameters are scrubbed directly in the shared redact kernel.
func TestRedactText_M02_UnifiedTelegramFeishuAndQuerySecrets(t *testing.T) {
	input := strings.Join([]string{
		"tg_url=https://api.telegram.org/bot123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw/sendMessage",
		"tg_raw=987654321:BBHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw",
		"feishu=https://open.feishu.cn/open-apis/bot/v2/hook/feishuHookToken999?signature=QuerySigSecret123&key=QueryKeySecret456&sig=ShortSig7",
	}, "\n")

	out, count := RedactText(input)
	if count < 5 {
		t.Fatalf("expected >= 5 redactions, got %d:\n%s", count, out)
	}
	for _, leak := range []string{
		"123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw",
		"987654321:BBHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw",
		"feishuHookToken999",
		"QuerySigSecret123",
		"QueryKeySecret456",
		"ShortSig7",
	} {
		if strings.Contains(out, leak) {
			t.Errorf("M-02 leaked %q in:\n%s", leak, out)
		}
	}
	second, count2 := RedactText(out)
	if second != out || count2 != 0 {
		t.Fatalf("M-02 not idempotent: count2=%d\n%s", count2, second)
	}
}

// TestRedactText_R2H02_R2M02_PEMShortLowercaseAndLinear100kHeaders verifies:
//   - R2-H-02: Short-wrapped all-lowercase Base64 lines (e.g. "abcd", "efgh") inside a
//     PEM private key block are fully redacted with zero key-body leakage.
//   - R2-M-02: 100,000 forged unclosed `-----BEGIN PRIVATE KEY-----` headers (~2.7 MiB)
//     complete in strictly linear O(n) time (< 500ms) instead of quadratic CPU DoS.
func TestRedactText_R2H02_R2M02_PEMShortLowercaseAndLinear100kHeaders(t *testing.T) {
	// 1. R2-H-02: 4-char all-lowercase Base64 wrapped lines.
	shortPEM := "-----BEGIN RSA PRIVATE KEY-----\nMIIE\nabcd\nefgh\nijkl\nmnop\n"
	out, count := RedactText(shortPEM)
	want := "[REDACTED_PRIVATE_KEY]\n"
	if out != want || count != 1 {
		t.Fatalf("R2-H-02 short lowercase PEM: got (%q, %d), want (%q, 1)", out, count, want)
	}
	for _, leak := range []string{"MIIE", "abcd", "efgh", "ijkl", "mnop"} {
		if strings.Contains(out, leak) {
			t.Errorf("R2-H-02 leaked %q in %q", leak, out)
		}
	}
	if again, count2 := RedactText(out); again != out || count2 != 0 {
		t.Fatalf("R2-H-02 not idempotent: (%q, %d)", again, count2)
	}

	// Encrypted PEM with Proc-Type/DEK-Info + blank line + short lowercase base64.
	encPEM := "-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,0123456789ABCDEF\n\nMIIE\nabcd\nefgh\n2026-12-29 INFO after\n"
	encOut, encCount := RedactText(encPEM)
	if encCount != 1 || strings.Contains(encOut, "abcd") || strings.Contains(encOut, "efgh") || !strings.Contains(encOut, "2026-12-29 INFO after") {
		t.Fatalf("R2-H-02 encrypted PEM mismatch: count=%d out=%q", encCount, encOut)
	}

	// 2. R2-M-02: 100,000 forged unclosed PEM headers (~2.7 MiB) must finish in linear time.
	forged := strings.Repeat("-----BEGIN PRIVATE KEY-----", 100_000)
	start := time.Now()
	forgedOut, forgedCount := RedactText(forged)
	elapsed := time.Since(start)
	t.Logf("R2-M-02 100k forged PEM headers (%d bytes): count=%d elapsed=%v", len(forged), forgedCount, elapsed)
	if forgedCount != 100_000 {
		t.Fatalf("R2-M-02 forged count = %d, want 100000", forgedCount)
	}
	if strings.Contains(forgedOut, "BEGIN PRIVATE KEY") {
		t.Fatalf("R2-M-02 left unredacted PEM header")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("R2-M-02 non-linear latency regression: 100k headers took %v (limit 2s, target <500ms)", elapsed)
	}

	// Also verify newline-separated 100k forged PEM headers stay strictly linear.
	forgedLines := strings.Repeat("-----BEGIN PRIVATE KEY-----\n", 100_000)
	startLines := time.Now()
	_, forgedLinesCount := RedactText(forgedLines)
	elapsedLines := time.Since(startLines)
	t.Logf("R2-M-02 100k newline PEM headers (%d bytes): count=%d elapsed=%v", len(forgedLines), forgedLinesCount, elapsedLines)
	if forgedLinesCount != 100_000 {
		t.Fatalf("R2-M-02 newline forged count = %d, want 100000", forgedLinesCount)
	}
	if elapsedLines > 2*time.Second {
		t.Fatalf("R2-M-02 newline non-linear latency regression: took %v", elapsedLines)
	}
}

// TestRedactText_R2H01_XMLNestedWrapperAndCDATARecursive verifies R2-H-01 / R3-H-01:
// Sensitive XML elements containing nested wrapper tags, CDATA leaves, same-name nesting,
// or unclosed/malformed structures are opaquely replaced with [REDACTED] with strict idempotency.
func TestRedactText_R2H01_XMLNestedWrapperAndCDATARecursive(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    string
		mustNot []string
	}{
		{
			name:    "nested_wrapper_cdata",
			input:   `<config><password><wrap><![CDATA[NestedWrapperR2Secret123]]></wrap></password></config>`,
			want:    `<config><password>[REDACTED]</password></config>`,
			mustNot: []string{"NestedWrapperR2Secret123"},
		},
		{
			name:    "nested_inner_tag",
			input:   `<password><inner>NestedTagR2Secret123</inner></password>`,
			want:    `<password>[REDACTED]</password>`,
			mustNot: []string{"NestedTagR2Secret123"},
		},
		{
			name:    "property_name_password_nested_value_tag",
			input:   `<property name="password"><value>PropValSecret123</value></property>`,
			want:    `<property name="password">[REDACTED]</property>`,
			mustNot: []string{"PropValSecret123"},
		},
		{
			name:    "same_name_nested_sensitive_tags",
			input:   `<secret><secret>DeepSameNameSecret999</secret></secret>`,
			want:    `<secret>[REDACTED]</secret>`,
			mustNot: []string{"DeepSameNameSecret999"},
		},
		{
			name:    "unclosed_sensitive_xml_fail_closed",
			input:   `<config><password><wrap><![CDATA[UnclosedXmlSecret777`,
			want:    `<config><password>[REDACTED]`,
			mustNot: []string{"UnclosedXmlSecret777"},
		},
		{
			name:    "malformed_lt_inside_sensitive_tag_fail_closed",
			input:   `<password>My<BrokenPass456</password>`,
			want:    `<password>[REDACTED]</password>`,
			mustNot: []string{"My<BrokenPass456", "BrokenPass456"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, count := RedactText(tc.input)
			if count < 1 {
				t.Fatalf("expected count >= 1, got 0 (out=%q)", out)
			}
			if out != tc.want {
				t.Fatalf("got %q, want %q", out, tc.want)
			}
			for _, leak := range tc.mustNot {
				if strings.Contains(out, leak) {
					t.Errorf("R2-H-01 leaked %q in %q", leak, out)
				}
			}
			second, count2 := RedactText(out)
			if second != out || count2 != 0 {
				t.Fatalf("R2-H-01 not idempotent: (%q, %d)", second, count2)
			}
		})
	}
}

// TestRedactText_R3H01_R3M02_XMLMultilineUnclosedCommentsAttrsAndLinear10k verifies:
//   - R3-H-01: Multi-line unclosed sensitive XML elements fail-closed at outer ancestor
//     closing tag or EOF; comments and arbitrary nested attributes inside sensitive elements
//     are opaquely replaced with [REDACTED] with zero secret residue and strict idempotency.
//   - R3-M-02: 10,000 unclosed `<password>StraySecretNNNNNN\n` tags followed by a single
//     trailing `</password>` (~280 KB) complete in strictly linear O(n) time (< 200ms).
func TestRedactText_R3H01_R3M02_XMLMultilineUnclosedCommentsAttrsAndLinear10k(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		want     string
		mustNot  []string
		mustKeep []string
	}{
		{
			name:     "multiline_unclosed_bounded_by_ancestor",
			input:    "<config>\n<password>\nMultiLineUnclosedSecretR3\n</config>\n",
			want:     "<config>\n<password>[REDACTED]</config>\n",
			mustNot:  []string{"MultiLineUnclosedSecretR3"},
			mustKeep: []string{"<config>", "</config>"},
		},
		{
			name:    "multiline_unclosed_to_eof",
			input:   "2026-12-29 INFO start\n<password>\nMultiLineUnclosedSecretR3\n2026-12-29 INFO end\n",
			want:    "2026-12-29 INFO start\n<password>[REDACTED]",
			mustNot: []string{"MultiLineUnclosedSecretR3"},
		},
		{
			name:    "comment_inside_sensitive_element",
			input:   `<config><password><!--CommentOldPassR3--></password></config>`,
			want:    `<config><password>[REDACTED]</password></config>`,
			mustNot: []string{"CommentOldPassR3"},
		},
		{
			name:    "comment_with_fake_close_tag_inside_sensitive_element",
			input:   `<config><password><!-- </password> -->RealSecretAfterCommentR3</password></config>`,
			want:    `<config><password>[REDACTED]</password></config>`,
			mustNot: []string{"RealSecretAfterCommentR3"},
		},
		{
			name:    "nested_non_sensitive_attr_note",
			input:   `<password><wrap note="NestedAttrSecretR3"/></password>`,
			want:    `<password>[REDACTED]</password>`,
			mustNot: []string{"NestedAttrSecretR3"},
		},
		{
			name:    "nested_non_sensitive_attr_encoding",
			input:   `<password><wrap encoding="NestedAttrEncodingR3">leaf</wrap></password>`,
			want:    `<password>[REDACTED]</password>`,
			mustNot: []string{"NestedAttrEncodingR3", "leaf"},
		},
		{
			name:     "forged_unrelated_close_tag_ignored_until_ancestor",
			input:    "<config>\n<password>\nBeforeFakeR3</fake>\nAfterFakeR3\n</config>",
			want:     "<config>\n<password>[REDACTED]</config>",
			mustNot:  []string{"BeforeFakeR3", "AfterFakeR3"},
			mustKeep: []string{"</config>"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, count := RedactText(tc.input)
			if count < 1 {
				t.Fatalf("expected count >= 1, got 0 (out=%q)", out)
			}
			if out != tc.want {
				t.Fatalf("got %q, want %q", out, tc.want)
			}
			for _, leak := range tc.mustNot {
				if strings.Contains(out, leak) {
					t.Errorf("R3-H-01 leaked %q in %q", leak, out)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(out, keep) {
					t.Errorf("R3-H-01 missing preserved %q in %q", keep, out)
				}
			}
			second, count2 := RedactText(out)
			if second != out || count2 != 0 {
				t.Fatalf("R3-H-01 not idempotent: (%q, %d)", second, count2)
			}
		})
	}

	// R3-M-02: 10,000 unclosed <password>StraySecretNNNNNN\n + single trailing </password> (~280 KB).
	var b strings.Builder
	b.Grow(10_000*28 + 16)
	for i := 0; i < 10_000; i++ {
		fmt.Fprintf(&b, "<password>StraySecret%06d\n", i)
	}
	b.WriteString("</password>")
	payload := b.String()

	start := time.Now()
	out, count := RedactText(payload)
	elapsed := time.Since(start)
	t.Logf("R3-M-02 10k unclosed XML + trailing </password> (%d bytes): count=%d elapsed=%v", len(payload), count, elapsed)

	if count != 1 {
		t.Fatalf("R3-M-02 count = %d, want 1", count)
	}
	if out != "<password>[REDACTED]" {
		t.Fatalf("R3-M-02 output mismatch: len=%d prefix=%q", len(out), out[:min(len(out), 80)])
	}
	if strings.Contains(out, "StraySecret") {
		t.Fatalf("R3-M-02 leaked StraySecret in output")
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("R3-M-02 non-linear latency regression: 10k unclosed XML took %v (limit 200ms)", elapsed)
	}
	if again, count2 := RedactText(out); again != out || count2 != 0 {
		t.Fatalf("R3-M-02 not idempotent: (%q, %d)", again, count2)
	}
}

// TestRedactText_R2M01_DotlessHostHTTPURLAndUnclosedJSON verifies:
//   - R2-M-01: Dotless-host HTTP(S)/WS(S) URLs with '@' in path/query are not falsely
//     redacted, while real authority credentials on dotless hosts ARE redacted without
//     disturbing '@' in the path.
//   - Observation: Unclosed sensitive JSON double-quoted strings fail closed to line/EOF.
func TestRedactText_R2M01_DotlessHostHTTPURLAndUnclosedJSON(t *testing.T) {
	// 1. Safe dotless-host URL with email in path must remain untouched with count == 0.
	safeURLs := []string{
		"https://host:8443/api/users/alice@example.com",
		"http://internal-svc:8080/v1/users/bob@corp.local?notify=ops@corp.local",
		"ws://gateway:9000/events/alice@example.com",
		"wss://gateway:9443/events/alice@example.com",
		"<config><endpoint>https://host:8443/api/users/alice@example.com</endpoint></config>",
	}
	for _, u := range safeURLs {
		out, count := RedactText(u)
		if out != u || count != 0 {
			t.Errorf("R2-M-01 false positive on %q: got (%q, %d)", u, out, count)
		}
	}

	// 2. Real authority user:pass on dotless host must redact ONLY the password and keep path email intact.
	credURL := "https://admin:SecretPass@host:8443/api/users/alice@example.com"
	wantCredURL := "https://admin:[REDACTED]@host:8443/api/users/alice@example.com"
	gotCred, credCount := RedactText(credURL)
	if gotCred != wantCredURL || credCount != 1 {
		t.Fatalf("R2-M-01 authority credential: got (%q, %d), want (%q, 1)", gotCred, credCount, wantCredURL)
	}
	if again, c2 := RedactText(gotCred); again != gotCred || c2 != 0 {
		t.Fatalf("R2-M-01 not idempotent: (%q, %d)", again, c2)
	}

	// 3. Unclosed sensitive JSON string fails closed to line end / EOF while remaining idempotent.
	unclosedJSON := `{"password":"UnclosedR2SecretValue1234567890`
	gotJSON, jsonCount := RedactText(unclosedJSON)
	wantJSON := `{"password":"[REDACTED]`
	if gotJSON != wantJSON || jsonCount != 1 {
		t.Fatalf("unclosed JSON fail-closed: got (%q, %d), want (%q, 1)", gotJSON, jsonCount, wantJSON)
	}
	if strings.Contains(gotJSON, "UnclosedR2SecretValue1234567890") {
		t.Fatalf("unclosed JSON leaked secret: %q", gotJSON)
	}
	if again, c2 := RedactText(gotJSON); again != gotJSON || c2 != 0 {
		t.Fatalf("unclosed JSON not idempotent: (%q, %d)", again, c2)
	}
}

// TestRedactText_R4H01_SensitiveXMLOwnAttributesAndNamespaces verifies R4-H-01 and
// adjacent XML attribute boundaries:
//   - All non-empty attributes on sensitive XML elements (both self-closing and open tags,
//     regardless of attribute name) are redacted with strict second-pass idempotency.
//   - XML namespace prefixes (prefix:localName) are recognized for both attributes and bodies.
//   - Unquoted attribute values, multiline/whitespace-separated attributes, and unclosed
//     sensitive open tags fail closed cleanly in strictly linear O(n) time.
//   - <property name="password" ...> preserves identifier attributes (name/key) while
//     redacting extra non-identifier attributes such as default="...".
//   - Benign XML containing dotless-host URLs with '@' remains untouched (count == 0).
func TestRedactText_R4H01_SensitiveXMLOwnAttributesAndNamespaces(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		want     string
		minCount int
		mustNot  []string
		mustKeep []string
	}{
		{
			name:     "self_closing_password_value",
			input:    `<password value="SelfClosingSecretR4"/>`,
			want:     `<password value="[REDACTED]"/>`,
			minCount: 1,
			mustNot:  []string{"SelfClosingSecretR4"},
		},
		{
			name:     "open_tag_password_value",
			input:    `<password value="OpenTagAttrSecretR4"></password>`,
			want:     `<password value="[REDACTED]"></password>`,
			minCount: 1,
			mustNot:  []string{"OpenTagAttrSecretR4"},
		},
		{
			name:     "open_tag_password_single_quoted_val",
			input:    `<password val='OpenTagValSecretR4'></password>`,
			want:     `<password val='[REDACTED]'></password>`,
			minCount: 1,
			mustNot:  []string{"OpenTagValSecretR4"},
		},
		{
			name:     "self_closing_secret_value",
			input:    `<secret value="SecretValueR4"/>`,
			want:     `<secret value="[REDACTED]"/>`,
			minCount: 1,
			mustNot:  []string{"SecretValueR4"},
		},
		{
			name:     "open_tag_password_custom_attr",
			input:    `<password data-x="NonSensitiveNameAttrR4"></password>`,
			want:     `<password data-x="[REDACTED]"></password>`,
			minCount: 1,
			mustNot:  []string{"NonSensitiveNameAttrR4"},
		},
		{
			name:     "dual_attr_and_body",
			input:    `<password value="DualAttrSecretR4">DualBodySecretR4</password>`,
			want:     `<password value="[REDACTED]">[REDACTED]</password>`,
			minCount: 2,
			mustNot:  []string{"DualAttrSecretR4", "DualBodySecretR4"},
		},
		{
			name:     "namespaced_self_closing_attr",
			input:    `<sec:password value="NsAttrSecretR4"/>`,
			want:     `<sec:password value="[REDACTED]"/>`,
			minCount: 1,
			mustNot:  []string{"NsAttrSecretR4"},
		},
		{
			name:     "namespaced_body",
			input:    `<ns:secret>NsBodySecretR4</ns:secret>`,
			want:     `<ns:secret>[REDACTED]</ns:secret>`,
			minCount: 1,
			mustNot:  []string{"NsBodySecretR4"},
		},
		{
			name:     "unquoted_attr_value",
			input:    `<password value=UnquotedSecretR4/>`,
			want:     `<password value=[REDACTED]/>`,
			minCount: 1,
			mustNot:  []string{"UnquotedSecretR4"},
		},
		{
			name:     "multiline_whitespace_attr",
			input:    "<PASSWORD\n  VALUE = \"MultilineAttrSecretR4\"\n/>",
			want:     "<PASSWORD\n  VALUE = \"[REDACTED]\"\n/>",
			minCount: 1,
			mustNot:  []string{"MultilineAttrSecretR4"},
		},
		{
			name:     "unclosed_sensitive_open_tag_eof",
			input:    `<password value="UnclosedAttrSecretR4`,
			want:     `<password value="[REDACTED]`,
			minCount: 1,
			mustNot:  []string{"UnclosedAttrSecretR4"},
		},
		{
			name:     "unclosed_sensitive_open_tag_followed_by_next_line",
			input:    "<password value=\"UnclosedLineSecretR4\n<other msg=\"healthy\"/>",
			want:     "<password value=\"[REDACTED]\n<other msg=\"healthy\"/>",
			minCount: 1,
			mustNot:  []string{"UnclosedLineSecretR4"},
			mustKeep: []string{`<other msg="healthy"/>`},
		},
		{
			name:     "unclosed_sensitive_open_tag_missing_gt_only",
			input:    `<password value="NoGTSecretR4"`,
			want:     `<password value="[REDACTED]"`,
			minCount: 1,
			mustNot:  []string{"NoGTSecretR4"},
		},
		{
			name:     "property_name_password_extra_default_attr",
			input:    `<property name="password" default="PropDefaultSecretR4"/>`,
			want:     `<property name="password" default="[REDACTED]"/>`,
			minCount: 1,
			mustNot:  []string{"PropDefaultSecretR4"},
			mustKeep: []string{`name="password"`},
		},
		{
			name:     "property_name_password_value_preserved_behavior",
			input:    `<property name="password" value="PropValSecretR4"/>`,
			want:     `<property name="password" value="[REDACTED]"/>`,
			minCount: 1,
			mustNot:  []string{"PropValSecretR4"},
			mustKeep: []string{`name="password"`},
		},
		{
			name:     "fake_close_in_quote_comment_cdata_still_opaque",
			input:    `<password><wrap x="</password>">InQuoteR4</wrap><!-- </password> -->InCommentR4<![CDATA[</password>]]>InCDataR4</password>`,
			want:     `<password>[REDACTED]</password>`,
			minCount: 1,
			mustNot:  []string{"InQuoteR4", "InCommentR4", "InCDataR4"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, count := RedactText(tc.input)
			if count < tc.minCount {
				t.Fatalf("expected count >= %d, got %d (out=%q)", tc.minCount, count, out)
			}
			if out != tc.want {
				t.Fatalf("got %q, want %q", out, tc.want)
			}
			for _, leak := range tc.mustNot {
				if strings.Contains(out, leak) {
					t.Errorf("R4-H-01 leaked %q in %q", leak, out)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(out, keep) {
					t.Errorf("R4-H-01 missing preserved %q in %q", keep, out)
				}
			}
			second, count2 := RedactText(out)
			if second != out || count2 != 0 {
				t.Fatalf("R4-H-01 not idempotent: (%q, %d)", second, count2)
			}
		})
	}

	// Control case: normal non-sensitive XML with dotless-host URL containing '@' must have 0 redactions.
	benign := `<config><endpoint>https://host:8443/api/users/alice@example.com</endpoint></config>`
	if out, count := RedactText(benign); out != benign || count != 0 {
		t.Fatalf("R4-H-01 false positive on benign XML: got (%q, %d), want (%q, 0)", out, count, benign)
	}

	// Linear O(n) latency check on 5,000 malformed unclosed sensitive & non-sensitive open tags.
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"5k_unclosed_tag_attr", strings.Repeat(`<tag a="unclosed`, 5_000)},
		{"5k_unclosed_tag_attr_with_gt", strings.Repeat(`<tag a="unclosed`, 5_000) + ">"},
		{"5k_unclosed_password_attr_lines", strings.Repeat("<password value=\"UnclosedSecret\n", 5_000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			out, _ := RedactText(tc.payload)
			elapsed := time.Since(start)
			t.Logf("R4-H-01 %s (%d bytes): elapsed=%v", tc.name, len(tc.payload), elapsed)
			if elapsed > 200*time.Millisecond {
				t.Fatalf("R4-H-01 non-linear latency on %s: %v", tc.name, elapsed)
			}
			if strings.Contains(out, "UnclosedSecret") {
				t.Fatalf("R4-H-01 leaked UnclosedSecret in %s", tc.name)
			}
			if again, count2 := RedactText(out); again != out || count2 != 0 {
				t.Fatalf("R4-H-01 %s not idempotent: count2=%d", tc.name, count2)
			}
		})
	}
}
