package skills

import (
	"errors"
	"time"
)

// Source identifies the provenance of an Ops Skill record.
type Source string

const (
	SourceBuiltin  Source = "builtin"
	SourceCustom   Source = "custom"
	SourceImported Source = "imported"
)

// IsValid reports whether s is one of the recognized skill sources.
func (s Source) IsValid() bool {
	switch s {
	case SourceBuiltin, SourceCustom, SourceImported:
		return true
	default:
		return false
	}
}

// Validation and Tier 0 budget limits defined by the Phase 2A specification.
const (
	MaxEnabledSkills    = 50
	MaxIndexRunes       = 4000
	MaxBodyRunes        = 16000
	MaxImportBytes      = 64 * 1024
	MaxNameRunes        = 80
	MaxDescriptionRunes = 160
	MaxTags             = 10
	MaxTagRunes         = 32
	MinSlugLen          = 3
	MaxSlugLen          = 64
)

// Exported sentinel errors for callers to match via errors.Is.
var (
	ErrInvalidSlug            = errors.New("skills: invalid slug (must match ^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$)")
	ErrInvalidName            = errors.New("skills: invalid name")
	ErrInvalidDescription     = errors.New("skills: invalid description")
	ErrInvalidTags            = errors.New("skills: invalid tags")
	ErrInvalidBody            = errors.New("skills: invalid body markdown")
	ErrInvalidSource          = errors.New("skills: invalid source")
	ErrInvalidFrontmatter     = errors.New("skills: invalid or unsupported SKILL.md frontmatter")
	ErrImportTooLarge         = errors.New("skills: SKILL.md payload exceeds 64 KiB limit")
	ErrNULByte                = errors.New("skills: NUL byte (0x00) is forbidden")
	ErrEnabledLimitExceeded   = errors.New("skills: enabled skills limit (50) exceeded")
	ErrIndexBudgetExceeded    = errors.New("skills: Tier 0 index rune budget (4000) exceeded")
	ErrBuiltinDeleteForbidden = errors.New("skills: builtin skill cannot be physically deleted")
	ErrBuiltinSlugImmutable   = errors.New("skills: builtin skill slug cannot be modified")
)

// Skill is the domain representation of a declarative Ops Skill SOP.
type Skill struct {
	ID            string    `json:"id"`
	Slug          string    `json:"slug"`
	Name          string    `json:"name"`
	Description   string    `json:"description"`
	Tags          []string  `json:"tags"`
	BodyMarkdown  string    `json:"body_markdown"`
	Source        Source    `json:"source"`
	Enabled       bool      `json:"enabled"`
	ContentSHA256 string    `json:"content_sha256"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Clone returns a deep copy of the Skill (duplicating the Tags slice).
func (s Skill) Clone() Skill {
	out := s
	if s.Tags != nil {
		out.Tags = append([]string(nil), s.Tags...)
	} else {
		out.Tags = []string{}
	}
	return out
}
