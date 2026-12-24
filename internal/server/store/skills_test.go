package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/skills"
)

func openTestSQLiteAtV14(t *testing.T, dbPath string) {
	t.Helper()
	ctx := context.Background()

	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open raw v14 sqlite: %v", err)
	}
	defer func() { _ = rawDB.Close() }()

	if _, err := rawDB.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			name       TEXT NOT NULL,
			applied_at INTEGER NOT NULL
		);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}

	for _, m := range schemaMigrations {
		if m.version >= 15 {
			continue
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin v%d tx: %v", m.version, err)
		}
		for i, stmt := range m.stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				t.Fatalf("exec v%d stmt %d: %v", m.version, i, err)
			}
		}
		if m.afterFn != nil {
			if err := m.afterFn(ctx, tx); err != nil {
				_ = tx.Rollback()
				t.Fatalf("afterFn v%d: %v", m.version, err)
			}
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			m.version,
			m.name,
			time.Now().UTC().UnixMilli(),
		); err != nil {
			_ = tx.Rollback()
			t.Fatalf("record v%d: %v", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit v%d: %v", m.version, err)
		}
	}
}

func TestS2A01_Migration015_Seeds5DisabledBuiltinsAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "s2a01_upgrade.db")

	// Start from a real v14 (v1.8.0) database, then open via OpenSQLite to apply Migration 015.
	openTestSQLiteAtV14(t, dbPath)

	st, err := OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite upgrading v14 -> v15 failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Verify schema_migrations recorded version 15 with INTEGER millisecond timestamp.
	var (
		migName   string
		appliedAt int64
	)
	if err := st.db.QueryRowContext(ctx, `SELECT name, applied_at FROM schema_migrations WHERE version = 15`).Scan(&migName, &appliedAt); err != nil {
		t.Fatalf("query migration 15: %v", err)
	}
	if migName != "015_ops_skills" {
		t.Fatalf("migration 15 name = %q, want 015_ops_skills", migName)
	}
	if appliedAt < 1_700_000_000_000 {
		t.Fatalf("migration 15 applied_at = %d, expected UTC Unix milliseconds", appliedAt)
	}

	// Verify all 5 built-in skills exist, ordered by slug ASC, and all have enabled == false.
	list, err := st.Skills().List(ctx, SkillFilter{})
	if err != nil {
		t.Fatalf("List skills: %v", err)
	}
	wantBuiltins := skills.Builtins()
	if len(list) != len(wantBuiltins) {
		t.Fatalf("seeded skills count = %d, want %d", len(list), len(wantBuiltins))
	}

	domainList := make([]skills.Skill, 0, len(list))
	for i, got := range list {
		want := wantBuiltins[i]
		if got.Slug != want.Slug {
			t.Fatalf("list[%d].Slug = %q, want %q", i, got.Slug, want.Slug)
		}
		if got.Source != skills.SourceBuiltin {
			t.Fatalf("skill %q source = %q, want builtin", got.Slug, got.Source)
		}
		if got.Enabled {
			t.Fatalf("skill %q MUST be disabled by default after Migration 015", got.Slug)
		}
		if got.ContentSHA256 != want.ContentSHA256 {
			t.Fatalf("skill %q sha256 = %q, want %q", got.Slug, got.ContentSHA256, want.ContentSHA256)
		}
		if got.CreatedAt.UnixMilli() < 1_700_000_000_000 || got.UpdatedAt.UnixMilli() < 1_700_000_000_000 {
			t.Fatalf("skill %q timestamps not UTC Unix ms: created=%v updated=%v", got.Slug, got.CreatedAt, got.UpdatedAt)
		}
		domainList = append(domainList, got.ToDomain())
	}

	enabledCount, err := st.Skills().CountEnabled(ctx)
	if err != nil {
		t.Fatalf("CountEnabled: %v", err)
	}
	if enabledCount != 0 {
		t.Fatalf("CountEnabled = %d, want 0", enabledCount)
	}
	if idx := skills.BuildTier0Index(domainList); idx != "" {
		t.Fatalf("expected empty Tier 0 index when all builtins disabled, got %q", idx)
	}

	// Customize one builtin skill and enable it, then re-run both Migrate and seedBuiltinSkillsTx
	// to prove idempotency never overwrites user modifications.
	target, err := st.Skills().GetBySlug(ctx, "linux-high-load-oom")
	if err != nil {
		t.Fatalf("GetBySlug builtin: %v", err)
	}
	target.Name = "自定义 OOM 排查流程"
	target.BodyMarkdown = "# 自定义正文\n\n仅运行 `uptime`"
	target.Enabled = true
	target.UpdatedAt = time.Now().UTC().Add(time.Minute)
	if err := st.Skills().Update(ctx, target); err != nil {
		t.Fatalf("Update builtin: %v", err)
	}

	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("re-run Migrate: %v", err)
	}
	if err := st.WithTx(ctx, seedBuiltinSkillsTx); err != nil {
		t.Fatalf("re-run seedBuiltinSkillsTx: %v", err)
	}

	after, err := st.Skills().GetBySlug(ctx, "linux-high-load-oom")
	if err != nil {
		t.Fatalf("GetBySlug after re-seed: %v", err)
	}
	if after.Name != "自定义 OOM 排查流程" || !after.Enabled || !strings.Contains(after.BodyMarkdown, "自定义正文") {
		t.Fatalf("re-seeding overwrote admin modifications to builtin skill: %+v", after)
	}
}

func TestSkillRepository_CRUDAndFiltering(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Now().UTC().Truncate(time.Millisecond)
	custom := &Skill{
		ID:           "skill_custom_01",
		Slug:         "aaa-custom-probe",
		Name:         "Custom Probe 100%",
		Description:  "Check HTTP_500 anomalies",
		Tags:         []string{"HTTP", "probe", "http"},
		BodyMarkdown: "# Custom\n\nUse `curl -I http://127.0.0.1`",
		Source:       skills.SourceCustom,
		Enabled:      true,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := st.Skills().Create(ctx, custom); err != nil {
		t.Fatalf("Create custom skill: %v", err)
	}

	// Duplicate slug MUST fail with ErrAlreadyExists.
	dup := *custom
	dup.ID = "skill_custom_02"
	if err := st.Skills().Create(ctx, &dup); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate slug err = %v, want ErrAlreadyExists", err)
	}

	got, err := st.Skills().GetByID(ctx, custom.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.Slug != custom.Slug || !got.Enabled || len(got.Tags) != 2 || got.Tags[0] != "http" || got.Tags[1] != "probe" {
		t.Fatalf("unexpected GetByID result: %+v", got)
	}

	// Ordering: aaa-custom-probe must appear first (slug ASC).
	all, err := st.Skills().List(ctx, SkillFilter{})
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	if len(all) != 6 || all[0].Slug != "aaa-custom-probe" {
		t.Fatalf("unexpected List ordering: count=%d first=%q", len(all), all[0].Slug)
	}

	// Filter: EnabledOnly.
	enabledOnly, err := st.Skills().List(ctx, SkillFilter{EnabledOnly: true})
	if err != nil {
		t.Fatalf("List enabled only: %v", err)
	}
	if len(enabledOnly) != 1 || enabledOnly[0].ID != custom.ID {
		t.Fatalf("List EnabledOnly = %d items, want 1 (%s)", len(enabledOnly), custom.ID)
	}

	// Filter: Tag (case-insensitive exact match).
	byTag, err := st.Skills().List(ctx, SkillFilter{Tag: "HTTP"})
	if err != nil {
		t.Fatalf("List by tag: %v", err)
	}
	if len(byTag) != 1 || byTag[0].ID != custom.ID {
		t.Fatalf("List by tag HTTP = %d items, want 1", len(byTag))
	}

	// Filter: Query with SQL LIKE metacharacters (% and _).
	byQueryPercent, err := st.Skills().List(ctx, SkillFilter{Query: "100%"})
	if err != nil {
		t.Fatalf("List by query 100%%: %v", err)
	}
	if len(byQueryPercent) != 1 || byQueryPercent[0].ID != custom.ID {
		t.Fatalf("List by query 100%% = %d items, want 1", len(byQueryPercent))
	}
	byQueryUnderscore, err := st.Skills().List(ctx, SkillFilter{Query: "http_500"})
	if err != nil {
		t.Fatalf("List by query http_500: %v", err)
	}
	if len(byQueryUnderscore) != 1 || byQueryUnderscore[0].ID != custom.ID {
		t.Fatalf("List by query http_500 = %d items, want 1", len(byQueryUnderscore))
	}

	// Delete custom skill succeeds.
	if err := st.Skills().Delete(ctx, custom.ID); err != nil {
		t.Fatalf("Delete custom skill: %v", err)
	}
	if _, err := st.Skills().GetByID(ctx, custom.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetByID after delete = %v, want ErrNotFound", err)
	}
}

func TestS2A05_StoreGuards_BuiltinProtectionAndBudgets(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	builtin, err := st.Skills().GetBySlug(ctx, "docker-container-triage")
	if err != nil {
		t.Fatalf("GetBySlug builtin: %v", err)
	}

	// 1. Deleting builtin skill MUST be forbidden.
	if err := st.Skills().Delete(ctx, builtin.ID); !errors.Is(err, ErrSkillBuiltinDeleteForbidden) || !errors.Is(err, skills.ErrBuiltinDeleteForbidden) {
		t.Fatalf("Delete builtin err = %v, want ErrSkillBuiltinDeleteForbidden", err)
	}
	if _, err := st.Skills().GetByID(ctx, builtin.ID); err != nil {
		t.Fatalf("builtin skill disappeared after rejected delete: %v", err)
	}

	// 2. Changing builtin slug MUST be forbidden.
	renamed := *builtin
	renamed.Slug = "renamed-docker-triage"
	if err := st.Skills().Update(ctx, &renamed); !errors.Is(err, ErrSkillBuiltinSlugImmutable) {
		t.Fatalf("Update builtin slug err = %v, want ErrSkillBuiltinSlugImmutable", err)
	}

	// 3. Downgrading builtin source to custom MUST be forbidden.
	downgraded := *builtin
	downgraded.Source = skills.SourceCustom
	if err := st.Skills().Update(ctx, &downgraded); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Update builtin source err = %v, want ErrInvalidInput", err)
	}

	// 4. Invalid slug / NUL byte / invalid source rejected on Create.
	if err := st.Skills().Create(ctx, &Skill{
		ID: "s_bad_slug", Slug: "BAD_SLUG", Name: "Bad", Description: "Desc",
		BodyMarkdown: "# Body", Source: skills.SourceCustom,
	}); !errors.Is(err, skills.ErrInvalidSlug) {
		t.Fatalf("bad slug err = %v, want ErrInvalidSlug", err)
	}
	if err := st.Skills().Create(ctx, &Skill{
		ID: "s_nul", Slug: "nul-body-test", Name: "Bad", Description: "Desc",
		BodyMarkdown: "# Body\x00", Source: skills.SourceCustom,
	}); !errors.Is(err, skills.ErrNULByte) {
		t.Fatalf("NUL body err = %v, want ErrNULByte", err)
	}

	// 5. MaxEnabledSkills (50) enforcement.
	for i := 1; i <= skills.MaxEnabledSkills; i++ {
		if err := st.Skills().Create(ctx, &Skill{
			ID:           fmt.Sprintf("skill_cap_%02d", i),
			Slug:         fmt.Sprintf("cap-%02d", i),
			Name:         fmt.Sprintf("S%02d", i),
			Description:  "ok",
			BodyMarkdown: "# SOP",
			Source:       skills.SourceCustom,
			Enabled:      true,
		}); err != nil {
			t.Fatalf("Create enabled skill #%d failed: %v", i, err)
		}
	}
	// 51st enabled on Create MUST fail.
	if err := st.Skills().Create(ctx, &Skill{
		ID: "skill_cap_51", Slug: "cap-51", Name: "S51", Description: "ok",
		BodyMarkdown: "# SOP", Source: skills.SourceCustom, Enabled: true,
	}); !errors.Is(err, ErrSkillEnabledLimitExceeded) {
		t.Fatalf("51st enabled Create err = %v, want ErrSkillEnabledLimitExceeded", err)
	}
	// Enabling an existing disabled skill (builtin) MUST also fail at 50.
	if err := st.Skills().SetEnabled(ctx, builtin.ID, true, time.Now().UTC()); !errors.Is(err, ErrSkillEnabledLimitExceeded) {
		t.Fatalf("51st SetEnabled err = %v, want ErrSkillEnabledLimitExceeded", err)
	}
	if cnt, err := st.Skills().CountEnabled(ctx); err != nil || cnt != skills.MaxEnabledSkills {
		t.Fatalf("CountEnabled = %d (err=%v), want %d", cnt, err, skills.MaxEnabledSkills)
	}

	// 6. MaxIndexRunes (4000) enforcement on SetEnabled and Update.
	st2, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite st2: %v", err)
	}
	defer func() { _ = st2.Close() }()

	longName := strings.Repeat("名", skills.MaxNameRunes)
	longDesc := strings.Repeat("描", skills.MaxDescriptionRunes)
	var budgetHit bool
	for i := 1; i <= 30; i++ {
		id := fmt.Sprintf("skill_rune_%02d", i)
		if err := st2.Skills().Create(ctx, &Skill{
			ID:           id,
			Slug:         fmt.Sprintf("rune-budget-skill-%02d", i),
			Name:         longName,
			Description:  longDesc,
			BodyMarkdown: "# SOP",
			Source:       skills.SourceCustom,
			Enabled:      false,
		}); err != nil {
			t.Fatalf("create disabled rune skill #%d: %v", i, err)
		}
		err = st2.Skills().SetEnabled(ctx, id, true, time.Now().UTC())
		if errors.Is(err, ErrSkillIndexBudgetExceeded) {
			budgetHit = true
			break
		}
		if err != nil {
			t.Fatalf("SetEnabled rune skill #%d unexpected err: %v", i, err)
		}
	}
	if !budgetHit {
		t.Fatalf("expected ErrSkillIndexBudgetExceeded before 30 max-length skills")
	}

	// Verify actual enabled Tier 0 index is strictly <= 4000 runes.
	enabledRows, err := st2.Skills().List(ctx, SkillFilter{EnabledOnly: true})
	if err != nil {
		t.Fatalf("List enabled st2: %v", err)
	}
	doms := make([]skills.Skill, len(enabledRows))
	for i, r := range enabledRows {
		doms[i] = r.ToDomain()
	}
	if runes := skills.IndexRunes(skills.BuildTier0Index(doms)); runes > skills.MaxIndexRunes {
		t.Fatalf("enabled Tier 0 index runes = %d, exceeds %d", runes, skills.MaxIndexRunes)
	}

	// Also verify Update cannot inflate an already-enabled skill past 4000 runes.
	// Disable last enabled, add a short enabled skill, then expand its name/desc past 4000.
	short := &Skill{
		ID:           "skill_short_expand",
		Slug:         "short-expand",
		Name:         "S",
		Description:  "D",
		BodyMarkdown: "# SOP",
		Source:       skills.SourceCustom,
		Enabled:      true,
	}
	if err := st2.Skills().Create(ctx, short); err != nil {
		t.Fatalf("create short enabled skill: %v", err)
	}
	expanded := *short
	expanded.Name = longName
	expanded.Description = longDesc
	if err := st2.Skills().Update(ctx, &expanded); !errors.Is(err, ErrSkillIndexBudgetExceeded) {
		t.Fatalf("Update inflating index past 4000 err = %v, want ErrSkillIndexBudgetExceeded", err)
	}
}

func TestS2A06_ConcurrentEnablementBudgetRace(t *testing.T) {
	ctx := context.Background()

	t.Run("concurrent 50-skill cap race", func(t *testing.T) {
		st, err := OpenSQLite(ctx, ":memory:")
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		defer func() { _ = st.Close() }()

		const total = 65
		ids := make([]string, total)
		for i := 0; i < total; i++ {
			id := fmt.Sprintf("skill_race_cnt_%03d", i)
			ids[i] = id
			if err := st.Skills().Create(ctx, &Skill{
				ID:           id,
				Slug:         fmt.Sprintf("rc-%03d", i),
				Name:         "R",
				Description:  "D",
				BodyMarkdown: "# Race SOP",
				Source:       skills.SourceCustom,
				Enabled:      false,
			}); err != nil {
				t.Fatalf("create %s: %v", id, err)
			}
		}

		start := make(chan struct{})
		var (
			wg        sync.WaitGroup
			succeeded atomic.Int32
			rejected  atomic.Int32
			otherErrs atomic.Int32
		)
		for _, id := range ids {
			wg.Add(1)
			go func(skillID string) {
				defer wg.Done()
				<-start
				err := st.Skills().SetEnabled(ctx, skillID, true, time.Now().UTC())
				switch {
				case err == nil:
					succeeded.Add(1)
				case errors.Is(err, ErrSkillEnabledLimitExceeded):
					rejected.Add(1)
				default:
					otherErrs.Add(1)
					t.Errorf("unexpected concurrent SetEnabled(%s) error: %v", skillID, err)
				}
			}(id)
		}
		close(start)
		wg.Wait()

		if otherErrs.Load() != 0 {
			t.Fatalf("encountered %d unexpected errors during concurrent enable", otherErrs.Load())
		}
		if succeeded.Load() != skills.MaxEnabledSkills {
			t.Fatalf("succeeded = %d, want exactly %d", succeeded.Load(), skills.MaxEnabledSkills)
		}
		if rejected.Load() != total-skills.MaxEnabledSkills {
			t.Fatalf("rejected = %d, want %d", rejected.Load(), total-skills.MaxEnabledSkills)
		}
		cnt, err := st.Skills().CountEnabled(ctx)
		if err != nil || cnt != skills.MaxEnabledSkills {
			t.Fatalf("final CountEnabled = %d (err=%v), want %d", cnt, err, skills.MaxEnabledSkills)
		}
	})

	t.Run("concurrent 4000-rune index budget race and mixed readers", func(t *testing.T) {
		st, err := OpenSQLite(ctx, ":memory:")
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		defer func() { _ = st.Close() }()

		const total = 32
		ids := make([]string, total)
		longName := strings.Repeat("技", skills.MaxNameRunes)
		longDesc := strings.Repeat("述", skills.MaxDescriptionRunes)
		for i := 0; i < total; i++ {
			id := fmt.Sprintf("skill_race_rune_%02d", i)
			ids[i] = id
			if err := st.Skills().Create(ctx, &Skill{
				ID:           id,
				Slug:         fmt.Sprintf("rune-race-%02d", i),
				Name:         longName,
				Description:  longDesc,
				BodyMarkdown: "# Rune Race SOP",
				Source:       skills.SourceImported,
				Enabled:      false,
			}); err != nil {
				t.Fatalf("create %s: %v", id, err)
			}
		}

		start := make(chan struct{})
		var (
			wg        sync.WaitGroup
			succeeded atomic.Int32
			budgetErr atomic.Int32
		)

		// Concurrent enablers racing against 4000-rune budget.
		for _, id := range ids {
			wg.Add(1)
			go func(skillID string) {
				defer wg.Done()
				<-start
				err := st.Skills().SetEnabled(ctx, skillID, true, time.Now().UTC())
				if err == nil {
					succeeded.Add(1)
				} else if errors.Is(err, ErrSkillIndexBudgetExceeded) {
					budgetErr.Add(1)
				} else {
					t.Errorf("unexpected rune-race SetEnabled(%s) error: %v", skillID, err)
				}
			}(id)
		}

		// Concurrent readers simulating load_skill / apis_list_skills during mutations.
		for r := 0; r < 8; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for iter := 0; iter < 15; iter++ {
					rows, err := st.Skills().List(ctx, SkillFilter{EnabledOnly: true})
					if err != nil {
						t.Errorf("concurrent List error: %v", err)
						return
					}
					doms := make([]skills.Skill, len(rows))
					for i, row := range rows {
						doms[i] = row.ToDomain()
					}
					if runes := skills.IndexRunes(skills.BuildTier0Index(doms)); runes > skills.MaxIndexRunes {
						t.Errorf("observed Tier 0 index runes %d > %d during concurrent read", runes, skills.MaxIndexRunes)
						return
					}
				}
			}()
		}

		close(start)
		wg.Wait()

		if succeeded.Load() == 0 || budgetErr.Load() == 0 {
			t.Fatalf("expected mix of successes and budget rejections, got succeeded=%d budgetErr=%d",
				succeeded.Load(), budgetErr.Load())
		}

		rows, err := st.Skills().List(ctx, SkillFilter{EnabledOnly: true})
		if err != nil {
			t.Fatalf("final List enabled: %v", err)
		}
		doms := make([]skills.Skill, len(rows))
		for i, row := range rows {
			doms[i] = row.ToDomain()
		}
		finalRunes := skills.IndexRunes(skills.BuildTier0Index(doms))
		if finalRunes > skills.MaxIndexRunes {
			t.Fatalf("final Tier 0 index runes = %d, exceeds %d", finalRunes, skills.MaxIndexRunes)
		}
	})
}

func TestM02_L03_AtomicUpdatePartialImportAndResetBuiltin(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	// 1. M-02: UpdatePartial with Enabled == nil preserves concurrent SetEnabled state atomically.
	custom := &Skill{
		ID:           "skill_m02_1",
		Slug:         "m02-preserve-enabled",
		Name:         "Initial",
		Description:  "Initial desc",
		Tags:         []string{"ops"},
		BodyMarkdown: "# Initial body",
		Source:       skills.SourceCustom,
		Enabled:      true,
	}
	if err := st.Skills().Create(ctx, custom); err != nil {
		t.Fatalf("Create: %v", err)
	}
	// Admin B disables the skill via PATCH /enabled.
	if err := st.Skills().SetEnabled(ctx, custom.ID, false, time.Now().UTC()); err != nil {
		t.Fatalf("SetEnabled(false): %v", err)
	}
	// Admin A submits PUT without `enabled` (nil): must keep Enabled == false!
	updated, err := st.Skills().UpdatePartial(ctx, SkillUpdateParams{
		ID:           custom.ID,
		Name:         "Edited Name",
		Description:  "Edited desc",
		Tags:         []string{"ops", "linux"},
		BodyMarkdown: "# Edited body",
		Enabled:      nil,
		UpdatedAt:    time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("UpdatePartial(Enabled=nil): %v", err)
	}
	if updated.Enabled {
		t.Fatalf("UpdatePartial with Enabled=nil overwrote disabled state to enabled=true")
	}
	if updated.Name != "Edited Name" {
		t.Fatalf("updated.Name = %q, want Edited Name", updated.Name)
	}
	// Re-enable via PATCH and submit another PUT without `enabled`: must keep Enabled == true!
	if err := st.Skills().SetEnabled(ctx, custom.ID, true, time.Now().UTC()); err != nil {
		t.Fatalf("SetEnabled(true): %v", err)
	}
	updated2, err := st.Skills().UpdatePartial(ctx, SkillUpdateParams{
		ID:           custom.ID,
		Name:         "Edited Name 2",
		Description:  "Edited desc 2",
		Tags:         []string{"ops"},
		BodyMarkdown: "# Edited body 2",
		Enabled:      nil,
		UpdatedAt:    time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("UpdatePartial second call: %v", err)
	}
	if !updated2.Enabled {
		t.Fatalf("UpdatePartial with Enabled=nil overwrote enabled state to enabled=false")
	}

	// 2. L-03: Atomic Import (new, conflict without overwrite, overwrite preserving builtin source)
	//    under concurrent contention.
	parsedNew, err := skills.ParseMarkdown([]byte("---\nslug: atomic-import-race\nname: Import V1\ndescription: Desc V1\n---\n\n# V1\n"))
	if err != nil {
		t.Fatalf("ParseMarkdown: %v", err)
	}
	start := make(chan struct{})
	var (
		wg        sync.WaitGroup
		createdN  atomic.Int32
		conflictN atomic.Int32
	)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, _, impErr := st.Skills().Import(ctx, SkillImportParams{
				ID:            fmt.Sprintf("skill_imp_race_%d", idx),
				Skill:         *parsedNew,
				OverwriteSlug: false,
				Now:           time.Now().UTC(),
			})
			switch {
			case impErr == nil:
				createdN.Add(1)
			case errors.Is(impErr, ErrAlreadyExists):
				conflictN.Add(1)
			default:
				t.Errorf("unexpected concurrent Import err: %v", impErr)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if createdN.Load() != 1 || conflictN.Load() != 7 {
		t.Fatalf("concurrent non-overwrite Import created=%d conflict=%d, want 1 and 7", createdN.Load(), conflictN.Load())
	}

	parsedV2, err := skills.ParseMarkdown([]byte("---\nslug: atomic-import-race\nname: Import V2\ndescription: Desc V2\n---\n\n# V2\n"))
	if err != nil {
		t.Fatalf("ParseMarkdown V2: %v", err)
	}
	overwrittenRec, overwritten, err := st.Skills().Import(ctx, SkillImportParams{
		ID:            "skill_imp_unused",
		Skill:         *parsedV2,
		OverwriteSlug: true,
		Now:           time.Now().UTC(),
	})
	if err != nil || !overwritten || overwrittenRec.Name != "Import V2" || overwrittenRec.Enabled {
		t.Fatalf("Import overwrite unexpected result: rec=%+v overwritten=%v err=%v", overwrittenRec, overwritten, err)
	}

	// 3. L-03: Atomic ResetBuiltin rejects non-builtin and restores builtin while preserving Enabled.
	if _, err := st.Skills().ResetBuiltin(ctx, custom.ID, time.Now().UTC()); !errors.Is(err, ErrSkillNotBuiltin) {
		t.Fatalf("ResetBuiltin on custom err = %v, want ErrSkillNotBuiltin", err)
	}
	builtinRec, err := st.Skills().GetBySlug(ctx, "linux-high-load-oom")
	if err != nil {
		t.Fatalf("GetBySlug builtin: %v", err)
	}
	if err := st.Skills().SetEnabled(ctx, builtinRec.ID, true, time.Now().UTC()); err != nil {
		t.Fatalf("enable builtin: %v", err)
	}
	if _, err := st.Skills().UpdatePartial(ctx, SkillUpdateParams{
		ID:           builtinRec.ID,
		Name:         "Modified Builtin",
		Description:  "Modified desc",
		BodyMarkdown: "# Modified",
		UpdatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatalf("modify builtin: %v", err)
	}
	resetRec, err := st.Skills().ResetBuiltin(ctx, builtinRec.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("ResetBuiltin: %v", err)
	}
	tpl, _ := skills.BuiltinBySlug("linux-high-load-oom")
	if !resetRec.Enabled || resetRec.Name != tpl.Name || resetRec.ContentSHA256 != tpl.ContentSHA256 {
		t.Fatalf("ResetBuiltin did not restore template cleanly while preserving enabled: %+v", resetRec)
	}
}
