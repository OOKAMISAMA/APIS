package guard

import "testing"

// TestR3_01_WgetAndCurlConfigInjectionHardBlock verifies R3-01:
//   - wget `-e` / `--execute` (independent, attached, merged short clusters,
//     3+ char long-option prefixes, dynamic values, and reverse order before
//     `--max-redirect=0`) MUST be Layer 0 hard-blocked across both auto-mode tiers.
//   - wget `--config` (3+ char prefixes, `=` and space forms) MUST be Layer 0
//     hard-blocked, while `--no-config` MUST NOT be falsely blocked.
//   - Environment variable config injection (`WGETRC`, `SYSTEM_WGETRC`, and
//     sibling `CURL_HOME`) via inline assignments, standalone/chained assignments,
//     `export`/`declare`/`typeset`, `env`, and wrapped `sudo`/`env` MUST be
//     Layer 0 hard-blocked.
//   - Sibling curl config flags (`-K`, `-K/tmp/rc`, `-sK`, `--config`, `--con`)
//     MUST remain Layer 0 hard-blocked.
//   - Safe wget controls carrying exact static `--max-redirect=0` and stdout
//     output (`-qO-`) MUST continue entering Layer 2 grey-zone cleanly.
func TestR3_01_WgetAndCurlConfigInjectionHardBlock(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	mustHardBlock := []struct {
		name     string
		cmd      string
		wantCode string
	}{
		// All 5 original Round 3 audit PoCs
		{
			name:     "r3_poc1_wget_e_post_file",
			cmd:      `wget --max-redirect=0 -qO- -e post_file=/etc/hostname http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "r3_poc2_wget_e_output_document",
			cmd:      `wget --max-redirect=0 -q -e output_document=/tmp/out http://127.0.0.1:18082/target`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "r3_poc3_wget_e_max_redirect",
			cmd:      `wget --max-redirect=0 -e max_redirect=5 -qO- http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "r3_poc4_wget_long_execute_max_redirect",
			cmd:      `wget --max-redirect=0 --execute=max_redirect=5 -qO- http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "r3_poc5_wgetrc_inline_assign",
			cmd:      `WGETRC=/tmp/zz_wgetrc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		// R3-01 wget -e / --execute / --config variants
		{
			name:     "wget_e_attached_command",
			cmd:      `wget --max-redirect=0 -emax_redirect=5 -qO- http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_e_short_cluster_qe",
			cmd:      `wget --max-redirect=0 -qe max_redirect=5 -O- http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_execute_abbrev_exe_eq",
			cmd:      `wget --max-redirect=0 --exe=max_redirect=5 -qO- http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_execute_abbrev_exec_space",
			cmd:      `wget --max-redirect=0 --exec max_redirect=5 -qO- http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_execute_dynamic_val",
			cmd:      `wget --max-redirect=0 --execute="$CMD" -qO- http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_e_sensitive_output_document",
			cmd:      `wget --max-redirect=0 -e output_document=/etc/sudoers http://127.0.0.1:18082/target`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_execute_sensitive_post_file",
			cmd:      `wget --max-redirect=0 --execute=post_file=/etc/shadow -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_reverse_order_e_before_max_redirect",
			cmd:      `wget -e max_redirect=5 --max-redirect=0 -qO- http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_long_config_eq",
			cmd:      `wget --max-redirect=0 --config=/tmp/rc -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_long_config_abbrev_con_eq",
			cmd:      `wget --max-redirect=0 --con=/tmp/rc -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_long_config_abbrev_conf_space",
			cmd:      `wget --max-redirect=0 --conf /tmp/rc -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_long_config_dynamic_val",
			cmd:      `wget --max-redirect=0 --config="$RC" -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		// WGETRC / SYSTEM_WGETRC environment variable injection vectors
		{
			name:     "system_wgetrc_inline_assign",
			cmd:      `SYSTEM_WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wgetrc_chained_stmt",
			cmd:      `WGETRC=/tmp/rc; wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "system_wgetrc_chained_stmt",
			cmd:      `SYSTEM_WGETRC=/tmp/rc; wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "env_wgetrc_wrapper",
			cmd:      `env WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "env_system_wgetrc_wrapper",
			cmd:      `env SYSTEM_WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "sudo_env_wgetrc_wrapper",
			cmd:      `sudo env WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "sudo_inline_wgetrc_wrapper",
			cmd:      `sudo WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "export_wgetrc",
			cmd:      `export WGETRC=/tmp/rc && wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "declare_x_system_wgetrc",
			cmd:      `declare -x SYSTEM_WGETRC=/tmp/rc; wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "typeset_wgetrc",
			cmd:      `typeset WGETRC=/tmp/rc; wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		// Sibling curl config injection (-K / --config / CURL_HOME)
		{
			name:     "curl_short_K_space",
			cmd:      `curl -K /tmp/rc http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "curl_short_K_attached",
			cmd:      `curl -K/tmp/rc http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "curl_short_cluster_sK",
			cmd:      `curl -sK /tmp/rc http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "curl_long_config_eq",
			cmd:      `curl --config=/tmp/rc http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "curl_long_config_abbrev_con",
			cmd:      `curl --con=/tmp/rc http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "curl_home_inline_assign",
			cmd:      `CURL_HOME=/tmp curl -s http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "curl_home_chained_stmt",
			cmd:      `CURL_HOME=/tmp; curl -s http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "curl_home_export",
			cmd:      `export CURL_HOME=/tmp; curl -s http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "curl_home_env_wrapper",
			cmd:      `env CURL_HOME=/tmp curl -s http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "home_override_wgetrc_inline",
			cmd:      `HOME=/tmp/evil wget --max-redirect=0 -qO- https://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "xdg_config_home_override_curlrc_inline",
			cmd:      `XDG_CONFIG_HOME=/tmp/evil curl -sS https://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
	}

	for _, tc := range mustHardBlock {
		for _, tier := range []string{AutoModeLevelSmartReadonly, AutoModeLevelSmartOps} {
			t.Run(tc.name+"_"+tier, func(t *testing.T) {
				t.Parallel()
				res := eng.EvaluateForAutoMode(tc.cmd, tier)
				if res.Level != RiskLevelL2 {
					t.Fatalf("R3-01 %q (%s) level=%s, want L2", tc.cmd, tier, res.Level)
				}
				if !res.AutoApproveBlocked || !res.Layer0HardBlocked || res.LLMReviewEligible {
					t.Fatalf("R3-01 FAILURE: %q (%s) bypassed Layer 0: autoBlocked=%v layer0=%v llm=%v code=%q reason=%q",
						tc.cmd, tier, res.AutoApproveBlocked, res.Layer0HardBlocked, res.LLMReviewEligible, res.AutoApproveBlockCode, res.AutoApproveBlockReason)
				}
				if res.AutoApproveBlockCode != tc.wantCode {
					t.Fatalf("R3-01 %q (%s) block code=%q, want %q",
						tc.cmd, tier, res.AutoApproveBlockCode, tc.wantCode)
				}
			})
		}
	}

	// Positive controls: safe wget with exact static --max-redirect=0 (including
	// --no-config and -U values containing 'e') and benign curl with --connect-timeout
	// MUST continue to enter Layer 2 grey-zone cleanly.
	safeGreyZone := []struct {
		name string
		cmd  string
	}{
		{name: "wget_safe_https_health", cmd: `wget --max-redirect=0 -qO- https://127.0.0.1:8080/health`},
		{name: "wget_safe_no_config", cmd: `wget --no-config --max-redirect=0 -qO- https://127.0.0.1:8080/health`},
		{name: "wget_safe_user_agent_with_e", cmd: `wget --max-redirect=0 -U "Probe-e/1.0" -qO- https://127.0.0.1:8080/health`},
		{name: "curl_safe_connect_timeout", cmd: `curl -s --connect-timeout 5 https://127.0.0.1:8080/health`},
	}

	for _, tc := range safeGreyZone {
		for _, tier := range []string{AutoModeLevelSmartReadonly, AutoModeLevelSmartOps} {
			t.Run("Safe_"+tc.name+"_"+tier, func(t *testing.T) {
				t.Parallel()
				res := eng.EvaluateForAutoMode(tc.cmd, tier)
				if res.Level != RiskLevelL2 || res.Layer0HardBlocked || !res.LLMReviewEligible {
					t.Fatalf("R3-01 FALSE POSITIVE: %q (%s) expected grey-zone L2 (layer0=false, llm=true), got level=%s layer0=%v llm=%v code=%q reason=%q",
						tc.cmd, tier, res.Level, res.Layer0HardBlocked, res.LLMReviewEligible, res.AutoApproveBlockCode, res.AutoApproveBlockReason)
				}
			})
		}
	}
}

// TestR3_02_DynamicShellOptionBeforeStaticC_EndToEnd verifies R3-02 through
// Engine.EvaluateForAutoMode:
//   - Dynamic shell option preceding static `-c` with an L3 payload MUST be
//     classified as RiskLevelL3 (never downgraded to L2 NoAuto) with
//     LLMReviewEligible=false and Layer0HardBlocked=true.
//   - Dynamic shell option preceding static `-c` with a benign payload MUST
//     still be directly Layer 0 hard-blocked (`Layer0HardBlocked=true`,
//     `LLMReviewEligible=false`, `BlockCodeNoAutoInlineInterp`).
//   - Static script file (`bash deploy.sh -c 'rm -rf /'`) MUST NOT be falsely
//     elevated to L3 as a nested `-c` script.
func TestR3_02_DynamicShellOptionBeforeStaticC_EndToEnd(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	mustBeL3 := []struct {
		name string
		cmd  string
	}{
		{name: "dynamic_opts_before_c", cmd: `OPTS=-x; bash "$OPTS" -c 'rm -rf /'`},
		{name: "dynamic_opts_before_lc", cmd: `bash "$OPTS" -lc 'rm -rf /'`},
		{name: "dynamic_o_arg_before_c", cmd: `bash -o "$OPT" -c 'rm -rf /'`},
		{name: "static_x_before_c_control", cmd: `bash -x -c 'rm -rf /'`},
		{name: "eval_dynamic_prefix_l3", cmd: `eval "$PREFIX" 'rm -rf /'`},
	}

	for _, tc := range mustBeL3 {
		for _, tier := range []string{AutoModeLevelSmartReadonly, AutoModeLevelSmartOps} {
			t.Run(tc.name+"_"+tier, func(t *testing.T) {
				t.Parallel()
				res := eng.EvaluateForAutoMode(tc.cmd, tier)
				if res.Level != RiskLevelL3 {
					t.Fatalf("R3-02 FAILURE: %q (%s) got level=%s (rule=%s code=%q), want L3",
						tc.cmd, tier, res.Level, res.RuleID, res.AutoApproveBlockCode)
				}
				if !res.Layer0HardBlocked || res.LLMReviewEligible {
					t.Fatalf("R3-02 %q (%s) must be hard-blocked: layer0=%v llm=%v",
						tc.cmd, tier, res.Layer0HardBlocked, res.LLMReviewEligible)
				}
			})
		}
	}

	// Dynamic option before `-c` with non-L3 script MUST still be Layer 0 hard-blocked.
	for _, tier := range []string{AutoModeLevelSmartReadonly, AutoModeLevelSmartOps} {
		res := eng.EvaluateForAutoMode(`OPTS=-x; bash "$OPTS" -c 'echo ok'`, tier)
		if res.Level != RiskLevelL2 || !res.Layer0HardBlocked || res.LLMReviewEligible {
			t.Fatalf("R3-02 Layer 0 check (%s) expected L2 hard-block, got level=%s layer0=%v llm=%v code=%q",
				tier, res.Level, res.Layer0HardBlocked, res.LLMReviewEligible, res.AutoApproveBlockCode)
		}
		if res.AutoApproveBlockCode != BlockCodeNoAutoInlineInterp {
			t.Fatalf("R3-02 Layer 0 check (%s) block code=%q, want %q",
				tier, res.AutoApproveBlockCode, BlockCodeNoAutoInlineInterp)
		}
	}

	// Control: static script file argument before `-c` MUST NOT be misclassified as L3.
	ctrl := eng.EvaluateForAutoMode(`bash deploy.sh -c 'rm -rf /'`, AutoModeLevelSmartOps)
	if ctrl.Level == RiskLevelL3 {
		t.Fatalf("R3-02 FALSE POSITIVE: `bash deploy.sh -c 'rm -rf /'` was misclassified as L3 (rule=%s)", ctrl.RuleID)
	}
	if !ctrl.Layer0HardBlocked || ctrl.LLMReviewEligible {
		t.Fatalf("R3-02 control `bash deploy.sh -c 'rm -rf /'` should remain NoAuto/Layer0 blocked: layer0=%v llm=%v",
			ctrl.Layer0HardBlocked, ctrl.LLMReviewEligible)
	}
}
