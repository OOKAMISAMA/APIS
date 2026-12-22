package l3

import "mvdan.cc/sh/v3/syntax"

// RuleID identifies a deterministic L3 catastrophic red-line rule.
type RuleID string

const (
	// RuleRmProtectedPath blocks recursive deletion of /, core system directories,
	// their globs/braces, or unexpanded variable paths.
	RuleRmProtectedPath RuleID = "L3_RM_PROTECTED_PATH"
	// RuleBlockDeviceTool blocks formatting, partitioning, wiping block devices,
	// or writing to /dev/ targets via dd.
	RuleBlockDeviceTool RuleID = "L3_BLOCK_DEVICE_TOOL"
	// RuleSystemPower blocks system shutdown, reboot, halt, or poweroff transitions.
	RuleSystemPower RuleID = "L3_SYSTEM_POWER"
	// RuleRootPermRecursive blocks recursive chmod/chown on / or core system directories.
	RuleRootPermRecursive RuleID = "L3_ROOT_PERM_RECURSIVE"
	// RuleRawDeviceWrite blocks direct writes or redirections to raw block devices
	// (/dev/sd*, /dev/nvme*, etc.) and /proc/sysrq-trigger.
	RuleRawDeviceWrite RuleID = "L3_RAW_DEVICE_WRITE"
	// RuleForkBomb blocks AST-detected fork bomb function definitions.
	RuleForkBomb RuleID = "L3_FORK_BOMB"
	// RuleAnalysisTruncated indicates AST expansion/unwrap/recursion exceeded
	// deterministic analysis bounds and failed closed.
	RuleAnalysisTruncated RuleID = "L3_ANALYSIS_TRUNCATED"

	// No-auto-approve L2 hazard rule IDs (cannot be auto-executed during auto_mode_until,
	// while still permitting explicit human approval).
	RuleNoAutoDynamicCommand    RuleID = "L2_NO_AUTO_DYNAMIC_COMMAND"
	RuleNoAutoDynamicTarget     RuleID = "L2_NO_AUTO_DYNAMIC_TARGET"
	RuleNoAutoOpaqueShellPipe   RuleID = "L2_NO_AUTO_OPAQUE_SHELL_PIPE"
	RuleNoAutoInlineInterpreter RuleID = "L2_NO_AUTO_INLINE_INTERPRETER"
)

// RuleMeta describes a built-in read-only L3 red-line rule for UI/settings display.
type RuleMeta struct {
	ID          string
	Command     string
	Description string
}

// Match holds details of a deterministic L3 red-line hit.
type Match struct {
	RuleID         RuleID `json:"rule_id"`
	Reason         string `json:"reason"`
	MatchedCommand string `json:"matched_command,omitempty"`
}

// InspectStatus classifies the outcome of inspecting a raw shell command string.
type InspectStatus string

const (
	// StatusAllowed indicates the command parsed cleanly as Bash AST and did not
	// trigger any L3 catastrophic red-line rule.
	StatusAllowed InspectStatus = "ALLOWED"
	// StatusBlockedL3 indicates the command triggered an L3 catastrophic red-line.
	StatusBlockedL3 InspectStatus = "BLOCKED_L3"
	// StatusAnalysisTruncated indicates AST expansion, wrapper unwrapping, or
	// nested script analysis hit a safety bound and cannot prove safety (fail-closed).
	StatusAnalysisTruncated InspectStatus = "ANALYSIS_TRUNCATED"
	// StatusParseError indicates the command failed Bash AST parsing (illegal or
	// obfuscated syntax) without triggering an L3 red-line during error recovery.
	StatusParseError InspectStatus = "PARSE_ERROR"
	// StatusInvalidNUL indicates the command contains illegal NUL (\x00) bytes
	// without revealing an L3 payload when stripped/truncated.
	StatusInvalidNUL InspectStatus = "INVALID_NUL"
)

// InspectResult is the deterministic output of Inspect / InspectWithCWD.
type InspectResult struct {
	Status             InspectStatus
	Match              Match
	ParseErr           error
	Stmts              []*syntax.Stmt
	AutoApproveBlocked bool
	AutoApproveMatch   Match
}

// Blocked reports whether the command MUST be rejected by an execution gate
// (fail-closed: any status other than StatusAllowed returns true).
func (r InspectResult) Blocked() bool {
	return r.Status != StatusAllowed
}
