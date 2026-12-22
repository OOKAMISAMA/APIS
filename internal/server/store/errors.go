package store

import "errors"

var (
	ErrNotFound            = errors.New("store: record not found")
	ErrAlreadyExists       = errors.New("store: record already exists")
	ErrInvalidInput        = errors.New("store: invalid input")
	ErrInvalidKey          = errors.New("store: master key must be 32 bytes for AES-256-GCM")
	ErrInvalidCiphertext    = errors.New("store: invalid or corrupted ciphertext")
	ErrInvalidPasswordHash  = errors.New("store: invalid argon2id password hash format")
	ErrAttachmentBound      = errors.New("store: attachment already bound to message")
	ErrConflict             = errors.New("store: optimistic concurrency conflict")
	ErrSessionQuotaExceeded = errors.New("store: session attachment quota exceeded")
	ErrStorageQuotaExceeded = errors.New("store: global attachment storage quota exceeded")
)
