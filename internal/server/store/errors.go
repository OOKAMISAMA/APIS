package store

import (
	"errors"

	"github.com/OOKAMISAMA/APIS/internal/server/skills"
)

var (
	ErrNotFound             = errors.New("store: record not found")
	ErrAlreadyExists        = errors.New("store: record already exists")
	ErrIdempotencyKeyExists = errors.New("store: idempotency key already exists")
	ErrInvalidInput        = errors.New("store: invalid input")
	ErrInvalidKey          = errors.New("store: master key must be 32 bytes for AES-256-GCM")
	ErrInvalidCiphertext   = errors.New("store: invalid or corrupted ciphertext")
	ErrInvalidPasswordHash = errors.New("store: invalid argon2id password hash format")
	ErrAttachmentBound        = errors.New("store: attachment already bound to message")
	ErrConflict               = errors.New("store: optimistic concurrency conflict")
	ErrSessionPendingApproval = errors.New("store: session has pending approval command")
	ErrSessionQuotaExceeded = errors.New("store: session attachment quota exceeded")
	ErrStorageQuotaExceeded = errors.New("store: global attachment storage quota exceeded")
	ErrApprovalNotPending   = errors.New("store: external execution is not pending approval")
	ErrApprovalExpired      = errors.New("store: external execution approval expired")
	ErrServiceTokenRevoked  = errors.New("store: service token has been revoked")
	ErrServiceTokenExpired  = errors.New("store: service token has expired")
	ErrScopeForbidden       = errors.New("store: node is outside service token scope")

	ErrSkillEnabledLimitExceeded   = skills.ErrEnabledLimitExceeded
	ErrSkillIndexBudgetExceeded    = skills.ErrIndexBudgetExceeded
	ErrSkillBuiltinDeleteForbidden = skills.ErrBuiltinDeleteForbidden
	ErrSkillBuiltinSlugImmutable   = skills.ErrBuiltinSlugImmutable
	ErrSkillNotBuiltin             = errors.New("store: skill is not a builtin template")
)
