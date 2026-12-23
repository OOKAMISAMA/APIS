// Package skills implements the APIS Ops Skills domain model, strict standard
// SKILL.md (restricted YAML Frontmatter + Markdown) parsing and formatting,
// deterministic Tier 0 index rendering, and embedded read-only built-in SOP
// templates.
//
// Security and engineering invariants:
//   - Zero third-party dependencies (pure Go standard library, CGO_ENABLED=0 safe).
//   - Skills are purely advisory declarative runbooks; they never alter guard
//     AST policies or bypass L1/L2/L3 execution boundaries.
//   - All built-in templates are embedded read-only SOPs defaulting to disabled
//     (enabled = false) for zero-drift upgrades.
package skills
