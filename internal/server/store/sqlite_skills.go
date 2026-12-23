package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/skills"
)

type sqliteSkillRepo struct {
	store *SQLiteStore
}

const skillSelectColumns = `
	id, slug, name, description, tags_json, body_markdown,
	source, enabled, content_sha256, created_at, updated_at`

func scanSkill(scanner rowScanner) (*Skill, error) {
	var (
		s         Skill
		tagsJSON  string
		source    string
		enabled   int
		createdAt int64
		updatedAt int64
	)
	if err := scanner.Scan(
		&s.ID,
		&s.Slug,
		&s.Name,
		&s.Description,
		&tagsJSON,
		&s.BodyMarkdown,
		&source,
		&enabled,
		&s.ContentSHA256,
		&createdAt,
		&updatedAt,
	); err != nil {
		return nil, err
	}
	s.Tags = decodeStringSliceJSON(tagsJSON)
	s.Source = SkillSource(source)
	s.Enabled = enabled != 0
	s.CreatedAt = time.UnixMilli(createdAt).UTC()
	s.UpdatedAt = time.UnixMilli(updatedAt).UTC()
	return &s, nil
}

func encodeSkillTagsJSON(tags []string) (string, error) {
	if len(tags) == 0 {
		return "[]", nil
	}
	raw, err := json.Marshal(tags)
	if err != nil {
		return "", fmt.Errorf("marshal skill tags: %w", err)
	}
	return string(raw), nil
}

func escapeSQLiteLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func checkEnabledSkillBudgetsTx(ctx context.Context, tx *sql.Tx, excludeID string, candidate skills.Skill) error {
	rows, err := tx.QueryContext(
		ctx,
		`SELECT `+skillSelectColumns+` FROM ops_skills WHERE enabled = 1 ORDER BY slug ASC`,
	)
	if err != nil {
		return fmt.Errorf("query enabled skills for budget check: %w", err)
	}

	enabledList := make([]skills.Skill, 0, skills.MaxEnabledSkills+1)
	for rows.Next() {
		rec, scanErr := scanSkill(rows)
		if scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("scan enabled skill for budget check: %w", scanErr)
		}
		if excludeID != "" && rec.ID == excludeID {
			continue
		}
		enabledList = append(enabledList, rec.ToDomain())
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate enabled skills for budget check: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close enabled skills rows: %w", err)
	}

	candidate.Enabled = true
	enabledList = append(enabledList, candidate)

	if len(enabledList) > skills.MaxEnabledSkills {
		return fmt.Errorf(
			"enabled skills count %d exceeds limit %d: %w",
			len(enabledList),
			skills.MaxEnabledSkills,
			ErrSkillEnabledLimitExceeded,
		)
	}

	rendered := skills.BuildTier0Index(enabledList)
	if runes := skills.IndexRunes(rendered); runes > skills.MaxIndexRunes {
		return fmt.Errorf(
			"tier 0 skills index length %d runes exceeds budget %d: %w",
			runes,
			skills.MaxIndexRunes,
			ErrSkillIndexBudgetExceeded,
		)
	}
	return nil
}

func (r *sqliteSkillRepo) Create(ctx context.Context, skill *Skill) error {
	if skill == nil || strings.TrimSpace(skill.ID) == "" {
		return fmt.Errorf("create skill: missing id: %w", ErrInvalidInput)
	}
	if !skill.Source.IsValid() {
		return fmt.Errorf("create skill: invalid source %q: %w", skill.Source, skills.ErrInvalidSource)
	}

	domain := skill.ToDomain()
	if err := skills.NormalizeAndValidate(&domain); err != nil {
		return fmt.Errorf("create skill: %w", err)
	}
	tagsJSON, err := encodeSkillTagsJSON(domain.Tags)
	if err != nil {
		return fmt.Errorf("create skill: %w", err)
	}

	createdAt := timeOrNowMillis(skill.CreatedAt)
	updatedAt := createdAt
	if !skill.UpdatedAt.IsZero() {
		updatedAt = skill.UpdatedAt.UTC().UnixMilli()
	}

	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if domain.Enabled {
			if err := checkEnabledSkillBudgetsTx(ctx, tx, "", domain); err != nil {
				return fmt.Errorf("create skill %q: %w", domain.Slug, err)
			}
		}
		_, execErr := tx.ExecContext(
			ctx,
			`INSERT INTO ops_skills (
				id, slug, name, description, tags_json, body_markdown,
				source, enabled, content_sha256, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			domain.ID,
			domain.Slug,
			domain.Name,
			domain.Description,
			tagsJSON,
			domain.BodyMarkdown,
			string(domain.Source),
			boolToSQL(domain.Enabled),
			domain.ContentSHA256,
			createdAt,
			updatedAt,
		)
		if execErr != nil {
			return mapSQLiteErr("create skill", execErr)
		}
		return nil
	})
}

func (r *sqliteSkillRepo) GetByID(ctx context.Context, id string) (*Skill, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("get skill by id: %w", ErrInvalidInput)
	}
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+skillSelectColumns+` FROM ops_skills WHERE id = ?`,
		id,
	)
	rec, err := scanSkill(row)
	if err != nil {
		return nil, mapSQLiteErr("get skill by id", err)
	}
	return rec, nil
}

func (r *sqliteSkillRepo) GetBySlug(ctx context.Context, slug string) (*Skill, error) {
	if strings.TrimSpace(slug) == "" {
		return nil, fmt.Errorf("get skill by slug: %w", ErrInvalidInput)
	}
	row := r.store.db.QueryRowContext(
		ctx,
		`SELECT `+skillSelectColumns+` FROM ops_skills WHERE slug = ?`,
		slug,
	)
	rec, err := scanSkill(row)
	if err != nil {
		return nil, mapSQLiteErr("get skill by slug", err)
	}
	return rec, nil
}

func (r *sqliteSkillRepo) List(ctx context.Context, filter SkillFilter) ([]*Skill, error) {
	var (
		where []string
		args  []any
	)
	if filter.EnabledOnly {
		where = append(where, `enabled = 1`)
	} else if filter.Enabled != nil {
		where = append(where, `enabled = ?`)
		args = append(args, boolToSQL(*filter.Enabled))
	}
	if filter.Source != "" {
		where = append(where, `source = ?`)
		args = append(args, string(filter.Source))
	}
	if tag := strings.ToLower(strings.TrimSpace(filter.Tag)); tag != "" {
		where = append(where, `EXISTS (SELECT 1 FROM json_each(ops_skills.tags_json) WHERE lower(value) = ?)`)
		args = append(args, tag)
	}
	if q := strings.ToLower(strings.TrimSpace(filter.Query)); q != "" {
		pattern := "%" + escapeSQLiteLike(q) + "%"
		where = append(where, `(lower(slug) LIKE ? ESCAPE '\' OR lower(name) LIKE ? ESCAPE '\' OR lower(description) LIKE ? ESCAPE '\' OR lower(tags_json) LIKE ? ESCAPE '\')`)
		args = append(args, pattern, pattern, pattern, pattern)
	}

	query := `SELECT ` + skillSelectColumns + ` FROM ops_skills`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	query += ` ORDER BY slug ASC`

	rows, err := r.store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list skills: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	out := make([]*Skill, 0)
	for rows.Next() {
		rec, scanErr := scanSkill(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan skill: %w", scanErr)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate skills: %w", err)
	}
	return out, nil
}

func (r *sqliteSkillRepo) Update(ctx context.Context, skill *Skill) error {
	if skill == nil || strings.TrimSpace(skill.ID) == "" {
		return fmt.Errorf("update skill: missing id: %w", ErrInvalidInput)
	}

	updatedAt := timeOrNowMillis(skill.UpdatedAt)

	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		row := tx.QueryRowContext(
			ctx,
			`SELECT `+skillSelectColumns+` FROM ops_skills WHERE id = ?`,
			skill.ID,
		)
		existing, err := scanSkill(row)
		if err != nil {
			return mapSQLiteErr("update skill", err)
		}

		domain := skill.ToDomain()
		if domain.Source == "" {
			domain.Source = existing.Source
		}
		if existing.Source == skills.SourceBuiltin {
			if domain.Slug != existing.Slug {
				return fmt.Errorf("update skill %q: %w", existing.ID, ErrSkillBuiltinSlugImmutable)
			}
			if domain.Source != skills.SourceBuiltin {
				return fmt.Errorf("update skill %q: cannot change builtin source: %w", existing.ID, ErrInvalidInput)
			}
		} else if !domain.Source.IsValid() {
			return fmt.Errorf("update skill %q: invalid source %q: %w", existing.ID, domain.Source, skills.ErrInvalidSource)
		}

		if err := skills.NormalizeAndValidate(&domain); err != nil {
			return fmt.Errorf("update skill %q: %w", existing.ID, err)
		}
		tagsJSON, err := encodeSkillTagsJSON(domain.Tags)
		if err != nil {
			return fmt.Errorf("update skill %q: %w", existing.ID, err)
		}

		if domain.Enabled {
			if err := checkEnabledSkillBudgetsTx(ctx, tx, existing.ID, domain); err != nil {
				return fmt.Errorf("update skill %q: %w", existing.ID, err)
			}
		}

		res, execErr := tx.ExecContext(
			ctx,
			`UPDATE ops_skills
			 SET slug = ?, name = ?, description = ?, tags_json = ?,
			     body_markdown = ?, source = ?, enabled = ?, content_sha256 = ?,
			     updated_at = ?
			 WHERE id = ?`,
			domain.Slug,
			domain.Name,
			domain.Description,
			tagsJSON,
			domain.BodyMarkdown,
			string(domain.Source),
			boolToSQL(domain.Enabled),
			domain.ContentSHA256,
			updatedAt,
			existing.ID,
		)
		if execErr != nil {
			return mapSQLiteErr("update skill", execErr)
		}
		return ensureRowsAffected(res, "update skill")
	})
}

func (r *sqliteSkillRepo) SetEnabled(ctx context.Context, id string, enabled bool, updatedAt time.Time) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("set skill enabled: missing id: %w", ErrInvalidInput)
	}
	ts := timeOrNowMillis(updatedAt)

	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		row := tx.QueryRowContext(
			ctx,
			`SELECT `+skillSelectColumns+` FROM ops_skills WHERE id = ?`,
			id,
		)
		existing, err := scanSkill(row)
		if err != nil {
			return mapSQLiteErr("set skill enabled", err)
		}

		if enabled {
			if err := checkEnabledSkillBudgetsTx(ctx, tx, existing.ID, existing.ToDomain()); err != nil {
				return fmt.Errorf("enable skill %q: %w", existing.Slug, err)
			}
		}

		res, execErr := tx.ExecContext(
			ctx,
			`UPDATE ops_skills SET enabled = ?, updated_at = ? WHERE id = ?`,
			boolToSQL(enabled),
			ts,
			existing.ID,
		)
		if execErr != nil {
			return mapSQLiteErr("set skill enabled", execErr)
		}
		return ensureRowsAffected(res, "set skill enabled")
	})
}

func (r *sqliteSkillRepo) CountEnabled(ctx context.Context) (int, error) {
	var count int
	if err := r.store.db.QueryRowContext(
		ctx,
		`SELECT COUNT(1) FROM ops_skills WHERE enabled = 1`,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count enabled skills: %w", err)
	}
	return count, nil
}

func (r *sqliteSkillRepo) Delete(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("delete skill: missing id: %w", ErrInvalidInput)
	}

	return r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var source string
		if err := tx.QueryRowContext(
			ctx,
			`SELECT source FROM ops_skills WHERE id = ?`,
			id,
		).Scan(&source); err != nil {
			return mapSQLiteErr("delete skill", err)
		}
		if SkillSource(source) == skills.SourceBuiltin {
			return fmt.Errorf("delete skill %q: %w", id, ErrSkillBuiltinDeleteForbidden)
		}
		res, execErr := tx.ExecContext(ctx, `DELETE FROM ops_skills WHERE id = ?`, id)
		if execErr != nil {
			return mapSQLiteErr("delete skill", execErr)
		}
		return ensureRowsAffected(res, "delete skill")
	})
}
