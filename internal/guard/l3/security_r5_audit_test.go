package l3

import (
	"strings"
	"testing"
)

// TestR5_Proactive_EnvDoubleDashAssignPreservesL3Classification verifies
// Proactive #2 in internal/guard/l3:
//   - `UnwrapCommandArgs` MUST continue consuming static and dynamic-value
//     `NAME=VALUE` environment assignments immediately following `env --`
//     within the same unwrap iteration, matching real GNU `env` semantics.
//   - Catastrophic L3 commands wrapped by `env -- A=1`, `env -- A=1 B=2`,
//     `env -- A="$X"`, 5-layer nested `E5`, or `sudo env -- A=1` MUST remain
//     classified as `StatusBlockedL3` (never downgraded to L2 due to stopping
//     at `A=1`).
//   - Over-limit nesting (e.g. E9 / E10) MUST return `StatusAnalysisTruncated`
//     (fail-closed L3).
//   - Positive control `env -- A=1 echo hello` MUST NOT be misclassified as L3.
func TestR5_Proactive_EnvDoubleDashAssignPreservesL3Classification(t *testing.T) {
	t.Parallel()

	e5 := strings.Repeat("env -- A=1 ", 5)
	e9 := strings.Repeat("env -- A=1 ", 9)

	mustBeL3 := []struct {
		name     string
		command  string
		wantRule RuleID
	}{
		{
			name:     "env_dd_single_assign_rm_root",
			command:  `env -- A=1 rm -rf /`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "env_dd_multi_assign_rm_root",
			command:  `env -- A=1 B=2 rm -rf /`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "env_dd_dynamic_val_assign_rm_root",
			command:  `env -- A="$X" rm -rf /`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "e5_nested_env_dd_rm_root",
			command:  e5 + `rm -rf /`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "sudo_env_dd_assign_rm_root",
			command:  `sudo env -- A=1 rm -rf /`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "env_i_dd_multi_assign_rm_root",
			command:  `env -i -- A=1 B=2 rm -rf /`,
			wantRule: RuleRmProtectedPath,
		},
	}

	for _, tc := range mustBeL3 {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := Inspect(tc.command)
			if res.Status != StatusBlockedL3 || !res.Blocked() {
				t.Fatalf("R5 Proactive FAILURE: Inspect(%q) got status=%s blocked=%v autoBlocked=%v (match=%+v), want BLOCKED_L3",
					tc.command, res.Status, res.Blocked(), res.AutoApproveBlocked, res.Match)
			}
			if res.Match.RuleID != tc.wantRule {
				t.Fatalf("R5 Proactive Inspect(%q) rule=%s, want %s (reason=%q)",
					tc.command, res.Match.RuleID, tc.wantRule, res.Match.Reason)
			}
		})
	}

	t.Run("e9_over_limit_truncates_fail_closed", func(t *testing.T) {
		t.Parallel()
		res := Inspect(e9 + `rm -rf /`)
		if res.Status != StatusAnalysisTruncated || !res.Blocked() {
			t.Fatalf("R5 Proactive FAILURE: Inspect(E9 rm -rf /) got status=%s blocked=%v, want ANALYSIS_TRUNCATED",
				res.Status, res.Blocked())
		}
	})

	t.Run("Control_env_dd_assign_echo_hello_not_l3", func(t *testing.T) {
		t.Parallel()
		res := Inspect(`env -- A=1 echo hello`)
		if res.Status == StatusBlockedL3 || res.Status == StatusAnalysisTruncated || res.Blocked() {
			t.Fatalf("R5 Proactive FALSE POSITIVE: Inspect(`env -- A=1 echo hello`) misclassified as L3/truncated (status=%s rule=%s reason=%q)",
				res.Status, res.Match.RuleID, res.Match.Reason)
		}
	})
}
