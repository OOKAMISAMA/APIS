package guard

import (
	"fmt"
	"sync"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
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
	src := l3.BuiltinRuleMetas()
	out := make([]RuleMeta, 0, len(src))
	for _, m := range src {
		out = append(out, RuleMeta{
			ID:           m.ID,
			Level:        RiskLevelL3,
			Command:      m.Command,
			Description:  m.Description,
			Configurable: false,
		})
	}
	return out
}

// Evaluate parses command into a Bash AST using mvdan.cc/sh/v3/syntax and
// returns its deterministic risk classification and matched reason.
func (e *Engine) Evaluate(command string) Result {
	ins := l3.Inspect(command)
	switch ins.Status {
	case l3.StatusBlockedL3, l3.StatusAnalysisTruncated:
		return Result{
			Level:              RiskLevelL3,
			RuleID:             RuleID(ins.Match.RuleID),
			Reason:             ins.Match.Reason,
			MatchedCommand:     ins.Match.MatchedCommand,
			AutoApproveBlocked: true,
		}
	case l3.StatusInvalidNUL:
		return Result{
			Level:              RiskLevelL2,
			RuleID:             RuleL2InvalidInput,
			Reason:             "命令包含非法 NUL 字节(\\x00)，降级为 L2 审批",
			AutoApproveBlocked: true,
		}
	case l3.StatusParseError:
		return Result{
			Level:              RiskLevelL2,
			RuleID:             RuleL2ParseError,
			Reason:             fmt.Sprintf("Shell AST 语法解析失败（非法或混淆语法），降级为 L2 审批: %v", ins.ParseErr),
			AutoApproveBlocked: true,
		}
	}

	if len(ins.Stmts) == 0 {
		return Result{
			Level:              RiskLevelL2,
			RuleID:             RuleL2EmptyCommand,
			Reason:             "命令为空或仅包含注释，无可执行语句，降级为 L2 审批",
			AutoApproveBlocked: true,
		}
	}

	// Step 4 & 5: Strict L1 allowlist gate; any failure falls back to L2.
	policy := e.currentPolicy()
	res := evaluateL1(ins.Stmts, policy)
	if res.Level == RiskLevelL1 {
		if ins.AutoApproveBlocked {
			// Fail closed: any command carrying a no-auto-approve hazard can
			// never be L1 and can never be auto-approved during auto_mode_until.
			res = Result{
				Level:              RiskLevelL2,
				RuleID:             RuleID(ins.AutoApproveMatch.RuleID),
				Reason:             ins.AutoApproveMatch.Reason,
				MatchedCommand:     ins.AutoApproveMatch.MatchedCommand,
				AutoApproveBlocked: true,
			}
		}
		return res
	}

	// Step 6: Strict Positive Allowlist auto-mode policy for L2 commands.
	// Every L2 command defaults to AutoApproveBlocked=true unless it carries
	// no L3/L1 hazard AND matches the explicitly validated operational L2
	// positive allowlist (canAutoApproveL2).
	if ins.AutoApproveBlocked {
		if ins.AutoApproveMatch.Reason != "" {
			res.RuleID = RuleID(ins.AutoApproveMatch.RuleID)
			res.Reason = ins.AutoApproveMatch.Reason
			if ins.AutoApproveMatch.MatchedCommand != "" {
				res.MatchedCommand = ins.AutoApproveMatch.MatchedCommand
			}
		}
		res.AutoApproveBlocked = true
		return res
	}
	if !res.AutoApproveBlocked && !canAutoApproveL2(ins.Stmts) {
		res.AutoApproveBlocked = true
	}
	return res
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
