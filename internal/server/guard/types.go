package guard

import "errors"

// RiskLevel represents the deterministic command risk tier defined by APIS.
type RiskLevel string

const (
	// RiskLevelL1 denotes safe, read-only commands allowed to run automatically.
	RiskLevelL1 RiskLevel = "L1"
	// RiskLevelL2 denotes mutating, unknown, or structurally complex commands
	// that require human approval unless temporary session auto-mode is active.
	RiskLevelL2 RiskLevel = "L2"
	// RiskLevelL3 denotes catastrophic red-line commands that are always
	// blocked for explicit human confirmation, even in temporary auto-mode.
	RiskLevelL3 RiskLevel = "L3"
)

// RuleID identifies the deterministic rule that produced an evaluation Result.
type RuleID string

const (
	// L3 red-line rule IDs.
	RuleL3RmProtectedPath   RuleID = "L3_RM_PROTECTED_PATH"
	RuleL3BlockDeviceTool   RuleID = "L3_BLOCK_DEVICE_TOOL"
	RuleL3SystemPower       RuleID = "L3_SYSTEM_POWER"
	RuleL3RootPermRecursive RuleID = "L3_ROOT_PERM_RECURSIVE"
	RuleL3RawDeviceWrite    RuleID = "L3_RAW_DEVICE_WRITE"
	RuleL3ForkBomb          RuleID = "L3_FORK_BOMB"

	// L1 allowlist rule IDs.
	RuleL1BuiltinAllowlist RuleID = "L1_BUILTIN_ALLOWLIST"
	RuleL1CustomAllowlist  RuleID = "L1_CUSTOM_ALLOWLIST"

	// L2 fallback / gate rule IDs.
	RuleL2InvalidInput      RuleID = "L2_INVALID_INPUT"
	RuleL2EmptyCommand      RuleID = "L2_EMPTY_COMMAND"
	RuleL2ParseError        RuleID = "L2_PARSE_ERROR"
	RuleL2DisallowedSyntax  RuleID = "L2_DISALLOWED_SYNTAX"
	RuleL2Redirection       RuleID = "L2_REDIRECTION"
	RuleL2DynamicExpansion  RuleID = "L2_DYNAMIC_EXPANSION"
	RuleL2EnvAssignment     RuleID = "L2_ENV_ASSIGNMENT"
	RuleL2CommandNotAllowed RuleID = "L2_COMMAND_NOT_ALLOWED"
	RuleL2ArgNotAllowed     RuleID = "L2_ARG_NOT_ALLOWED"
)

// Sentinel errors returned when validating user-supplied guard policies.
var (
	// ErrInvalidCustomCommand indicates a custom L1 command name is empty or
	// contains illegal characters (paths, whitespace, or shell metacharacters).
	ErrInvalidCustomCommand = errors.New("guard: invalid custom whitelist command name")
	// ErrForbiddenCustomCommand indicates a custom L1 command attempts to
	// allowlist a destructive command, generic writer, shell, or wrapper.
	ErrForbiddenCustomCommand = errors.New("guard: forbidden command cannot be added to L1 whitelist")
)

// Result holds the deterministic security classification of a shell command.
type Result struct {
	Level          RiskLevel `json:"level"`
	RuleID         RuleID    `json:"rule_id"`
	Reason         string    `json:"reason"`
	MatchedCommand string    `json:"matched_command,omitempty"`
}

// RequiresApproval enforces the core APIS safety invariant: L3 red-line
// commands always require explicit human approval even when session auto-mode
// is active; unknown levels fail closed.
func (r Result) RequiresApproval(autoModeActive bool) bool {
	switch r.Level {
	case RiskLevelL1:
		return false
	case RiskLevelL2:
		return !autoModeActive
	default: // RiskLevelL3 and any unknown/zero value fail closed.
		return true
	}
}

// Config maps to persisted L1 whitelist customization in the settings table.
type Config struct {
	CustomWhitelist []string `json:"custom_whitelist"`
	DisabledBuiltin []string `json:"disabled_builtin"`
}

// RuleMeta describes a built-in L1 or L3 rule for display in security settings.
type RuleMeta struct {
	ID           string    `json:"id"`
	Level        RiskLevel `json:"level"`
	Command      string    `json:"command,omitempty"`
	Description  string    `json:"description"`
	Configurable bool      `json:"configurable"` // true for L1, false (read-only) for L3
}

// Evaluator is the decoupled interface consumed by the AI orchestration engine.
type Evaluator interface {
	Evaluate(command string) Result
}
