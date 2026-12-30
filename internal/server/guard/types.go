package guard

import (
	"errors"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
)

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
	// L3 red-line rule IDs (Single Source of Truth in internal/guard/l3).
	RuleL3RmProtectedPath   RuleID = RuleID(l3.RuleRmProtectedPath)
	RuleL3BlockDeviceTool   RuleID = RuleID(l3.RuleBlockDeviceTool)
	RuleL3SystemPower       RuleID = RuleID(l3.RuleSystemPower)
	RuleL3RootPermRecursive RuleID = RuleID(l3.RuleRootPermRecursive)
	RuleL3RawDeviceWrite    RuleID = RuleID(l3.RuleRawDeviceWrite)
	RuleL3ForkBomb          RuleID = RuleID(l3.RuleForkBomb)
	RuleL3AnalysisTruncated RuleID = RuleID(l3.RuleAnalysisTruncated)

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
	RuleL2CommandNotAllowed     RuleID = "L2_COMMAND_NOT_ALLOWED"
	RuleL2ArgNotAllowed         RuleID = "L2_ARG_NOT_ALLOWED"
	RuleL2NoAutoDynamicCommand  RuleID = RuleID(l3.RuleNoAutoDynamicCommand)
	RuleL2NoAutoDynamicTarget   RuleID = RuleID(l3.RuleNoAutoDynamicTarget)
	RuleL2NoAutoOpaqueShellPipe RuleID = RuleID(l3.RuleNoAutoOpaqueShellPipe)
	RuleL2NoAutoInlineInterp    RuleID = RuleID(l3.RuleNoAutoInlineInterpreter)
	RuleL2Layer0HardBlock       RuleID = "L2_LAYER0_HARD_BLOCK"
)

// Smart auto-mode tier levels (mirroring store.AutoModeLevel values).
const (
	AutoModeLevelSmartReadonly = "smart_readonly"
	AutoModeLevelSmartOps      = "smart_ops"
)

// Structured AutoApproveBlockCode values describing why a command was not
// auto-approved by the deterministic guard layers.
const (
	BlockCodeL3HardBlock           = "L3_HARD_BLOCK"
	BlockCodeAnalysisTruncated     = "ANALYSIS_TRUNCATED"
	BlockCodeInvalidNUL            = "INVALID_NUL"
	BlockCodeASTParseError         = "AST_PARSE_ERROR"
	BlockCodeEmptyCommand          = "EMPTY_COMMAND"
	BlockCodeNoAutoDynamicCommand  = "NO_AUTO_DYNAMIC_COMMAND"
	BlockCodeNoAutoDynamicTarget   = "NO_AUTO_DYNAMIC_TARGET"
	BlockCodeNoAutoOpaqueShellPipe = "NO_AUTO_OPAQUE_SHELL_PIPE"
	BlockCodeNoAutoInlineInterp    = "NO_AUTO_INLINE_INTERPRETER"
	BlockCodeGTFOBinsFlagBlock     = "GTFOBINS_FLAG_BLOCK"
	BlockCodeSensitiveTargetBlock  = "SENSITIVE_TARGET_BLOCK"
	BlockCodeExfilFlagBlock        = "EXFIL_FLAG_BLOCK"
	BlockCodeCloudMetadataBlock    = "CLOUD_METADATA_BLOCK"
	BlockCodeASTSummaryTruncated   = "AST_SUMMARY_TRUNCATED"
	BlockCodeNotInStaticAllowlist  = "NOT_IN_STATIC_ALLOWLIST"
)

// Deterministic bounds applied when extracting ASTSummary to prevent oversized
// commands from bloating Layer 2 LLM reviewer payloads.
const (
	MaxASTSummaryCommands       = 16
	MaxASTSummaryArgsPerCommand = 32
	MaxASTSummaryArgBytes       = 256
	MaxASTSummaryRedirects      = 16
)

// ASTRedirect summarizes a single AST-extracted redirection node.
type ASTRedirect struct {
	Op     string `json:"op"`
	FD     string `json:"fd,omitempty"`
	Target string `json:"target"`
}

// ASTCommand summarizes a single AST-extracted CallExpr command invocation.
type ASTCommand struct {
	Name string   `json:"name"`
	Args []string `json:"args,omitempty"`
}

// ASTSummary is a deterministic, bounded structural summary extracted from
// mvdan.cc/sh/v3/syntax AST for downstream Layer 2 LLM semantic review.
type ASTSummary struct {
	StmtCount        int           `json:"stmt_count"`
	HasPipe          bool          `json:"has_pipe"`
	HasLogicalChain  bool          `json:"has_logical_chain"`
	HasSudo          bool          `json:"has_sudo"`
	HasComments      bool          `json:"has_comments"`
	Truncated        bool          `json:"truncated,omitempty"`
	OmittedCommands  int           `json:"omitted_commands,omitempty"`
	OmittedArgs      int           `json:"omitted_args,omitempty"`
	OmittedRedirects int           `json:"omitted_redirects,omitempty"`
	Redirects        []ASTRedirect `json:"redirects"`
	Commands         []ASTCommand  `json:"commands"`
}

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
	Level                  RiskLevel   `json:"level"`
	RuleID                 RuleID      `json:"rule_id"`
	Reason                 string      `json:"reason"`
	MatchedCommand         string      `json:"matched_command,omitempty"`
	AutoApproveBlocked     bool        `json:"auto_approve_blocked,omitempty"`
	Layer0HardBlocked      bool        `json:"layer0_hard_blocked,omitempty"`
	LLMReviewEligible      bool        `json:"llm_review_eligible,omitempty"`
	AutoApproveBlockCode   string      `json:"auto_approve_block_code,omitempty"`
	AutoApproveBlockReason string      `json:"auto_approve_block_reason,omitempty"`
	ASTSummary             *ASTSummary `json:"ast_summary,omitempty"`
}

// IsUndecidable reports whether the Shell AST engine could not deterministically
// parse or classify the command (illegal NUL byte, AST parse failure, or
// empty/comment-only input). Callers on external execution surfaces MUST
// fail-closed on undecidable inputs instead of treating them as approvable L2.
func (r Result) IsUndecidable() bool {
	switch r.RuleID {
	case RuleL2InvalidInput, RuleL2ParseError, RuleL2EmptyCommand:
		return true
	default:
		return false
	}
}

// RequiresApproval enforces the core APIS safety invariant: L3 red-line
// commands and high-risk no-auto-approve L2 commands (dynamic command/target,
// opaque/encoded shell pipes, inline interpreters) always require explicit
// human approval even when session auto-mode is active; unknown levels fail closed.
func (r Result) RequiresApproval(autoModeActive bool) bool {
	switch r.Level {
	case RiskLevelL1:
		return false
	case RiskLevelL2:
		if r.AutoApproveBlocked {
			return true
		}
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

// AutoModeEvaluator extends Evaluator with tier-aware evaluation for Smart Auto
// Mode (`smart_readonly` vs `smart_ops`) while preserving backwards compatibility
// with existing Evaluator mocks and callers.
type AutoModeEvaluator interface {
	Evaluator
	EvaluateForAutoMode(command string, level string) Result
}
