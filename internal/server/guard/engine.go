package guard

import (
	"fmt"
	"strings"
	"sync"
)

var _ Evaluator = (*Engine)(nil)

// Engine is the deterministic, concurrency-safe Shell AST security risk engine.
// It evaluates commands strictly in the order:
//
//	L3 catastrophic red lines (never bypassed, even in auto-mode)
//	  -> AST syntax error fail-closed to L2
//	  -> L1 read-only allowlist (strict AST structure + per-segment validators + custom whitelist)
//	  -> L2 default approval fallback
type Engine struct {
	mu     sync.RWMutex
	policy *policySnapshot
}

// NewDefault creates an Engine with built-in L1/L3 rules and no custom overrides.
func NewDefault() *Engine {
	return &Engine{
		policy: newDefaultPolicySnapshot(),
	}
}

// New creates an Engine configured with the given custom L1 allowlist and
// disabled built-in command settings.
func New(cfg Config) (*Engine, error) {
	snap, err := buildPolicySnapshot(cfg)
	if err != nil {
		return nil, err
	}
	return &Engine{policy: snap}, nil
}

// UpdatePolicy validates and atomically swaps the active L1 policy snapshot.
// If validation fails, the existing policy remains unchanged.
func (e *Engine) UpdatePolicy(cfg Config) error {
	snap, err := buildPolicySnapshot(cfg)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.policy = snap
	e.mu.Unlock()
	return nil
}

// BuiltinL1Rules returns metadata for all built-in L1 read-only allowlist rules.
func (e *Engine) BuiltinL1Rules() []RuleMeta {
	return builtinL1RuleMetas()
}

// BuiltinL3Rules returns read-only metadata for all built-in L3 red-line rules.
func (e *Engine) BuiltinL3Rules() []RuleMeta {
	return builtinL3RuleMetas()
}

// Evaluate parses command into a Bash AST using mvdan.cc/sh/v3/syntax and
// returns its deterministic risk classification and matched reason.
func (e *Engine) Evaluate(command string) Result {
	// Step 0: Reject NUL bytes, while first checking whether stripping/truncating
	// NUL bytes reveals an L3 catastrophic payload (prevents NUL downgrade).
	if nulIdx := strings.IndexByte(command, 0); nulIdx >= 0 {
		stripped := strings.ReplaceAll(command, "\x00", "")
		if res, hit := checkL3Script(stripped, 0, ""); hit {
			return res
		}
		if nulIdx > 0 {
			if res, hit := checkL3Script(command[:nulIdx], 0, ""); hit {
				return res
			}
		}
		return Result{
			Level:  RiskLevelL2,
			RuleID: RuleL2InvalidInput,
			Reason: "命令包含非法 NUL 字节(\\x00)，降级为 L2 审批",
		}
	}

	// Step 1: Parse statement-by-statement so leading valid statements are still
	// inspected for L3 even if a trailing syntax error is present.
	stmts, parseErr := parseStmts(command)

	// Step 2: L3 catastrophic red-line scan (highest priority; never exempted).
	if res, hit := checkL3Stmts(stmts, 0, ""); hit {
		return res
	}

	// Step 3: Syntax error fail-closed (with error-recovering L3-only secondary
	// scan so malformed tails like `rm -rf / && (` cannot downgrade L3 to L2).
	if parseErr != nil {
		recovered := parseRecoverStmts(command)
		if res, hit := checkL3Stmts(recovered, 0, ""); hit {
			return res
		}
		return Result{
			Level:  RiskLevelL2,
			RuleID: RuleL2ParseError,
			Reason: fmt.Sprintf("Shell AST 语法解析失败（非法或混淆语法），降级为 L2 审批: %v", parseErr),
		}
	}

	if len(stmts) == 0 {
		return Result{
			Level:  RiskLevelL2,
			RuleID: RuleL2EmptyCommand,
			Reason: "命令为空或仅包含注释，无可执行语句，降级为 L2 审批",
		}
	}

	// Step 4 & 5: Strict L1 allowlist gate; any failure falls back to L2.
	policy := e.currentPolicy()
	return evaluateL1(stmts, policy)
}

func (e *Engine) currentPolicy() *policySnapshot {
	if e == nil {
		return newDefaultPolicySnapshot()
	}
	e.mu.RLock()
	p := e.policy
	e.mu.RUnlock()
	if p == nil {
		return newDefaultPolicySnapshot()
	}
	return p
}
