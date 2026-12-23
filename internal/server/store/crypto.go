package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	aes256KeyBytes   = 32
	ciphertextPrefix = "v1:"
)

// Encryptor provides authenticated AES-256-GCM encryption and decryption for
// sensitive stored secrets such as LLM provider API keys.
type Encryptor struct {
	gcm cipher.AEAD
}

// NewEncryptor initializes an AES-256-GCM Encryptor from a 32-byte master key.
func NewEncryptor(masterKey []byte) (*Encryptor, error) {
	if len(masterKey) != aes256KeyBytes {
		return nil, fmt.Errorf("new encryptor (got %d bytes): %w", len(masterKey), ErrInvalidKey)
	}

	keyCopy := make([]byte, aes256KeyBytes)
	copy(keyCopy, masterKey)

	block, err := aes.NewCipher(keyCopy)
	if err != nil {
		return nil, fmt.Errorf("create aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create gcm: %w", err)
	}
	return &Encryptor{gcm: gcm}, nil
}

// NewEncryptorFromHex decodes a 64-character hex string into a 32-byte master key.
func NewEncryptorFromHex(hexKey string) (*Encryptor, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(hexKey))
	if err != nil {
		return nil, fmt.Errorf("decode hex master key: %w", ErrInvalidKey)
	}
	return NewEncryptor(raw)
}

// Encrypt encrypts plaintext using AES-256-GCM with a random 12-byte nonce.
func (e *Encryptor) Encrypt(plaintext string) (string, error) {
	if e == nil || e.gcm == nil {
		return "", fmt.Errorf("encrypt: %w", ErrInvalidKey)
	}

	nonce := make([]byte, e.gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}

	sealed := e.gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return ciphertextPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt validates and decrypts a ciphertext produced by Encrypt.
func (e *Encryptor) Decrypt(encoded string) (string, error) {
	if e == nil || e.gcm == nil {
		return "", fmt.Errorf("decrypt: %w", ErrInvalidKey)
	}
	if !strings.HasPrefix(encoded, ciphertextPrefix) {
		return "", fmt.Errorf("decrypt: missing version prefix: %w", ErrInvalidCiphertext)
	}

	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(encoded, ciphertextPrefix))
	if err != nil {
		return "", fmt.Errorf("decrypt base64: %w", ErrInvalidCiphertext)
	}

	nonceSize := e.gcm.NonceSize()
	if len(raw) < nonceSize {
		return "", fmt.Errorf("decrypt: payload shorter than nonce: %w", ErrInvalidCiphertext)
	}

	nonce, ciphertext := raw[:nonceSize], raw[nonceSize:]
	plaintext, err := e.gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("decrypt open: %w", ErrInvalidCiphertext)
	}
	return string(plaintext), nil
}

// Argon2Params configures Argon2id key derivation parameters.
type Argon2Params struct {
	Memory      uint32
	Iterations  uint32
	Parallelism uint8
	SaltLength  uint32
	KeyLength   uint32
}

// DefaultArgon2Params returns recommended Argon2id parameters for server-side
// single-admin password hashing.
func DefaultArgon2Params() Argon2Params {
	return Argon2Params{
		Memory:      64 * 1024, // 64 MiB
		Iterations:  3,
		Parallelism: 2,
		SaltLength:  16,
		KeyLength:   32,
	}
}

// HashPassword hashes password with Argon2id using DefaultArgon2Params and
// returns a PHC-formatted encoded string.
func HashPassword(password string) (string, error) {
	return HashPasswordWithParams(password, DefaultArgon2Params())
}

// HashPasswordWithParams hashes password using explicit Argon2id parameters.
func HashPasswordWithParams(password string, params Argon2Params) (string, error) {
	if password == "" {
		return "", fmt.Errorf("hash password: empty password: %w", ErrInvalidInput)
	}
	if params.Memory == 0 || params.Iterations == 0 || params.Parallelism == 0 || params.SaltLength == 0 || params.KeyLength == 0 {
		return "", fmt.Errorf("hash password: zero argon2 parameter: %w", ErrInvalidInput)
	}

	salt := make([]byte, params.SaltLength)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}

	hash := argon2.IDKey([]byte(password), salt, params.Iterations, params.Memory, params.Parallelism, params.KeyLength)
	b64Salt := base64.RawStdEncoding.EncodeToString(salt)
	b64Hash := base64.RawStdEncoding.EncodeToString(hash)

	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, params.Memory, params.Iterations, params.Parallelism, b64Salt, b64Hash), nil
}

// VerifyPassword verifies a plaintext password against a PHC-formatted Argon2id hash.
func VerifyPassword(password, encodedHash string) (bool, error) {
	params, salt, expectedHash, err := parseArgon2PHC(encodedHash)
	if err != nil {
		return false, err
	}
	if password == "" {
		return false, nil
	}

	actualHash := argon2.IDKey([]byte(password), salt, params.Iterations, params.Memory, params.Parallelism, params.KeyLength)
	if len(actualHash) != len(expectedHash) {
		return false, nil
	}
	return subtle.ConstantTimeCompare(actualHash, expectedHash) == 1, nil
}

func parseArgon2PHC(encodedHash string) (Argon2Params, []byte, []byte, error) {
	var zero Argon2Params
	parts := strings.Split(encodedHash, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return zero, nil, nil, fmt.Errorf("parse phc header: %w", ErrInvalidPasswordHash)
	}

	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return zero, nil, nil, fmt.Errorf("parse phc version: %w", ErrInvalidPasswordHash)
	}

	paramParts := strings.Split(parts[3], ",")
	if len(paramParts) != 3 {
		return zero, nil, nil, fmt.Errorf("parse phc params: %w", ErrInvalidPasswordHash)
	}

	memStr, okMem := strings.CutPrefix(paramParts[0], "m=")
	iterStr, okIter := strings.CutPrefix(paramParts[1], "t=")
	parStr, okPar := strings.CutPrefix(paramParts[2], "p=")
	if !okMem || !okIter || !okPar {
		return zero, nil, nil, fmt.Errorf("parse phc param keys: %w", ErrInvalidPasswordHash)
	}

	memory, err := strconv.ParseUint(memStr, 10, 32)
	if err != nil || memory == 0 {
		return zero, nil, nil, fmt.Errorf("parse phc memory: %w", ErrInvalidPasswordHash)
	}
	iterations, err := strconv.ParseUint(iterStr, 10, 32)
	if err != nil || iterations == 0 {
		return zero, nil, nil, fmt.Errorf("parse phc iterations: %w", ErrInvalidPasswordHash)
	}
	parallelism, err := strconv.ParseUint(parStr, 10, 8)
	if err != nil || parallelism == 0 {
		return zero, nil, nil, fmt.Errorf("parse phc parallelism: %w", ErrInvalidPasswordHash)
	}

	salt, err := base64.RawStdEncoding.Strict().DecodeString(parts[4])
	if err != nil || len(salt) == 0 {
		return zero, nil, nil, fmt.Errorf("decode phc salt: %w", ErrInvalidPasswordHash)
	}
	hash, err := base64.RawStdEncoding.Strict().DecodeString(parts[5])
	if err != nil || len(hash) == 0 {
		return zero, nil, nil, fmt.Errorf("decode phc hash: %w", ErrInvalidPasswordHash)
	}

	return Argon2Params{
		Memory:      uint32(memory),
		Iterations:  uint32(iterations),
		Parallelism: uint8(parallelism),
		SaltLength:  uint32(len(salt)),
		KeyLength:   uint32(len(hash)),
	}, salt, hash, nil
}

// HashNodeSecret returns the lowercase SHA-256 hex digest of a node secret.
func HashNodeSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// VerifyNodeSecret performs a constant-time comparison between a raw node secret
// and a stored SHA-256 hex digest.
func VerifyNodeSecret(secret, expectedHashHex string) bool {
	if secret == "" || expectedHashHex == "" {
		return false
	}
	actual := HashNodeSecret(secret)
	expected := strings.ToLower(strings.TrimSpace(expectedHashHex))
	if len(actual) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1
}

// HashServiceToken returns the lowercase SHA-256 hex digest of a raw Agent Service Token.
func HashServiceToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

// VerifyServiceTokenHash performs a constant-time comparison between a computed
// SHA-256 hex digest and a stored token_hash hex digest.
func VerifyServiceTokenHash(actualHashHex, expectedHashHex string) bool {
	actual := strings.ToLower(strings.TrimSpace(actualHashHex))
	expected := strings.ToLower(strings.TrimSpace(expectedHashHex))
	if actual == "" || expected == "" || len(actual) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1
}
