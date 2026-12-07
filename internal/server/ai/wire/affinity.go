package wire

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode/utf8"
)

// DeriveAffinityKey derives a versioned channel affinity key `<session_id>-e<epoch>`
// bounded to maxRunes (when maxRunes > 0). When truncation is required (e.g. OpenAI's
// 64-rune prompt_cache_key limit), it ALWAYS preserves the trailing `-e<epoch>` suffix
// and hashes the session ID so distinct epochs never collide.
func DeriveAffinityKey(sessionID string, epoch int, maxRunes int) string {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" {
		return ""
	}
	if epoch < 0 {
		epoch = 0
	}
	suffix := fmt.Sprintf("-e%d", epoch)
	candidate := trimmed + suffix
	if maxRunes <= 0 || utf8.RuneCountInString(candidate) <= maxRunes {
		return candidate
	}
	return compressWithSuffix(trimmed, suffix, maxRunes)
}

// ClampAffinityKey bounds an already-derived affinity key (or raw session ID) to maxRunes
// while preserving any trailing `-e<digits>` epoch suffix.
func ClampAffinityKey(key string, maxRunes int) string {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" || maxRunes <= 0 {
		return trimmed
	}
	if utf8.RuneCountInString(trimmed) <= maxRunes {
		return trimmed
	}

	base, suffix := splitEpochSuffix(trimmed)
	if suffix == "" {
		return takeFirstRunes(trimmed, maxRunes)
	}
	return compressWithSuffix(base, suffix, maxRunes)
}

func splitEpochSuffix(key string) (base, suffix string) {
	idx := strings.LastIndex(key, "-e")
	if idx <= 0 || idx+2 >= len(key) {
		return key, ""
	}
	digits := key[idx+2:]
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return key, ""
		}
	}
	return key[:idx], key[idx:]
}

func compressWithSuffix(base, suffix string, maxRunes int) string {
	if maxRunes <= 0 {
		return base + suffix
	}
	suffixRunes := utf8.RuneCountInString(suffix)
	if suffixRunes >= maxRunes {
		// Degenerate tiny limit: retain rightmost runes so the epoch digits survive.
		r := []rune(suffix)
		return string(r[len(r)-maxRunes:])
	}

	sum := sha256.Sum256([]byte(base))
	hashHex := hex.EncodeToString(sum[:])

	avail := maxRunes - suffixRunes
	// Prefer `<prefix>_<8-char-hash><suffix>` when space permits.
	const hashLen = 8
	if avail >= hashLen+2 {
		keep := avail - hashLen - 1 // reserve 1 rune for "_"
		prefix := takeFirstRunes(base, keep)
		return prefix + "_" + hashHex[:hashLen] + suffix
	}
	return hashHex[:avail] + suffix
}

func takeFirstRunes(s string, n int) string {
	if n <= 0 || s == "" {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}
