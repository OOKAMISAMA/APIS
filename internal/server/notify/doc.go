// Package notify implements APIS's asynchronous, SSRF-hardened event notification bus.
//
// Engineering and security invariants:
//   - All channel target URLs and signing secrets are stored encrypted with AES-256-GCM
//     via store.Encryptor and decrypted only immediately prior to outbound dispatch.
//   - List echoes and delivery error messages pass through redact.go so plaintext URL
//     path tokens, query parameters, Bark keys, DingTalk signatures, Telegram bot tokens,
//     and signing secrets are never persisted or exposed.
//   - Every outbound HTTP request goes through netguard.SafeRoundTripper under PolicyStrict
//     with DisableRedirects, permanent Layer 1 IMDS/link-local blocking, a 10s per-attempt
//     timeout, and a 4 KiB response body cap. HTTP 3xx responses are treated as SSRF
//     redirect-block failures and never retried.
//   - Callers enqueue events non-blockingly into a bounded queue (256); HTTP I/O is never
//     performed while holding in-memory mutexes or SQLite transactions.
package notify
