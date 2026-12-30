package guard

import (
	"fmt"
	"strings"
	"sync"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
)

var (
	_ Evaluator         = (*Engine)(nil)
	_ AutoModeEvaluator = (*Engine)(nil)
)

// Engine is the deterministic, concurrency-safe Shell AST security risk engine.
// It evaluates commands strictly in the Three-Layer Defense Funnel order:
//
//	Layer 0: L3 catastrophic red lines, AST parse/NUL/truncation failures,
//	         l3 NoAuto hidden execution carriers, GTFOBins escape flags,
//	         sensitive credential/persistence targets, and local exfiltration flags
//	         (hard-blocked, NEVER enters Layer 2 LLM review)
//	Layer 1A: L1 read-only allowlist (strict AST + safe 2>&1 + bounded pipes +
//	          explicit `sudo -n` read-only unwrap + custom whitelist)
//	Layer 1B: Extended safe operational L2 allowlist (`smart_ops` tier ONLY)
//	Grey-Zone L2: Default approval fallback eligible for Layer 2 LLM review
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
//
// Transitional compatibility wrapper: defaults to AutoModeLevelSmartOps so
// existing callers and unit tests keep Layer 1B operational auto-approve
// semantics. Production Orchestrator callers MUST switch to
// EvaluateForAutoMode(command, level) in Lane B to enforce per-session tiers.
func (e *Engine) Evaluate(command string) Result {
	return e.EvaluateForAutoMode(command, AutoModeLevelSmartOps)
}

// EvaluateForAutoMode evaluates command under the given Smart Auto Mode tier
// (`smart_readonly` or `smart_ops`). Unknown or empty levels fail closed to
// `smart_readonly` (disabling Layer 1B static L2 fast-path).
func (e *Engine) EvaluateForAutoMode(command string, level string) Result {
	effectiveLevel := normalizeAutoModeLevel(level)

	ins := l3.Inspect(command)
	switch ins.Status {
	case l3.StatusBlockedL3:
		reason := nonEmptyReason(ins.Match.Reason, "命中 L3 绝对毁灭性红线，强制人工审批")
		return Result{
			Level:                  RiskLevelL3,
			RuleID:                 RuleID(ins.Match.RuleID),
			Reason:                 reason,
			MatchedCommand:         ins.Match.MatchedCommand,
			AutoApproveBlocked:     true,
			Layer0HardBlocked:      true,
			LLMReviewEligible:      false,
			AutoApproveBlockCode:   BlockCodeL3HardBlock,
			AutoApproveBlockReason: reason,
		}
	case l3.StatusAnalysisTruncated:
		reason := nonEmptyReason(ins.Match.Reason, "AST 静态分析超出安全边界，按 fail-closed 强制拦截")
		return Result{
			Level:                  RiskLevelL3,
			RuleID:                 RuleID(ins.Match.RuleID),
			Reason:                 reason,
			MatchedCommand:         ins.Match.MatchedCommand,
			AutoApproveBlocked:     true,
			Layer0HardBlocked:      true,
			LLMReviewEligible:      false,
			AutoApproveBlockCode:   BlockCodeAnalysisTruncated,
			AutoApproveBlockReason: reason,
		}
	case l3.StatusInvalidNUL:
		const reason = "命令包含非法 NUL 字节(\\x00)，降级为 L2 审批"
		return Result{
			Level:                  RiskLevelL2,
			RuleID:                 RuleL2InvalidInput,
			Reason:                 reason,
			AutoApproveBlocked:     true,
			Layer0HardBlocked:      true,
			LLMReviewEligible:      false,
			AutoApproveBlockCode:   BlockCodeInvalidNUL,
			AutoApproveBlockReason: reason,
		}
	case l3.StatusParseError:
		reason := fmt.Sprintf("Shell AST 语法解析失败（非法或混淆语法），降级为 L2 审批: %v", ins.ParseErr)
		return Result{
			Level:                  RiskLevelL2,
			RuleID:                 RuleL2ParseError,
			Reason:                 reason,
			AutoApproveBlocked:     true,
			Layer0HardBlocked:      true,
			LLMReviewEligible:      false,
			AutoApproveBlockCode:   BlockCodeASTParseError,
			AutoApproveBlockReason: reason,
		}
	}

	if len(ins.Stmts) == 0 {
		const reason = "命令为空或仅包含注释，无可执行语句，降级为 L2 审批"
		return Result{
			Level:                  RiskLevelL2,
			RuleID:                 RuleL2EmptyCommand,
			Reason:                 reason,
			AutoApproveBlocked:     true,
			Layer0HardBlocked:      true,
			LLMReviewEligible:      false,
			AutoApproveBlockCode:   BlockCodeEmptyCommand,
			AutoApproveBlockReason: reason,
		}
	}

	// Deterministic ASTSummary extracted once from the already-parsed AST so
	// downstream Layer 2 LLM reviewers never re-parse the raw command.
	summary := extractASTSummary(command, ins.Stmts)

	// Layer 0A: Built-in l3 NoAuto hidden execution carriers (dynamic command,
	// dynamic target, opaque shell pipe, inline interpreter).
	if ins.AutoApproveBlocked {
		code := mapL3NoAutoBlockCode(ins.AutoApproveMatch.RuleID)
		reason := nonEmptyReason(ins.AutoApproveMatch.Reason, "命中高危隐蔽执行载体，禁止自动放行")
		return Result{
			Level:                  RiskLevelL2,
			RuleID:                 RuleID(ins.AutoApproveMatch.RuleID),
			Reason:                 reason,
			MatchedCommand:         ins.AutoApproveMatch.MatchedCommand,
			AutoApproveBlocked:     true,
			Layer0HardBlocked:      true,
			LLMReviewEligible:      false,
			AutoApproveBlockCode:   code,
			AutoApproveBlockReason: reason,
			ASTSummary:             summary,
		}
	}

	// Layer 0B: Deterministic GTFOBins, sensitive credential/persistence targets,
	// and local file exfiltration / disk-write hard blocks.
	if blk, hit := checkLayer0(ins.Stmts); hit {
		reason := nonEmptyReason(blk.reason, "命中 Layer 0 安全硬拦截规则，禁止自动放行")
		return Result{
			Level:                  RiskLevelL2,
			RuleID:                 RuleL2Layer0HardBlock,
			Reason:                 reason,
			MatchedCommand:         blk.matched,
			AutoApproveBlocked:     true,
			Layer0HardBlocked:      true,
			LLMReviewEligible:      false,
			AutoApproveBlockCode:   blk.code,
			AutoApproveBlockReason: reason,
			ASTSummary:             summary,
		}
	}

	// Layer 1A: Strict L1 read-only allowlist gate (both tiers).
	policy := e.currentPolicy()
	res := evaluateL1(ins.Stmts, policy)
	if res.Level == RiskLevelL1 {
		res.ASTSummary = summary
		return res
	}

	// Layer 1B: Extended safe operational L2 allowlist (`smart_ops` tier ONLY).
	if effectiveLevel == AutoModeLevelSmartOps && canAutoApproveL2(ins.Stmts, policy) {
		res.AutoApproveBlocked = false
		res.Layer0HardBlocked = false
		res.LLMReviewEligible = false
		res.AutoApproveBlockCode = ""
		res.AutoApproveBlockReason = ""
		res.ASTSummary = summary
		return res
	}

	// M-02 Fail-Closed gate: if ASTSummary was truncated (too many commands,
	// arguments, argument bytes, or redirects), NEVER pass an incomplete summary
	// to the Layer 2 LLM reviewer; hard-block directly to manual approval.
	if summary != nil && summary.Truncated {
		const reason = "命令结构过长或包含过多参数/重定向，AST 摘要已截断，按安全原则强制转人工审批"
		return Result{
			Level:                  RiskLevelL2,
			RuleID:                 RuleL2Layer0HardBlock,
			Reason:                 reason,
			MatchedCommand:         res.MatchedCommand,
			AutoApproveBlocked:     true,
			Layer0HardBlocked:      true,
			LLMReviewEligible:      false,
			AutoApproveBlockCode:   BlockCodeASTSummaryTruncated,
			AutoApproveBlockReason: reason,
			ASTSummary:             summary,
		}
	}

	// Grey-zone L2: passed Layer 0 hard blocks and complete AST summary gate,
	// but missed static Layer 1A/1B. Static guard blocks direct auto-approve while
	// marking LLMReviewEligible=true so Lane B's bounded LLM reviewer can evaluate it.
	res.AutoApproveBlocked = true
	res.Layer0HardBlocked = false
	res.LLMReviewEligible = true
	res.AutoApproveBlockCode = BlockCodeNotInStaticAllowlist
	res.AutoApproveBlockReason = buildGreyZoneBlockReason(res.Reason, effectiveLevel)
	res.ASTSummary = summary
	return res
}

func normalizeAutoModeLevel(level string) string {
	switch strings.TrimSpace(level) {
	case AutoModeLevelSmartOps:
		return AutoModeLevelSmartOps
	default:
		return AutoModeLevelSmartReadonly
	}
}

func mapL3NoAutoBlockCode(ruleID l3.RuleID) string {
	switch ruleID {
	case l3.RuleNoAutoDynamicCommand:
		return BlockCodeNoAutoDynamicCommand
	case l3.RuleNoAutoDynamicTarget:
		return BlockCodeNoAutoDynamicTarget
	case l3.RuleNoAutoOpaqueShellPipe:
		return BlockCodeNoAutoOpaqueShellPipe
	case l3.RuleNoAutoInlineInterpreter:
		return BlockCodeNoAutoInlineInterp
	default:
		return BlockCodeNoAutoInlineInterp
	}
}

func nonEmptyReason(reason, fallback string) string {
	if strings.TrimSpace(reason) != "" {
		return reason
	}
	return fallback
}

func buildGreyZoneBlockReason(baseReason, level string) string {
	if strings.TrimSpace(baseReason) != "" {
		return baseReason
	}
	if level == AutoModeLevelSmartOps {
		return "命令未命中静态安全白名单，需人工审批或由智能审查评估"
	}
	return "命令未命中只读静态白名单，需人工审批或由智能只读审查评估"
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
