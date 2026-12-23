package skills

import (
	"embed"
	"fmt"
	"sort"
)

// BuiltinIDPrefix is the deterministic ID prefix used for seeded built-in skills.
const BuiltinIDPrefix = "skill_builtin_"

//go:embed builtin_templates/*.md
var builtinTemplatesFS embed.FS

var builtinTemplateFiles = []string{
	"builtin_templates/docker-container-triage.md",
	"builtin_templates/linux-disk-inode-full.md",
	"builtin_templates/linux-high-load-oom.md",
	"builtin_templates/linux-network-connectivity.md",
	"builtin_templates/systemd-service-crash.md",
}

var (
	parsedBuiltins     []Skill
	parsedBuiltinsByID map[string]Skill
	parsedBuiltinsSlug map[string]Skill
)

func init() {
	loaded := make([]Skill, 0, len(builtinTemplateFiles))
	bySlug := make(map[string]Skill, len(builtinTemplateFiles))
	byID := make(map[string]Skill, len(builtinTemplateFiles))

	for _, path := range builtinTemplateFiles {
		raw, err := builtinTemplatesFS.ReadFile(path)
		if err != nil {
			panic(fmt.Sprintf("skills: read embedded builtin template %q: %v", path, err))
		}
		parsed, err := ParseMarkdown(raw)
		if err != nil {
			panic(fmt.Sprintf("skills: parse embedded builtin template %q: %v", path, err))
		}
		if _, dup := bySlug[parsed.Slug]; dup {
			panic(fmt.Sprintf("skills: duplicate builtin slug %q", parsed.Slug))
		}
		parsed.ID = BuiltinIDPrefix + parsed.Slug
		parsed.Source = SourceBuiltin
		parsed.Enabled = false

		loaded = append(loaded, *parsed)
		bySlug[parsed.Slug] = *parsed
		byID[parsed.ID] = *parsed
	}

	sort.Slice(loaded, func(i, j int) bool {
		return loaded[i].Slug < loaded[j].Slug
	})

	parsedBuiltins = loaded
	parsedBuiltinsSlug = bySlug
	parsedBuiltinsByID = byID
}

// Builtins returns fresh copies of all embedded built-in Ops Skills ordered by
// slug ASCII ascending. All built-in skills default to Enabled == false.
func Builtins() []Skill {
	out := make([]Skill, len(parsedBuiltins))
	for i, s := range parsedBuiltins {
		out[i] = s.Clone()
	}
	return out
}

// BuiltinBySlug returns a fresh copy of the embedded built-in template matching slug.
func BuiltinBySlug(slug string) (Skill, bool) {
	s, ok := parsedBuiltinsSlug[slug]
	if !ok {
		return Skill{}, false
	}
	return s.Clone(), true
}

// BuiltinByID returns a fresh copy of the embedded built-in template matching id.
func BuiltinByID(id string) (Skill, bool) {
	s, ok := parsedBuiltinsByID[id]
	if !ok {
		return Skill{}, false
	}
	return s.Clone(), true
}

// IsBuiltinSlug reports whether slug belongs to an embedded built-in template.
func IsBuiltinSlug(slug string) bool {
	_, ok := parsedBuiltinsSlug[slug]
	return ok
}
