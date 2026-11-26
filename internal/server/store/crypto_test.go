package store

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func TestAES256GCMEncryptor(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	enc, err := NewEncryptor(key)
	if err != nil {
		t.Fatalf("NewEncryptor() unexpected error: %v", err)
	}

	// Mutating original slice must not affect Encryptor's internal copy.
	key[0] = 0x00

	for _, plaintext := range []string{"", "sk-apis-secret-123456", "中文密钥🔐-test"} {
		c1, err := enc.Encrypt(plaintext)
		if err != nil {
			t.Fatalf("Encrypt(%q) error: %v", plaintext, err)
		}
		c2, err := enc.Encrypt(plaintext)
		if err != nil {
			t.Fatalf("Encrypt(%q) second call error: %v", plaintext, err)
		}
		if c1 == c2 {
			t.Fatalf("expected distinct ciphertexts due to random nonce, got identical %q", c1)
		}

		got, err := enc.Decrypt(c1)
		if err != nil {
			t.Fatalf("Decrypt() error: %v", err)
		}
		if got != plaintext {
			t.Fatalf("Decrypt() = %q, want %q", got, plaintext)
		}
	}

	t.Run("hex constructor and key validation", func(t *testing.T) {
		hexKey := hex.EncodeToString(bytes.Repeat([]byte{0xAB}, 32))
		hexEnc, err := NewEncryptorFromHex(hexKey)
		if err != nil {
			t.Fatalf("NewEncryptorFromHex() unexpected error: %v", err)
		}
		sealed, err := hexEnc.Encrypt("sk-test")
		if err != nil {
			t.Fatalf("Encrypt() error: %v", err)
		}
		plain, err := hexEnc.Decrypt(sealed)
		if err != nil || plain != "sk-test" {
			t.Fatalf("Decrypt() = %q, err=%v", plain, err)
		}

		if _, err := NewEncryptor([]byte("short")); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("NewEncryptor(short) err = %v, want ErrInvalidKey", err)
		}
		if _, err := NewEncryptorFromHex("zzzz"); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("NewEncryptorFromHex(bad hex) err = %v, want ErrInvalidKey", err)
		}
		if _, err := NewEncryptorFromHex("abcd"); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("NewEncryptorFromHex(short) err = %v, want ErrInvalidKey", err)
		}
	})

	t.Run("tampered, malformed, and wrong-key ciphertext", func(t *testing.T) {
		sealed, err := enc.Encrypt("sensitive-api-key")
		if err != nil {
			t.Fatalf("Encrypt() error: %v", err)
		}

		// Flip the last character of ciphertext.
		tampered := sealed[:len(sealed)-1] + "A"
		if tampered == sealed {
			tampered = sealed[:len(sealed)-1] + "B"
		}
		if _, err := enc.Decrypt(tampered); !errors.Is(err, ErrInvalidCiphertext) {
			t.Fatalf("Decrypt(tampered) err = %v, want ErrInvalidCiphertext", err)
		}

		for _, bad := range []string{"", "noprefix", "v1:!!!not-base64!!!", "v1:AAAA"} {
			if _, err := enc.Decrypt(bad); !errors.Is(err, ErrInvalidCiphertext) {
				t.Fatalf("Decrypt(%q) err = %v, want ErrInvalidCiphertext", bad, err)
			}
		}

		otherEnc, err := NewEncryptor(bytes.Repeat([]byte{0x99}, 32))
		if err != nil {
			t.Fatalf("NewEncryptor(other) error: %v", err)
		}
		if _, err := otherEnc.Decrypt(sealed); !errors.Is(err, ErrInvalidCiphertext) {
			t.Fatalf("Decrypt(wrong key) err = %v, want ErrInvalidCiphertext", err)
		}
	})
}

func TestArgon2idPasswordHashing(t *testing.T) {
	hash1, err := HashPassword("CorrectHorseBatteryStaple!")
	if err != nil {
		t.Fatalf("HashPassword() error: %v", err)
	}
	if !strings.HasPrefix(hash1, "$argon2id$v=19$") {
		t.Fatalf("unexpected PHC prefix in %q", hash1)
	}

	ok, err := VerifyPassword("CorrectHorseBatteryStaple!", hash1)
	if err != nil {
		t.Fatalf("VerifyPassword(correct) error: %v", err)
	}
	if !ok {
		t.Fatalf("VerifyPassword(correct) = false, want true")
	}

	ok, err = VerifyPassword("wrong-password", hash1)
	if err != nil {
		t.Fatalf("VerifyPassword(wrong) error: %v", err)
	}
	if ok {
		t.Fatalf("VerifyPassword(wrong) = true, want false")
	}

	// Lightweight params for quick edge-case checks (salt uniqueness & error paths).
	fastParams := Argon2Params{
		Memory:      8 * 1024,
		Iterations:  1,
		Parallelism: 1,
		SaltLength:  16,
		KeyLength:   32,
	}
	hA, err := HashPasswordWithParams("pw", fastParams)
	if err != nil {
		t.Fatalf("HashPasswordWithParams() error: %v", err)
	}
	hB, err := HashPasswordWithParams("pw", fastParams)
	if err != nil {
		t.Fatalf("HashPasswordWithParams() second error: %v", err)
	}
	if hA == hB {
		t.Fatalf("expected unique salts for identical passwords")
	}

	if _, err := HashPassword(""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("HashPassword(empty) err = %v, want ErrInvalidInput", err)
	}
	if _, err := HashPasswordWithParams("pw", Argon2Params{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("HashPasswordWithParams(zero) err = %v, want ErrInvalidInput", err)
	}

	for _, badHash := range []string{
		"",
		"$bcrypt$v=19$m=65536,t=3,p=2$aaaa$bbbb",
		"$argon2id$v=18$m=65536,t=3,p=2$aaaa$bbbb",
		"$argon2id$v=19$m=0,t=3,p=2$aaaa$bbbb",
		"$argon2id$v=19$m=65536,t=3,p=2$!bad!$bbbb",
	} {
		if ok, err := VerifyPassword("pw", badHash); ok || !errors.Is(err, ErrInvalidPasswordHash) {
			t.Fatalf("VerifyPassword(%q) = (%v, %v), want (false, ErrInvalidPasswordHash)", badHash, ok, err)
		}
	}
}

func TestNodeSecretHashing(t *testing.T) {
	secret := "sec_9f8a7b6c5d4e3f2a1b0c"
	digest := HashNodeSecret(secret)
	if len(digest) != 64 {
		t.Fatalf("expected 64-char SHA-256 hex digest, got %d (%q)", len(digest), digest)
	}
	if !VerifyNodeSecret(secret, digest) {
		t.Fatalf("VerifyNodeSecret(exact) = false, want true")
	}
	if !VerifyNodeSecret(secret, strings.ToUpper(digest)) {
		t.Fatalf("VerifyNodeSecret(uppercase) = false, want true")
	}
	if VerifyNodeSecret("wrong", digest) {
		t.Fatalf("VerifyNodeSecret(wrong) = true, want false")
	}
	if VerifyNodeSecret("", digest) || VerifyNodeSecret(secret, "") {
		t.Fatalf("VerifyNodeSecret(empty) = true, want false")
	}
}
