package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/skills"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// maxSkillRequestBodyBytes bounds JSON payloads for create/update/toggle requests.
	maxSkillRequestBodyBytes = 256 * 1024
	// maxSkillImportBodyBytes bounds the HTTP JSON envelope wrapping a <= 64 KiB SKILL.md import.
	// The decoded markdown payload itself is strictly capped at skills.MaxImportBytes (64 KiB).
	maxSkillImportBodyBytes = 256 * 1024

	errCodeSkillNotFound              = "SKILL_NOT_FOUND"
	errCodeSkillSlugConflict          = "SKILL_SLUG_CONFLICT"
	errCodeSkillInvalidInput          = "SKILL_INVALID_INPUT"
	errCodeSkillImportTooLarge        = "SKILL_IMPORT_TOO_LARGE"
	errCodeSkillEnabledLimitExceeded  = "SKILL_ENABLED_LIMIT_EXCEEDED"
	errCodeSkillIndexBudgetExceeded   = "SKILL_INDEX_BUDGET_EXCEEDED"
	errCodeSkillBuiltinDeleteDenied   = "SKILL_BUILTIN_DELETE_FORBIDDEN"
	errCodeSkillBuiltinSlugImmutable  = "SKILL_BUILTIN_SLUG_IMMUTABLE"
	errCodeSkillNotBuiltin            = "SKILL_NOT_BUILTIN"
)

// SkillDTO is the sanitized Web Admin HTTP representation of an Ops Skill.
type SkillDTO struct {
	ID            string            `json:"id"`
	Slug          string            `json:"slug"`
	Name          string            `json:"name"`
	Description   string            `json:"description"`
	Tags          []string          `json:"tags"`
	BodyMarkdown  string            `json:"body_markdown"`
	Source        store.SkillSource `json:"source"`
	Enabled       bool              `json:"enabled"`
	ContentSHA256 string            `json:"content_sha256"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
}

// SkillListResponse is returned by GET /api/v1/skills with global Tier 0 budget telemetry.
type SkillListResponse struct {
	Items           []SkillDTO `json:"items"`
	EnabledCount    int        `json:"enabled_count"`
	MaxEnabledCount int        `json:"max_enabled_count"`
	IndexRunes      int        `json:"index_runes"`
	MaxIndexRunes   int        `json:"max_index_runes"`
}

type createSkillRequest struct {
	Slug         string   `json:"slug"`
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	Tags         []string `json:"tags,omitempty"`
	BodyMarkdown string   `json:"body_markdown"`
	Enabled      bool     `json:"enabled,omitempty"`
}

type updateSkillRequest struct {
	Slug         *string  `json:"slug,omitempty"`
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	Tags         []string `json:"tags,omitempty"`
	BodyMarkdown string   `json:"body_markdown"`
	Enabled      *bool    `json:"enabled,omitempty"`
}

type setSkillEnabledRequest struct {
	Enabled *bool `json:"enabled"`
}

type importSkillRequest struct {
	Markdown      string `json:"markdown"`
	OverwriteSlug bool   `json:"overwrite_slug,omitempty"`
}

func toSkillDTO(rec *store.Skill) SkillDTO {
	if rec == nil {
		return SkillDTO{Tags: []string{}}
	}
	tags := make([]string, len(rec.Tags))
	copy(tags, rec.Tags)
	return SkillDTO{
		ID:            rec.ID,
		Slug:          rec.Slug,
		Name:          rec.Name,
		Description:   rec.Description,
		Tags:          tags,
		BodyMarkdown:  rec.BodyMarkdown,
		Source:        rec.Source,
		Enabled:       rec.Enabled,
		ContentSHA256: rec.ContentSHA256,
		CreatedAt:     rec.CreatedAt,
		UpdatedAt:     rec.UpdatedAt,
	}
}

func (s *Server) computeEnabledSkillBudget(ctx context.Context) (enabledCount int, indexRunes int, err error) {
	enabledRecs, err := s.store.Skills().List(ctx, store.SkillFilter{EnabledOnly: true})
	if err != nil {
		return 0, 0, fmt.Errorf("list enabled skills for budget: %w", err)
	}
	domainList := make([]skills.Skill, 0, len(enabledRecs))
	for _, rec := range enabledRecs {
		if rec == nil || !rec.Enabled {
			continue
		}
		domainList = append(domainList, rec.ToDomain())
	}
	tier0Index := skills.BuildTier0Index(domainList)
	return len(domainList), skills.IndexRunes(tier0Index), nil
}

func (s *Server) handleListSkills(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var filter store.SkillFilter

	if rawEnabled := strings.TrimSpace(q.Get("enabled")); rawEnabled != "" {
		switch strings.ToLower(rawEnabled) {
		case "true", "1":
			val := true
			filter.Enabled = &val
		case "false", "0":
			val := false
			filter.Enabled = &val
		default:
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "enabled query parameter must be true or false")
			return
		}
	}

	if rawSource := strings.TrimSpace(q.Get("source")); rawSource != "" {
		src := store.SkillSource(strings.ToLower(rawSource))
		if !src.IsValid() {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "source query parameter must be builtin, custom, or imported")
			return
		}
		filter.Source = src
	}

	filter.Tag = strings.TrimSpace(q.Get("tag"))
	filter.Query = strings.TrimSpace(q.Get("q"))
	if filter.Query == "" {
		filter.Query = strings.TrimSpace(q.Get("query"))
	}
	if strings.ContainsRune(filter.Tag, '\x00') || strings.ContainsRune(filter.Query, '\x00') {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "query parameters must not contain NUL bytes")
		return
	}

	recs, err := s.store.Skills().List(r.Context(), filter)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list skills")
		return
	}

	enabledCount, indexRunes, err := s.computeEnabledSkillBudget(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to compute skills index budget")
		return
	}

	items := make([]SkillDTO, 0, len(recs))
	for _, rec := range recs {
		items = append(items, toSkillDTO(rec))
	}

	writeAPIJSON(w, http.StatusOK, SkillListResponse{
		Items:           items,
		EnabledCount:    enabledCount,
		MaxEnabledCount: skills.MaxEnabledSkills,
		IndexRunes:      indexRunes,
		MaxIndexRunes:   skills.MaxIndexRunes,
	})
}

func (s *Server) handleGetSkill(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "skill id is required")
		return
	}

	rec, err := s.store.Skills().GetByID(r.Context(), id)
	if err != nil {
		writeSkillError(w, err, "failed to get skill")
		return
	}
	writeAPIJSON(w, http.StatusOK, toSkillDTO(rec))
}

func (s *Server) handleCreateSkill(w http.ResponseWriter, r *http.Request) {
	var req createSkillRequest
	if err := decodeSkillJSONBody(w, r, maxSkillRequestBodyBytes, &req); err != nil {
		writeSkillDecodeError(w, err)
		return
	}

	id, err := generateResourceID("skill")
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate skill id")
		return
	}

	domain := skills.Skill{
		ID:           id,
		Slug:         req.Slug,
		Name:         req.Name,
		Description:  req.Description,
		Tags:         req.Tags,
		BodyMarkdown: req.BodyMarkdown,
		Source:       skills.SourceCustom,
		Enabled:      req.Enabled,
	}
	if err := skills.NormalizeAndValidate(&domain); err != nil {
		writeSkillError(w, err, "invalid skill payload")
		return
	}
	domain.ContentSHA256 = skills.ComputeContentSHA256(
		domain.Slug,
		domain.Name,
		domain.Description,
		domain.Tags,
		domain.BodyMarkdown,
	)

	now := s.now()
	rec := &store.Skill{
		ID:            domain.ID,
		Slug:          domain.Slug,
		Name:          domain.Name,
		Description:   domain.Description,
		Tags:          domain.Tags,
		BodyMarkdown:  domain.BodyMarkdown,
		Source:        domain.Source,
		Enabled:       domain.Enabled,
		ContentSHA256: domain.ContentSHA256,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	s.skillsMu.Lock()
	err = s.store.Skills().Create(r.Context(), rec)
	var created *store.Skill
	if err == nil {
		created, _ = s.store.Skills().GetByID(r.Context(), rec.ID)
	}
	s.skillsMu.Unlock()

	if err != nil {
		writeSkillError(w, err, "failed to create skill")
		return
	}
	if created != nil {
		writeAPIJSON(w, http.StatusCreated, toSkillDTO(created))
		return
	}
	writeAPIJSON(w, http.StatusCreated, toSkillDTO(rec))
}

func (s *Server) handleUpdateSkill(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "skill id is required")
		return
	}

	var req updateSkillRequest
	if err := decodeSkillJSONBody(w, r, maxSkillRequestBodyBytes, &req); err != nil {
		writeSkillDecodeError(w, err)
		return
	}

	s.skillsMu.Lock()
	existing, err := s.store.Skills().GetByID(r.Context(), id)
	if err != nil {
		s.skillsMu.Unlock()
		writeSkillError(w, err, "failed to load skill")
		return
	}

	slug := existing.Slug
	if req.Slug != nil {
		slug = *req.Slug
	}
	if existing.Source == skills.SourceBuiltin && slug != existing.Slug {
		s.skillsMu.Unlock()
		writeSkillError(w, store.ErrSkillBuiltinSlugImmutable, "builtin skill slug cannot be modified")
		return
	}

	enabled := existing.Enabled
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	domain := skills.Skill{
		ID:           existing.ID,
		Slug:         slug,
		Name:         req.Name,
		Description:  req.Description,
		Tags:         req.Tags,
		BodyMarkdown: req.BodyMarkdown,
		Source:       existing.Source,
		Enabled:      enabled,
	}
	if err := skills.NormalizeAndValidate(&domain); err != nil {
		s.skillsMu.Unlock()
		writeSkillError(w, err, "invalid skill payload")
		return
	}
	domain.ContentSHA256 = skills.ComputeContentSHA256(
		domain.Slug,
		domain.Name,
		domain.Description,
		domain.Tags,
		domain.BodyMarkdown,
	)

	now := s.now()
	rec := &store.Skill{
		ID:            existing.ID,
		Slug:          domain.Slug,
		Name:          domain.Name,
		Description:   domain.Description,
		Tags:          domain.Tags,
		BodyMarkdown:  domain.BodyMarkdown,
		Source:        existing.Source,
		Enabled:       domain.Enabled,
		ContentSHA256: domain.ContentSHA256,
		CreatedAt:     existing.CreatedAt,
		UpdatedAt:     now,
	}

	err = s.store.Skills().Update(r.Context(), rec)
	var updated *store.Skill
	if err == nil {
		updated, _ = s.store.Skills().GetByID(r.Context(), existing.ID)
	}
	s.skillsMu.Unlock()

	if err != nil {
		writeSkillError(w, err, "failed to update skill")
		return
	}
	if updated != nil {
		writeAPIJSON(w, http.StatusOK, toSkillDTO(updated))
		return
	}
	writeAPIJSON(w, http.StatusOK, toSkillDTO(rec))
}

func (s *Server) handleSetSkillEnabled(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "skill id is required")
		return
	}

	var req setSkillEnabledRequest
	if err := decodeSkillJSONBody(w, r, maxSkillRequestBodyBytes, &req); err != nil {
		writeSkillDecodeError(w, err)
		return
	}
	if req.Enabled == nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "enabled field is required")
		return
	}

	s.skillsMu.Lock()
	err := s.store.Skills().SetEnabled(r.Context(), id, *req.Enabled, s.now())
	var updated *store.Skill
	if err == nil {
		updated, err = s.store.Skills().GetByID(r.Context(), id)
	}
	s.skillsMu.Unlock()

	if err != nil {
		writeSkillError(w, err, "failed to update skill enabled state")
		return
	}
	writeAPIJSON(w, http.StatusOK, toSkillDTO(updated))
}

func (s *Server) handleImportSkill(w http.ResponseWriter, r *http.Request) {
	var req importSkillRequest
	if err := decodeSkillJSONBody(w, r, maxSkillImportBodyBytes, &req); err != nil {
		writeSkillDecodeError(w, err)
		return
	}

	parsed, err := skills.ParseMarkdown([]byte(req.Markdown))
	if err != nil {
		writeSkillError(w, err, "invalid SKILL.md content")
		return
	}

	id, err := generateResourceID("skill")
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate skill id")
		return
	}

	s.skillsMu.Lock()
	now := s.now()
	existing, err := s.store.Skills().GetBySlug(r.Context(), parsed.Slug)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.skillsMu.Unlock()
		writeAPIError(w, http.StatusInternalServerError, "failed to check existing skill")
		return
	}

	if existing != nil {
		if !req.OverwriteSlug {
			s.skillsMu.Unlock()
			writeAPIErrorCode(w, http.StatusConflict, errCodeSkillSlugConflict, "a skill with this slug already exists")
			return
		}
		targetSource := skills.SourceImported
		if existing.Source == skills.SourceBuiltin {
			targetSource = skills.SourceBuiltin
		}
		updatedRec := &store.Skill{
			ID:            existing.ID,
			Slug:          parsed.Slug,
			Name:          parsed.Name,
			Description:   parsed.Description,
			Tags:          parsed.Tags,
			BodyMarkdown:  parsed.BodyMarkdown,
			Source:        targetSource,
			Enabled:       false,
			ContentSHA256: parsed.ContentSHA256,
			CreatedAt:     existing.CreatedAt,
			UpdatedAt:     now,
		}
		err = s.store.Skills().Update(r.Context(), updatedRec)
		var refetched *store.Skill
		if err == nil {
			refetched, _ = s.store.Skills().GetByID(r.Context(), existing.ID)
		}
		s.skillsMu.Unlock()
		if err != nil {
			writeSkillError(w, err, "failed to overwrite skill")
			return
		}
		if refetched != nil {
			writeAPIJSON(w, http.StatusOK, toSkillDTO(refetched))
			return
		}
		writeAPIJSON(w, http.StatusOK, toSkillDTO(updatedRec))
		return
	}

	newRec := &store.Skill{
		ID:            id,
		Slug:          parsed.Slug,
		Name:          parsed.Name,
		Description:   parsed.Description,
		Tags:          parsed.Tags,
		BodyMarkdown:  parsed.BodyMarkdown,
		Source:        skills.SourceImported,
		Enabled:       false,
		ContentSHA256: parsed.ContentSHA256,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	err = s.store.Skills().Create(r.Context(), newRec)
	var created *store.Skill
	if err == nil {
		created, _ = s.store.Skills().GetByID(r.Context(), newRec.ID)
	}
	s.skillsMu.Unlock()

	if err != nil {
		writeSkillError(w, err, "failed to import skill")
		return
	}
	if created != nil {
		writeAPIJSON(w, http.StatusCreated, toSkillDTO(created))
		return
	}
	writeAPIJSON(w, http.StatusCreated, toSkillDTO(newRec))
}

func (s *Server) handleExportSkill(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "skill id is required")
		return
	}

	rec, err := s.store.Skills().GetByID(r.Context(), id)
	if err != nil {
		writeSkillError(w, err, "failed to load skill")
		return
	}

	if err := skills.ValidateSlug(rec.Slug); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "persisted skill slug is invalid")
		return
	}

	rendered, err := skills.FormatMarkdown(rec.ToDomain())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to format skill markdown")
		return
	}

	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.md"`, rec.Slug))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, rendered)
}

func (s *Server) handleResetBuiltinSkill(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "skill id is required")
		return
	}

	s.skillsMu.Lock()
	existing, err := s.store.Skills().GetByID(r.Context(), id)
	if err != nil {
		s.skillsMu.Unlock()
		writeSkillError(w, err, "failed to load skill")
		return
	}
	if existing.Source != skills.SourceBuiltin {
		s.skillsMu.Unlock()
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillNotBuiltin, "only builtin skills can be reset to default template")
		return
	}

	tpl, ok := skills.BuiltinBySlug(existing.Slug)
	if !ok {
		tpl, ok = skills.BuiltinByID(existing.ID)
	}
	if !ok {
		s.skillsMu.Unlock()
		writeAPIErrorCode(w, http.StatusNotFound, errCodeSkillNotFound, "embedded builtin template not found")
		return
	}

	// Preserve existing.Enabled; Update runs transactionally and enforces the
	// 4,000-rune Tier 0 index budget when existing.Enabled is true.
	restored := &store.Skill{
		ID:            existing.ID,
		Slug:          existing.Slug,
		Name:          tpl.Name,
		Description:   tpl.Description,
		Tags:          append([]string(nil), tpl.Tags...),
		BodyMarkdown:  tpl.BodyMarkdown,
		Source:        skills.SourceBuiltin,
		Enabled:       existing.Enabled,
		ContentSHA256: tpl.ContentSHA256,
		CreatedAt:     existing.CreatedAt,
		UpdatedAt:     s.now(),
	}

	err = s.store.Skills().Update(r.Context(), restored)
	var updated *store.Skill
	if err == nil {
		updated, _ = s.store.Skills().GetByID(r.Context(), existing.ID)
	}
	s.skillsMu.Unlock()

	if err != nil {
		writeSkillError(w, err, "failed to reset builtin skill")
		return
	}
	if updated != nil {
		writeAPIJSON(w, http.StatusOK, toSkillDTO(updated))
		return
	}
	writeAPIJSON(w, http.StatusOK, toSkillDTO(restored))
}

func (s *Server) handleDeleteSkill(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "skill id is required")
		return
	}

	s.skillsMu.Lock()
	err := s.store.Skills().Delete(r.Context(), id)
	s.skillsMu.Unlock()

	if err != nil {
		writeSkillError(w, err, "failed to delete skill")
		return
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"id": id,
	})
}

func decodeSkillJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Body == nil {
		return io.EOF
	}
	defer r.Body.Close()

	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return ErrInvalidRequest
	}
	return nil
}

func writeSkillDecodeError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeAPIErrorCode(w, http.StatusRequestEntityTooLarge, errCodeSkillImportTooLarge, "request body exceeds maximum allowed size")
		return
	}
	writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "invalid request body")
}

func writeSkillError(w http.ResponseWriter, err error, fallbackMsg string) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeAPIErrorCode(w, http.StatusNotFound, errCodeSkillNotFound, "ops skill not found")
	case errors.Is(err, store.ErrAlreadyExists):
		writeAPIErrorCode(w, http.StatusConflict, errCodeSkillSlugConflict, "a skill with this slug already exists")
	case errors.Is(err, store.ErrSkillEnabledLimitExceeded):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillEnabledLimitExceeded, fmt.Sprintf("enabled ops skills limit (%d) exceeded", skills.MaxEnabledSkills))
	case errors.Is(err, store.ErrSkillIndexBudgetExceeded):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillIndexBudgetExceeded, fmt.Sprintf("enabled ops skills Tier 0 index exceeds %d runes budget", skills.MaxIndexRunes))
	case errors.Is(err, store.ErrSkillBuiltinDeleteForbidden):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillBuiltinDeleteDenied, "builtin ops skills cannot be deleted; disable them instead")
	case errors.Is(err, store.ErrSkillBuiltinSlugImmutable):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillBuiltinSlugImmutable, "builtin ops skill slug cannot be modified")
	case errors.Is(err, skills.ErrImportTooLarge):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillImportTooLarge, "SKILL.md payload exceeds 64 KiB limit")
	case errors.Is(err, skills.ErrNULByte):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "NUL byte (0x00) is forbidden in skill content")
	case errors.Is(err, skills.ErrInvalidSlug):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "slug must be 3-64 lowercase kebab-case characters matching ^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$")
	case errors.Is(err, skills.ErrInvalidName):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "name must be 1-80 characters without control characters or newlines")
	case errors.Is(err, skills.ErrInvalidDescription):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "description must be 1-160 characters without control characters")
	case errors.Is(err, skills.ErrInvalidTags):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "tags must contain at most 10 valid non-empty tags (1-32 characters each)")
	case errors.Is(err, skills.ErrInvalidBody):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "body_markdown must be 1-16000 characters of valid UTF-8")
	case errors.Is(err, skills.ErrInvalidFrontmatter):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "invalid or unsupported SKILL.md frontmatter")
	case errors.Is(err, skills.ErrInvalidSource), errors.Is(err, store.ErrInvalidInput):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeSkillInvalidInput, "invalid skill parameters")
	default:
		writeAPIError(w, http.StatusInternalServerError, fallbackMsg)
	}
}
