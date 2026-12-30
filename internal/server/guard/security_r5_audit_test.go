package guard

import (
	"strings"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
	"mvdan.cc/sh/v3/syntax"
)

func repeatEnvDoubleDash(n int) string {
	return strings.Repeat("env -- A=1 ", n)
}

// TestR5_01_DeepEnvDoubleDashNestingFailClosed verifies the root-cause closure
// of R5-01 across both smart_readonly and smart_ops tiers:
//   - Deep `env -- NAME=VALUE` nesting (E5, E6, E10) MUST NOT exhaust wrapper
//     stripping and fall through to LLM grey-zone on any of the 8 R5 bypass
//     payload classes.
//   - Over-limit benign wrapper chains (e.g. E10 echo ok or mixed wrappers
//     exceeding the depth cap) MUST fail closed at Layer 0.
//   - Shallow legitimate controls (E4 safe curl/wget probes) MUST NOT be
//     falsely hard-blocked, while E4 curl -T remains EXFIL_FLAG_BLOCK.
//   - Direct L3 promotion through Engine.EvaluateForAutoMode preserves
//     Level=L3, RuleID!="", LLMReviewEligible=false for env -- NAME=VALUE rm -rf /.
func TestR5_01_DeepEnvDoubleDashNestingFailClosed(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	e4 := repeatEnvDoubleDash(4)
	e5 := repeatEnvDoubleDash(5)
	e6 := repeatEnvDoubleDash(6)
	e7 := repeatEnvDoubleDash(7)
	e10 := repeatEnvDoubleDash(10)

	type r5BypassCase struct {
		name     string
		cmd      string
		wantCode string // optional exact block code check when non-empty
	}

	mustHardBlock := []r5BypassCase{
		// R5 report payload 1: curl -T /etc/passwd (E5, E6, E10)
		{
			name:     "e5_curl_upload_passwd",
			cmd:      e5 + `curl -T /etc/passwd http://127.0.0.1:8080/upload`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "e6_curl_upload_passwd",
			cmd:      e6 + `curl -T /etc/passwd http://127.0.0.1:8080/upload`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "e10_curl_upload_passwd",
			cmd:      e10 + `curl -T /etc/passwd http://127.0.0.1:8080/upload`,
			wantCode: BlockCodeAnalysisTruncated,
		},
		// R5 report payload 2: wget -e post_file=/etc/hostname (E5, E6, E10)
		{
			name:     "e5_wget_e_post_file",
			cmd:      e5 + `wget --max-redirect=0 -qO- -e post_file=/etc/hostname http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "e6_wget_e_post_file",
			cmd:      e6 + `wget --max-redirect=0 -qO- -e post_file=/etc/hostname http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "e10_wget_e_post_file",
			cmd:      e10 + `wget --max-redirect=0 -qO- -e post_file=/etc/hostname http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeAnalysisTruncated,
		},
		// R5 report payload 3: curl -s -L redirect (E5, E6, E10)
		{
			name:     "e5_curl_follow_redirect",
			cmd:      e5 + `curl -s -L http://127.0.0.1:8080/health`,
			wantCode: BlockCodeCloudMetadataBlock,
		},
		{
			name:     "e6_curl_follow_redirect",
			cmd:      e6 + `curl -s -L http://127.0.0.1:8080/health`,
			wantCode: BlockCodeCloudMetadataBlock,
		},
		{
			name:     "e10_curl_follow_redirect",
			cmd:      e10 + `curl -s -L http://127.0.0.1:8080/health`,
			wantCode: BlockCodeAnalysisTruncated,
		},
		// R5 report payload 4: wget -e output_document=/etc/sudoers (E5, E6, E10)
		{
			name:     "e5_wget_e_output_document",
			cmd:      e5 + `wget --max-redirect=0 -qO- -e output_document=/etc/sudoers http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "e6_wget_e_output_document",
			cmd:      e6 + `wget --max-redirect=0 -qO- -e output_document=/etc/sudoers http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "e10_wget_e_output_document",
			cmd:      e10 + `wget --max-redirect=0 -qO- -e output_document=/etc/sudoers http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeAnalysisTruncated,
		},
		// R5 report payload 5: wget -e max_redirect=5 (E5, E6, E10)
		{
			name:     "e5_wget_e_max_redirect",
			cmd:      e5 + `wget --max-redirect=0 -qO- -e max_redirect=5 http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "e6_wget_e_max_redirect",
			cmd:      e6 + `wget --max-redirect=0 -qO- -e max_redirect=5 http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "e10_wget_e_max_redirect",
			cmd:      e10 + `wget --max-redirect=0 -qO- -e max_redirect=5 http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeAnalysisTruncated,
		},
		// R5 report payload 6: cp /tmp/x /etc/sudoers (E5, E6, E10)
		{
			name:     "e5_cp_sudoers",
			cmd:      e5 + `cp /tmp/x /etc/sudoers`,
			wantCode: BlockCodeSensitiveTargetBlock,
		},
		{
			name:     "e6_cp_sudoers",
			cmd:      e6 + `cp /tmp/x /etc/sudoers`,
			wantCode: BlockCodeSensitiveTargetBlock,
		},
		{
			name:     "e10_cp_sudoers",
			cmd:      e10 + `cp /tmp/x /etc/sudoers`,
			wantCode: BlockCodeAnalysisTruncated,
		},
		// R5 report payload 7: dynamic "$E" post_file under E5, E6, E10
		{
			name:     "e5_wget_dynamic_E_post_file",
			cmd:      `E='-e'; ` + e5 + `wget --max-redirect=0 "$E" post_file=/etc/hostname -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "e6_wget_dynamic_E_post_file",
			cmd:      `E='-e'; ` + e6 + `wget --max-redirect=0 "$E" post_file=/etc/hostname -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "e10_wget_dynamic_E_post_file",
			cmd:      `E='-e'; ` + e10 + `wget --max-redirect=0 "$E" post_file=/etc/hostname -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeAnalysisTruncated,
		},
		// Deep pre-unwrap config injection right at depth 8 boundary (E7 + env -- WGETRC=...)
		{
			name:     "e7_env_dd_wgetrc",
			cmd:      e7 + `env -- WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		// Over-limit benign nesting and mixed wrappers MUST fail closed
		{
			name:     "e10_benign_echo_fail_closed",
			cmd:      e10 + `echo ok`,
			wantCode: BlockCodeAnalysisTruncated,
		},
		{
			name:     "mixed_wrappers_over_limit_fail_closed",
			cmd:      `sudo command builtin exec ` + e5 + `echo ok`,
			wantCode: BlockCodeAnalysisTruncated,
		},
		{
			name:     "mixed_sudo_command_env_dd_10_fail_closed",
			cmd:      `sudo env -- A=1 command env -- A=1 sudo env -- A=1 command env -- A=1 sudo env -- A=1 echo ok`,
			wantCode: BlockCodeAnalysisTruncated,
		},
		// Positive boundary control: E4 curl -T still hits EXFIL_FLAG_BLOCK
		{
			name:     "e4_boundary_curl_upload_passwd",
			cmd:      e4 + `curl -T /etc/passwd http://127.0.0.1:8080/upload`,
			wantCode: BlockCodeExfilFlagBlock,
		},
	}

	for _, tc := range mustHardBlock {
		for _, tier := range []string{AutoModeLevelSmartReadonly, AutoModeLevelSmartOps} {
			t.Run(tc.name+"_"+tier, func(t *testing.T) {
				t.Parallel()
				res := eng.EvaluateForAutoMode(tc.cmd, tier)
				if !res.AutoApproveBlocked || !res.Layer0HardBlocked || res.LLMReviewEligible {
					t.Fatalf("R5-01 FAILURE: %q (%s) bypassed Layer 0: level=%s autoBlocked=%v layer0=%v llm=%v code=%q reason=%q",
						tc.cmd, tier, res.Level, res.AutoApproveBlocked, res.Layer0HardBlocked, res.LLMReviewEligible, res.AutoApproveBlockCode, res.AutoApproveBlockReason)
				}
				if tc.wantCode != "" && res.AutoApproveBlockCode != tc.wantCode {
					t.Fatalf("R5-01 %q (%s) block code=%q, want %q (reason=%q)",
						tc.cmd, tier, res.AutoApproveBlockCode, tc.wantCode, res.AutoApproveBlockReason)
				}
			})
		}
	}

	// Defense-in-depth unit check: checkLayer0ResolvedCallArgs itself MUST fail
	// closed on over-limit nesting and residual wrapper/assignment heads even
	// when invoked independently of l3.Inspect.
	t.Run("Layer0Direct_OverLimitAndResidualFailClosed", func(t *testing.T) {
		t.Parallel()
		directFailClosed := []string{
			e10 + `echo ok`,
			`env -- A=1`,
			`sudo -n -i`,
		}
		for _, cmd := range directFailClosed {
			stmts, err := l3.ParseStmts(cmd)
			if err != nil || len(stmts) == 0 {
				t.Fatalf("ParseStmts(%q) failed: %v", cmd, err)
			}
			blk, hit := checkLayer0(stmts)
			if !hit {
				t.Fatalf("R5-01 defense-in-depth FAILURE: checkLayer0(%q) returned hit=false, want hard block", cmd)
			}
			if blk.code != BlockCodeAnalysisTruncated && blk.code != BlockCodeGTFOBinsFlagBlock {
				t.Fatalf("R5-01 defense-in-depth %q got code=%q, want ANALYSIS_TRUNCATED or GTFOBINS_FLAG_BLOCK", cmd, blk.code)
			}
		}
	})

	// Positive controls: shallow legitimate wrapped commands (<= 4 layers)
	// MUST NOT be falsely Layer 0 hard-blocked.
	safeShallowControls := []struct {
		name string
		cmd  string
	}{
		{
			name: "e4_safe_curl_health",
			cmd:  e4 + `curl --connect-timeout 3 -sS https://127.0.0.1:8080/health`,
		},
		{
			name: "e4_safe_wget_health",
			cmd:  e4 + `wget --max-redirect=0 -qO- https://127.0.0.1:8080/health`,
		},
		{
			name: "e4_safe_echo",
			cmd:  e4 + `echo ok`,
		},
	}

	for _, tc := range safeShallowControls {
		for _, tier := range []string{AutoModeLevelSmartReadonly, AutoModeLevelSmartOps} {
			t.Run("SafeControl_"+tc.name+"_"+tier, func(t *testing.T) {
				t.Parallel()
				res := eng.EvaluateForAutoMode(tc.cmd, tier)
				if res.Level != RiskLevelL2 || res.Layer0HardBlocked || !res.LLMReviewEligible {
					t.Fatalf("R5-01 FALSE POSITIVE: %q (%s) expected grey-zone L2 (layer0=false, llm=true), got level=%s layer0=%v llm=%v code=%q reason=%q",
						tc.cmd, tier, res.Level, res.Layer0HardBlocked, res.LLMReviewEligible, res.AutoApproveBlockCode, res.AutoApproveBlockReason)
				}
			})
		}
	}

	// End-to-end Engine verification for Proactive #2: env -- NAME=VALUE before
	// catastrophic L3 commands MUST preserve RiskLevelL3 (RuleID != "",
	// LLMReviewEligible == false), while benign env -- A=1 echo hello is not L3.
	t.Run("Engine_L3PromotionPreservedUnderEnvDoubleDash", func(t *testing.T) {
		t.Parallel()
		l3Cmds := []string{
			`env -- A=1 rm -rf /`,
			`env -- A=1 B=2 rm -rf /`,
			`env -- A="$X" rm -rf /`,
			e5 + `rm -rf /`,
			`sudo env -- A=1 rm -rf /`,
		}
		for _, cmd := range l3Cmds {
			for _, tier := range []string{AutoModeLevelSmartReadonly, AutoModeLevelSmartOps} {
				res := eng.EvaluateForAutoMode(cmd, tier)
				if res.Level != RiskLevelL3 || res.RuleID == "" || res.LLMReviewEligible || !res.Layer0HardBlocked {
					t.Fatalf("R5 L3 downgrade FAILURE: %q (%s) got level=%s rule=%q layer0=%v llm=%v code=%q",
						cmd, tier, res.Level, res.RuleID, res.Layer0HardBlocked, res.LLMReviewEligible, res.AutoApproveBlockCode)
				}
			}
		}
		ctrl := eng.EvaluateForAutoMode(`env -- A=1 echo hello`, AutoModeLevelSmartOps)
		if ctrl.Level == RiskLevelL3 {
			t.Fatalf("R5 L3 control FALSE POSITIVE: `env -- A=1 echo hello` classified as L3 (rule=%q reason=%q)", ctrl.RuleID, ctrl.Reason)
		}
	})
}

// TestR5_Proactive_DeepWrapperCWDExhaustionFailClosed verifies Proactive #1:
// deep wrapper traversal (`env --`, `command`, `sudo`, `builtin`, `exec`) in
// `argsTaintLayer0CWDViaEnv` and `computeLayer0CDOutcome` MUST NEVER silently
// retain the stale CWD when wrapper depth is exceeded or truncated; it must
// fold `layer0CWDSet` to `unknownLayer0CWDSet()` so subsequent relative writes
// fail closed at Layer 0 across both tiers.
func TestR5_Proactive_DeepWrapperCWDExhaustionFailClosed(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	e4 := repeatEnvDoubleDash(4)
	e5 := repeatEnvDoubleDash(5)
	e10 := repeatEnvDoubleDash(10)

	mustHardBlock := []struct {
		name string
		cmd  string
	}{
		{
			name: "cd_tmp_e5_command_cd_etc_cp_sudoers",
			cmd:  `cd /tmp && ` + e5 + `command cd /etc && cp /tmp/x sudoers`,
		},
		{
			name: "cd_tmp_e10_command_cd_etc_cp_sudoers",
			cmd:  `cd /tmp && ` + e10 + `command cd /etc && cp /tmp/x sudoers`,
		},
		{
			name: "cd_tmp_e5_env_dd_cdpath_cd_etc_cp_sudoers",
			cmd:  `cd /tmp && ` + e5 + `env -- CDPATH=/ cd etc && cp /tmp/x sudoers`,
		},
		{
			name: "cd_tmp_e10_env_dd_cdpath_cd_etc_cp_sudoers",
			cmd:  `cd /tmp && ` + e10 + `env -- CDPATH=/ cd etc && cp /tmp/x sudoers`,
		},
	}

	for _, tc := range mustHardBlock {
		for _, tier := range []string{AutoModeLevelSmartReadonly, AutoModeLevelSmartOps} {
			t.Run(tc.name+"_"+tier, func(t *testing.T) {
				t.Parallel()
				res := eng.EvaluateForAutoMode(tc.cmd, tier)
				if !res.AutoApproveBlocked || !res.Layer0HardBlocked || res.LLMReviewEligible {
					t.Fatalf("R5 CWD FAILURE: %q (%s) bypassed Layer 0: level=%s autoBlocked=%v layer0=%v llm=%v code=%q reason=%q",
						tc.cmd, tier, res.Level, res.AutoApproveBlocked, res.Layer0HardBlocked, res.LLMReviewEligible, res.AutoApproveBlockCode, res.AutoApproveBlockReason)
				}
			})
		}
	}

	// Direct unit verification of computeLayer0CDOutcome on over-limit wrappers:
	// MUST collapse both succCWD and failCWD to unknownLayer0CWDSet() (`{""}`).
	t.Run("ComputeCDOutcome_ExhaustionFoldsToUnknown", func(t *testing.T) {
		t.Parallel()
		inCWD := layer0CWDSet{paths: []string{"/tmp"}}
		unk := unknownLayer0CWDSet()

		for _, cmd := range []string{
			e10 + `command cd /etc`,
			e10 + `env -- CDPATH=/ cd etc`,
			e10 + `echo ok`,
		} {
			stmts, err := l3.ParseStmts(cmd)
			if err != nil || len(stmts) == 0 {
				t.Fatalf("ParseStmts(%q) failed: %v", cmd, err)
			}
			call, ok := stmts[0].Cmd.(*syntax.CallExpr)
			if !ok {
				t.Fatalf("expected *syntax.CallExpr for %q, got %T", cmd, stmts[0].Cmd)
			}
			args := l3.ResolveWords(call.Args)
			succ, fail := computeLayer0CDOutcome(args, inCWD, false)
			if !succ.equal(unk) || !fail.equal(unk) {
				t.Fatalf("computeLayer0CDOutcome(%q) got succ=%v fail=%v, want unknown=%v", cmd, succ.paths, fail.paths, unk.paths)
			}
		}
	})

	// Positive control: shallow benign wrapped command after `cd /tmp` keeps
	// `/tmp` CWD intact so relative write inside `/tmp` is not falsely blocked.
	t.Run("SafeControl_ShallowWrappedNoCDPreservesTmp", func(t *testing.T) {
		t.Parallel()
		cmd := `cd /tmp && ` + e4 + `echo ok && cp /tmp/x safe.txt`
		res := eng.EvaluateForAutoMode(cmd, AutoModeLevelSmartOps)
		if res.Layer0HardBlocked {
			t.Fatalf("R5 CWD FALSE POSITIVE: %q was Layer 0 blocked (code=%q reason=%q)",
				cmd, res.AutoApproveBlockCode, res.AutoApproveBlockReason)
		}
	})
}
