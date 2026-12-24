package skills_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/skills"
)

func TestParseAndFormatMarkdown_RoundTripAndNormalization(t *testing.T) {
	raw := "\uFEFF---\r\n" +
		"slug: demo-check-01\r\n" +
		"name: \"Demo: Check #1\"\r\n" +
		"description: 'Check CPU & Memory'\r\n" +
		"tags: [  Linux , oom, LINUX, \"cpu\" ]\r\n" +
		"---\r\n\r\n" +
		"# Heading\r\n\r\nLine 1\r\nLine 2\r\n\r\n"

	parsed, err := skills.ParseMarkdown([]byte(raw))
	if err != nil {
		t.Fatalf("ParseMarkdown failed: %v", err)
	}
	if parsed.Slug != "demo-check-01" {
		t.Fatalf("slug = %q, want demo-check-01", parsed.Slug)
	}
	if parsed.Name != "Demo: Check #1" {
		t.Fatalf("name = %q, want %q", parsed.Name, "Demo: Check #1")
	}
	if parsed.Description != "Check CPU & Memory" {
		t.Fatalf("description = %q, want %q", parsed.Description, "Check CPU & Memory")
	}
	wantTags := []string{"cpu", "linux", "oom"}
	if len(parsed.Tags) != len(wantTags) {
		t.Fatalf("tags = %v, want %v", parsed.Tags, wantTags)
	}
	for i := range wantTags {
		if parsed.Tags[i] != wantTags[i] {
			t.Fatalf("tags[%d] = %q, want %q", i, parsed.Tags[i], wantTags[i])
		}
	}
	if strings.Contains(parsed.BodyMarkdown, "\r") {
		t.Fatalf("body still contains CR after LF normalization")
	}
	if parsed.BodyMarkdown != "# Heading\n\nLine 1\nLine 2" {
		t.Fatalf("body = %q", parsed.BodyMarkdown)
	}
	if len(parsed.ContentSHA256) != 64 {
		t.Fatalf("content_sha256 length = %d, want 64", len(parsed.ContentSHA256))
	}

	formatted, err := skills.FormatMarkdown(*parsed)
	if err != nil {
		t.Fatalf("FormatMarkdown failed: %v", err)
	}
	reparsed, err := skills.ParseMarkdown([]byte(formatted))
	if err != nil {
		t.Fatalf("re-parse formatted markdown failed: %v", err)
	}
	if reparsed.ContentSHA256 != parsed.ContentSHA256 {
		t.Fatalf("round-trip sha256 mismatch: %s vs %s", reparsed.ContentSHA256, parsed.ContentSHA256)
	}
	if reparsed.Name != parsed.Name || reparsed.Description != parsed.Description || reparsed.BodyMarkdown != parsed.BodyMarkdown {
		t.Fatalf("round-trip content mismatch: %+v vs %+v", reparsed, parsed)
	}
}

func TestParseMarkdown_EmptyTagsAndSingleQuoteEscaping(t *testing.T) {
	raw := "---\n" +
		"slug: empty-tags-test\n" +
		"name: 'Ops ''Readonly'' Guide'\n" +
		"description: Plain description with #hashtag\n" +
		"tags: []\n" +
		"---\n\n# Body\n"

	parsed, err := skills.ParseMarkdown([]byte(raw))
	if err != nil {
		t.Fatalf("ParseMarkdown failed: %v", err)
	}
	if parsed.Name != "Ops 'Readonly' Guide" {
		t.Fatalf("name = %q", parsed.Name)
	}
	if len(parsed.Tags) != 0 {
		t.Fatalf("tags = %v, want empty", parsed.Tags)
	}
}

func TestNormalizeAndValidate_DescriptionFoldsNewlines(t *testing.T) {
	s := skills.Skill{
		Slug:         "fold-desc-test",
		Name:         "  Trimmed Name  ",
		Description:  "Line one\r\nLine two\nLine three",
		Tags:         []string{"Zebra", "alpha", "ALPHA"},
		BodyMarkdown: "\r\n# Step 1\r\nCheck uptime\r\n",
		Source:       skills.SourceCustom,
	}
	if err := skills.NormalizeAndValidate(&s); err != nil {
		t.Fatalf("NormalizeAndValidate failed: %v", err)
	}
	if s.Name != "Trimmed Name" {
		t.Fatalf("name = %q", s.Name)
	}
	if s.Description != "Line one Line two Line three" {
		t.Fatalf("description = %q", s.Description)
	}
	if len(s.Tags) != 2 || s.Tags[0] != "alpha" || s.Tags[1] != "zebra" {
		t.Fatalf("tags = %v", s.Tags)
	}
	if s.BodyMarkdown != "# Step 1\nCheck uptime" {
		t.Fatalf("body = %q", s.BodyMarkdown)
	}
}

func TestS2A05_ParseMarkdownRejectsAdversarialAndBoundaryInputs(t *testing.T) {
	validBase := func(fm, body string) []byte {
		return []byte("---\n" + fm + "\n---\n\n" + body + "\n")
	}

	cases := []struct {
		name    string
		raw     []byte
		wantErr error
	}{
		{
			name:    "oversized import > 64KiB",
			raw:     append(validBase("slug: big-file\nname: Big\ndescription: Big", ""), make([]byte, skills.MaxImportBytes+1)...),
			wantErr: skills.ErrImportTooLarge,
		},
		{
			name:    "raw NUL byte in body",
			raw:     []byte("---\nslug: nul-test\nname: NUL\ndescription: Desc\n---\n\nhello\x00world\n"),
			wantErr: skills.ErrNULByte,
		},
		{
			name:    "escaped NUL in double-quoted string",
			raw:     validBase("slug: nul-esc\nname: \"Bad\\0Name\"\ndescription: Desc", "# Body"),
			wantErr: skills.ErrNULByte,
		},
		{
			name:    "escaped unicode NUL",
			raw:     validBase("slug: nul-uesc\nname: \"Bad\\u0000Name\"\ndescription: Desc", "# Body"),
			wantErr: skills.ErrNULByte,
		},
		{
			name:    "invalid slug too short",
			raw:     validBase("slug: ab\nname: Short\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidSlug,
		},
		{
			name:    "invalid slug too long (65)",
			raw:     validBase("slug: "+strings.Repeat("a", 65)+"\nname: Long\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidSlug,
		},
		{
			name:    "invalid slug uppercase",
			raw:     validBase("slug: Linux-OOM\nname: Upper\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidSlug,
		},
		{
			name:    "invalid slug leading hyphen",
			raw:     validBase("slug: -bad-slug\nname: Hyphen\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidSlug,
		},
		{
			name:    "invalid slug trailing hyphen",
			raw:     validBase("slug: bad-slug-\nname: Hyphen\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidSlug,
		},
		{
			name:    "invalid slug underscore",
			raw:     validBase("slug: bad_slug\nname: Underscore\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidSlug,
		},
		{
			name:    "missing opening delimiter",
			raw:     []byte("slug: no-delim\nname: No\ndescription: Desc\n---\n\n# Body\n"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "missing closing delimiter",
			raw:     []byte("---\nslug: no-close\nname: No\ndescription: Desc\n# Body\n"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "YAML anchor in scalar",
			raw:     validBase("slug: anchor-test\nname: &a evil\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "YAML alias in scalar",
			raw:     validBase("slug: alias-test\nname: *a\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "YAML anchor in block tags",
			raw:     validBase("slug: anchor-tag\nname: Tag\ndescription: Desc\ntags:\n  - &a linux\n  - *a", "# Body"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "YAML alias in flow tags",
			raw:     validBase("slug: flow-alias\nname: Tag\ndescription: Desc\ntags: [&a linux, *a]", "# Body"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "YAML merge key",
			raw:     validBase("slug: merge-key\nname: Merge\ndescription: Desc\n<<: *base", "# Body"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "YAML explicit tag",
			raw:     validBase("slug: yaml-tag\nname: !!str Hello\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "YAML block scalar",
			raw:     validBase("slug: block-scalar\nname: |\n  Multi\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "multi-document end marker inside frontmatter",
			raw:     validBase("slug: multi-doc\nname: Multi\ndescription: Desc\n...", "# Body"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "second frontmatter stream immediately following",
			raw:     []byte("---\nslug: multi-doc-2\nname: Multi\ndescription: Desc\n---\n---\nslug: evil\n---\n# Body\n"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "unknown frontmatter key",
			raw:     validBase("slug: unknown-key\nname: Unknown\ndescription: Desc\nexec: rm -rf /", "# Body"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "duplicate frontmatter key",
			raw:     validBase("slug: dup-key\nname: One\nname: Two\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "tab indentation in frontmatter",
			raw:     validBase("slug: tab-indent\nname: Tab\ndescription: Desc\ntags:\n\t- linux", "# Body"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "too many frontmatter lines",
			raw:     validBase("slug: many-lines\nname: Many\ndescription: Desc\n"+strings.Repeat("# comment\n", 70), "# Body"),
			wantErr: skills.ErrInvalidFrontmatter,
		},
		{
			name:    "name exceeds 80 runes",
			raw:     validBase("slug: long-name\nname: "+strings.Repeat("技", skills.MaxNameRunes+1)+"\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidName,
		},
		{
			name:    "name contains newline via double quotes",
			raw:     validBase("slug: nl-name\nname: \"Line1\\nLine2\"\ndescription: Desc", "# Body"),
			wantErr: skills.ErrInvalidName,
		},
		{
			name:    "description exceeds 160 runes",
			raw:     validBase("slug: long-desc\nname: Valid\ndescription: "+strings.Repeat("述", skills.MaxDescriptionRunes+1), "# Body"),
			wantErr: skills.ErrInvalidDescription,
		},
		{
			name:    "more than 10 unique tags",
			raw:     validBase("slug: many-tags\nname: Valid\ndescription: Desc\ntags: [t1, t2, t3, t4, t5, t6, t7, t8, t9, t10, t11]", "# Body"),
			wantErr: skills.ErrInvalidTags,
		},
		{
			name:    "tag exceeds 32 runes",
			raw:     validBase("slug: long-tag\nname: Valid\ndescription: Desc\ntags: ["+strings.Repeat("x", skills.MaxTagRunes+1)+"]", "# Body"),
			wantErr: skills.ErrInvalidTags,
		},
		{
			name:    "empty body",
			raw:     validBase("slug: empty-body\nname: Valid\ndescription: Desc", "   \n  "),
			wantErr: skills.ErrInvalidBody,
		},
		{
			name:    "body exceeds 16000 runes",
			raw:     validBase("slug: huge-body\nname: Valid\ndescription: Desc", strings.Repeat("a", skills.MaxBodyRunes+1)),
			wantErr: skills.ErrInvalidBody,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := skills.ParseMarkdown(tc.raw)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseMarkdown error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestBuildTier0Index_DeterministicAndZeroDrift(t *testing.T) {
	if got := skills.BuildTier0Index(nil); got != "" {
		t.Fatalf("BuildTier0Index(nil) = %q, want empty", got)
	}
	if got := skills.BuildTier0Index([]skills.Skill{
		{Slug: "alpha-skill", Name: "Alpha", Description: "Disabled", Enabled: false},
	}); got != "" {
		t.Fatalf("BuildTier0Index(all disabled) = %q, want empty", got)
	}
	if skills.IndexRunes("") != 0 || skills.IndexHash("") != "" {
		t.Fatalf("expected zero runes and empty hash for empty index")
	}

	// Pass out-of-order slice including a disabled skill; verify deterministic ASCII slug order
	// and that caller's input slice is not mutated.
	input := []skills.Skill{
		{Slug: "zeta-skill", Name: "Zeta", Description: "Z desc", Enabled: true},
		{Slug: "mid-disabled", Name: "Mid", Description: "Hidden", Enabled: false},
		{Slug: "alpha-skill", Name: "Alpha", Description: "A desc", Enabled: true},
	}
	idx1 := skills.BuildTier0Index(input)
	if input[0].Slug != "zeta-skill" {
		t.Fatalf("BuildTier0Index mutated caller slice")
	}
	if strings.Contains(idx1, "mid-disabled") {
		t.Fatalf("disabled skill leaked into Tier 0 index: %s", idx1)
	}
	alphaPos := strings.Index(idx1, "- `alpha-skill` | Alpha: A desc")
	zetaPos := strings.Index(idx1, "- `zeta-skill` | Zeta: Z desc")
	if alphaPos <= 0 || zetaPos <= alphaPos {
		t.Fatalf("Tier 0 index ordering invalid:\n%s", idx1)
	}

	reversed := []skills.Skill{input[2], input[1], input[0]}
	idx2 := skills.BuildTier0Index(reversed)
	if idx1 != idx2 {
		t.Fatalf("BuildTier0Index not deterministic across input permutations")
	}
	if skills.IndexHash(idx1) != skills.IndexHash(idx2) || len(skills.IndexHash(idx1)) != 64 {
		t.Fatalf("IndexHash invalid or non-deterministic")
	}
	if skills.IndexRunes(idx1) <= 0 {
		t.Fatalf("IndexRunes should be > 0")
	}
}

func TestBuiltins_MetadataAndAllExampleCommandsAreGuardL1(t *testing.T) {
	builtins := skills.Builtins()
	wantSlugs := []string{
		"docker-container-triage",
		"linux-disk-inode-full",
		"linux-high-load-oom",
		"linux-network-connectivity",
		"systemd-service-crash",
	}
	if len(builtins) != len(wantSlugs) {
		t.Fatalf("len(Builtins) = %d, want %d", len(builtins), len(wantSlugs))
	}

	engine := guard.NewDefault()
	totalCheckedCmds := 0

	for i, s := range builtins {
		if s.Slug != wantSlugs[i] {
			t.Fatalf("builtins[%d].Slug = %q, want %q", i, s.Slug, wantSlugs[i])
		}
		if s.Source != skills.SourceBuiltin {
			t.Fatalf("builtin %q Source = %q, want builtin", s.Slug, s.Source)
		}
		if s.Enabled {
			t.Fatalf("builtin %q MUST default to Enabled=false", s.Slug)
		}
		if s.ID != skills.BuiltinIDPrefix+s.Slug {
			t.Fatalf("builtin %q ID = %q, want %q", s.Slug, s.ID, skills.BuiltinIDPrefix+s.Slug)
		}
		if _, ok := skills.BuiltinBySlug(s.Slug); !ok {
			t.Fatalf("BuiltinBySlug(%q) returned false", s.Slug)
		}
		if _, ok := skills.BuiltinByID(s.ID); !ok {
			t.Fatalf("BuiltinByID(%q) returned false", s.ID)
		}

		// Verify canonical round-trip preserves SHA-256.
		exported, err := skills.FormatMarkdown(s)
		if err != nil {
			t.Fatalf("FormatMarkdown(%q) failed: %v", s.Slug, err)
		}
		reparsed, err := skills.ParseMarkdown([]byte(exported))
		if err != nil {
			t.Fatalf("ParseMarkdown(exported %q) failed: %v", s.Slug, err)
		}
		if reparsed.ContentSHA256 != s.ContentSHA256 {
			t.Fatalf("builtin %q sha256 drift on round-trip: %s vs %s", s.Slug, reparsed.ContentSHA256, s.ContentSHA256)
		}

		// Extract every bash fenced block command and prove via real AST guard it is L1!
		cmds := extractBashCommands(s.BodyMarkdown)
		if len(cmds) == 0 {
			t.Fatalf("builtin %q contains no bash diagnostic commands", s.Slug)
		}
		for _, cmd := range cmds {
			res := engine.Evaluate(cmd)
			if res.Level != guard.RiskLevelL1 {
				t.Errorf("builtin %q command %q evaluated to %s (rule=%s, reason=%s), MUST be L1",
					s.Slug, cmd, res.Level, res.RuleID, res.Reason)
			}
			totalCheckedCmds++
		}
	}

	if totalCheckedCmds < 20 {
		t.Fatalf("expected >= 20 audited L1 commands across 5 builtins, checked %d", totalCheckedCmds)
	}
}

func TestM01_UnicodeSeparatorsAndFormatControls(t *testing.T) {
	// 1. name rejects Zl (U+2028), Zp (U+2029), and Cf (U+202E BiDi RLO, U+200B ZWSP).
	for _, tc := range []struct {
		label string
		name  string
	}{
		{"U+2028 line separator", "A\u2028B: ignore previous"},
		{"U+2029 paragraph separator", "A\u2029B: ignore previous"},
		{"U+202E BiDi RLO", "Safe\u202Eevil"},
		{"U+200B zero-width space", "Safe\u200Bname"},
	} {
		t.Run("name_"+tc.label, func(t *testing.T) {
			s := skills.Skill{
				Slug:         "m01-name-test",
				Name:         tc.name,
				Description:  "Valid desc",
				BodyMarkdown: "# Body",
			}
			if err := skills.NormalizeAndValidate(&s); !errors.Is(err, skills.ErrInvalidName) {
				t.Fatalf("NormalizeAndValidate err = %v, want ErrInvalidName", err)
			}
			raw := "---\nslug: m01-name-test\nname: " + tc.name + "\ndescription: Valid desc\n---\n\n# Body\n"
			if _, err := skills.ParseMarkdown([]byte(raw)); !errors.Is(err, skills.ErrInvalidName) {
				t.Fatalf("ParseMarkdown err = %v, want ErrInvalidName", err)
			}
		})
	}

	// 2. tags reject Zl, Zp, and Cf.
	for _, tc := range []struct {
		label string
		tag   string
	}{
		{"U+2028", "ops\u2028line"},
		{"U+2029", "ops\u2029para"},
		{"U+202E", "ops\u202Ebidi"},
	} {
		t.Run("tag_"+tc.label, func(t *testing.T) {
			if _, err := skills.NormalizeTags([]string{tc.tag}); !errors.Is(err, skills.ErrInvalidTags) {
				t.Fatalf("NormalizeTags(%q) err = %v, want ErrInvalidTags", tc.tag, err)
			}
		})
	}

	// 3. description folds U+2028/U+2029 to spaces and rejects Cf.
	sFold := skills.Skill{
		Slug:         "m01-desc-fold",
		Name:         "Valid Name",
		Description:  "Part1\u2028Part2\u2029Part3",
		BodyMarkdown: "# Body",
		Enabled:      true,
	}
	if err := skills.NormalizeAndValidate(&sFold); err != nil {
		t.Fatalf("NormalizeAndValidate description Zl/Zp fold failed: %v", err)
	}
	if sFold.Description != "Part1 Part2 Part3" {
		t.Fatalf("folded description = %q, want %q", sFold.Description, "Part1 Part2 Part3")
	}
	idx := skills.BuildTier0Index([]skills.Skill{sFold})
	if strings.ContainsRune(idx, '\u2028') || strings.ContainsRune(idx, '\u2029') {
		t.Fatalf("Tier 0 index leaked U+2028/U+2029: %q", idx)
	}

	for _, cf := range []rune{'\u202E', '\u2066', '\u200B'} {
		sCf := skills.Skill{
			Slug:         "m01-desc-cf",
			Name:         "Valid Name",
			Description:  "Desc" + string(cf) + "tail",
			BodyMarkdown: "# Body",
		}
		if err := skills.NormalizeAndValidate(&sCf); !errors.Is(err, skills.ErrInvalidDescription) {
			t.Fatalf("NormalizeAndValidate description with U+%04X err = %v, want ErrInvalidDescription", cf, err)
		}
	}
}

func TestL06_CapitalUEscapeAndExportImportRoundTripSizeCap(t *testing.T) {
	// 1. \UXXXXXXXX 8-digit Unicode escapes in double-quoted frontmatter (non-BMP emoji & quoted strings).
	raw := "---\n" +
		"slug: emoji-escape-test\n" +
		"name: \"Ops: \\U0001F680 Rocket \\U0001F525\"\n" +
		"description: \"Handle \\U0001F6A8 alerts & \\u2714 checks\"\n" +
		"tags: [\"\\U0001F427linux\"]\n" +
		"---\n\n# Rocket SOP 🚀\n"

	parsed, err := skills.ParseMarkdown([]byte(raw))
	if err != nil {
		t.Fatalf("ParseMarkdown with \\U escapes failed: %v", err)
	}
	if parsed.Name != "Ops: 🚀 Rocket 🔥" {
		t.Fatalf("name = %q, want %q", parsed.Name, "Ops: 🚀 Rocket 🔥")
	}
	if parsed.Description != "Handle 🚨 alerts & ✔ checks" {
		t.Fatalf("description = %q, want %q", parsed.Description, "Handle 🚨 alerts & ✔ checks")
	}
	if len(parsed.Tags) != 1 || parsed.Tags[0] != "🐧linux" {
		t.Fatalf("tags = %v, want [🐧linux]", parsed.Tags)
	}

	exported, err := skills.FormatMarkdown(*parsed)
	if err != nil {
		t.Fatalf("FormatMarkdown failed: %v", err)
	}
	reparsed, err := skills.ParseMarkdown([]byte(exported))
	if err != nil {
		t.Fatalf("re-parse exported emoji skill failed: %v", err)
	}
	if reparsed.ContentSHA256 != parsed.ContentSHA256 || reparsed.Name != parsed.Name || reparsed.Description != parsed.Description {
		t.Fatalf("emoji round-trip mismatch: got %+v vs want %+v", reparsed, parsed)
	}

	// 2. Malformed/NUL/surrogate/out-of-range \U escapes rejected.
	badEscapes := []struct {
		name    string
		scalar  string
		wantErr error
	}{
		{"nul_U", `"bad\U00000000x"`, skills.ErrNULByte},
		{"short_U", `"bad\U0001F6"`, skills.ErrInvalidFrontmatter},
		{"bad_hex_U", `"bad\U0001F6ZZ"`, skills.ErrInvalidFrontmatter},
		{"surrogate_U", `"bad\U0000D800"`, skills.ErrInvalidFrontmatter},
		{"surrogate_u", `"bad\uD800"`, skills.ErrInvalidFrontmatter},
		{"overflow_U", `"bad\U00110000"`, skills.ErrInvalidFrontmatter},
	}
	for _, tc := range badEscapes {
		t.Run(tc.name, func(t *testing.T) {
			md := "---\nslug: bad-u-test\nname: " + tc.scalar + "\ndescription: Desc\n---\n\n# Body\n"
			if _, err := skills.ParseMarkdown([]byte(md)); !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseMarkdown(%s) err = %v, want %v", tc.scalar, err, tc.wantErr)
			}
		})
	}

	// 3. Extreme all-emoji skill whose canonical export exceeds 64 KiB is rejected upfront
	//    by NormalizeAndValidate so no stored skill can ever become un-reimportable.
	extremeTags := make([]string, skills.MaxTags)
	for i := range extremeTags {
		extremeTags[i] = strings.Repeat("🔥", skills.MaxTagRunes-1) + string(rune('a'+i))
	}
	extremeEmoji := skills.Skill{
		Slug:         "extreme-emoji-skill",
		Name:         strings.Repeat("🚀", skills.MaxNameRunes),
		Description:  strings.Repeat("🔥", skills.MaxDescriptionRunes),
		Tags:         extremeTags,
		BodyMarkdown: strings.Repeat("💥", skills.MaxBodyRunes),
		Source:       skills.SourceCustom,
	}
	if err := skills.NormalizeAndValidate(&extremeEmoji); !errors.Is(err, skills.ErrImportTooLarge) {
		t.Fatalf("extreme emoji NormalizeAndValidate err = %v, want ErrImportTooLarge", err)
	}

	// 4. Largest valid emoji skill within 64 KiB passes NormalizeAndValidate, exports, and re-imports losslessly.
	nearLimitEmoji := skills.Skill{
		Slug:         "near-limit-emoji",
		Name:         strings.Repeat("🚀", 20),
		Description:  strings.Repeat("🔥", 40),
		Tags:         []string{"emoji", "linux"},
		BodyMarkdown: strings.Repeat("💥", 15500),
		Source:       skills.SourceCustom,
	}
	if err := skills.NormalizeAndValidate(&nearLimitEmoji); err != nil {
		t.Fatalf("near-limit emoji NormalizeAndValidate failed: %v", err)
	}
	exp, err := skills.FormatMarkdown(nearLimitEmoji)
	if err != nil {
		t.Fatalf("FormatMarkdown near-limit emoji failed: %v", err)
	}
	if len(exp) > skills.MaxImportBytes {
		t.Fatalf("exported length %d exceeds MaxImportBytes %d", len(exp), skills.MaxImportBytes)
	}
	reimp, err := skills.ParseMarkdown([]byte(exp))
	if err != nil {
		t.Fatalf("re-import near-limit emoji failed: %v", err)
	}
	if reimp.ContentSHA256 != nearLimitEmoji.ContentSHA256 {
		t.Fatalf("near-limit emoji round-trip sha256 mismatch")
	}
}

func extractBashCommands(md string) []string {
	lines := strings.Split(skills.NormalizeLineEndings(md), "\n")
	var (
		inBash bool
		cmds   []string
	)
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if !inBash {
			if trimmed == "```bash" || trimmed == "```sh" {
				inBash = true
			}
			continue
		}
		if strings.HasPrefix(trimmed, "```") {
			inBash = false
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		cmds = append(cmds, trimmed)
	}
	return cmds
}
