package guard

import "testing"

// TestR4_01_EnvDoubleDashAndSplitStringHardBlock verifies R4-01 Entry A:
//   - `env --` MUST continue scanning NAME=VALUE assignments after `--` until
//     the first non-assignment command word, catching all 5 config-injection
//     environment variables (`WGETRC`, `SYSTEM_WGETRC`, `CURL_HOME`, `HOME`,
//     `XDG_CONFIG_HOME`) with `BlockCodeExfilFlagBlock` across both tiers.
//   - Nested wrapper combinations (`sudo env --`, `command env --`,
//     `builtin env --`, `exec env --`, `env -i --`, `env -u X --`) and residual
//     post-`--` benign assignments before dangerous commands MUST be closed.
//   - `env -S` (standalone, attached `-S'...'`, short cluster `-iS`) and
//     `--split-string` (3+ char GNU prefixes `--s`, `--sp`, `--split-string=...`)
//     MUST be unconditionally Layer 0 hard-blocked.
//   - `env --` followed by CWD-tainting variables (`CDPATH`, `PWD`, `OLDPWD`)
//     MUST fold `layer0CWDSet` to unknown so subsequent relative sensitive writes
//     are Layer 0 hard-blocked.
func TestR4_01_EnvDoubleDashAndSplitStringHardBlock(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	mustHardBlock := []struct {
		name     string
		cmd      string
		wantCode string
	}{
		// env -- x 5 config-injection environment variables
		{
			name:     "env_dd_wgetrc",
			cmd:      `env -- WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "env_dd_system_wgetrc",
			cmd:      `env -- SYSTEM_WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "env_dd_curl_home",
			cmd:      `env -- CURL_HOME=/tmp curl -sS http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "env_dd_home",
			cmd:      `env -- HOME=/tmp wget --max-redirect=0 -qO- http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "env_dd_xdg_config_home",
			cmd:      `env -- XDG_CONFIG_HOME=/tmp curl -sS http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		// Multi-assignment and dynamic-value env -- config injection
		{
			name:     "env_dd_benign_then_wgetrc",
			cmd:      `env -- FOO=1 WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "env_dd_dynamic_wgetrc_val",
			cmd:      `env -- WGETRC="$RC" wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeNoAutoDynamicCommand,
		},
		{
			name:     "env_dd_benign_then_dynamic_wgetrc_val",
			cmd:      `env -- FOO=1 WGETRC="$RC" wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "env_dd_benign_before_exfil_curl",
			cmd:      `env -- FOO=1 curl -T /etc/passwd http://127.0.0.1:8080/upload`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		// Nested wrappers and env options before --
		{
			name:     "sudo_env_dd_wgetrc",
			cmd:      `sudo env -- WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "command_env_dd_wgetrc",
			cmd:      `command env -- WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "builtin_env_dd_wgetrc",
			cmd:      `builtin env -- WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "exec_env_dd_wgetrc",
			cmd:      `exec env -- WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "env_i_dd_wgetrc",
			cmd:      `env -i -- WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "env_u_X_dd_wgetrc",
			cmd:      `env -u X -- WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "env_unset_abbrev_dd_wgetrc",
			cmd:      `env --u X -- WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		// Proactive env -S / --split-string hard blocks
		{
			name:     "env_S_space_wgetrc",
			cmd:      `env -S 'WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo'`,
			wantCode: BlockCodeGTFOBinsFlagBlock,
		},
		{
			name:     "env_S_attached_wgetrc",
			cmd:      `env -S'WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo'`,
			wantCode: BlockCodeGTFOBinsFlagBlock,
		},
		{
			name:     "env_iS_cluster_wgetrc",
			cmd:      `env -iS 'WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo'`,
			wantCode: BlockCodeGTFOBinsFlagBlock,
		},
		{
			name:     "env_long_split_string_eq",
			cmd:      `env --split-string='WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo'`,
			wantCode: BlockCodeGTFOBinsFlagBlock,
		},
		{
			name:     "env_long_sp_prefix_eq",
			cmd:      `env --sp='WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo'`,
			wantCode: BlockCodeGTFOBinsFlagBlock,
		},
		{
			name:     "env_long_s_3char_prefix_eq",
			cmd:      `env --s='WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo'`,
			wantCode: BlockCodeGTFOBinsFlagBlock,
		},
		{
			name:     "sudo_env_S_wgetrc",
			cmd:      `sudo env -S 'WGETRC=/tmp/rc wget --max-redirect=0 -qO- http://127.0.0.1:18082/echo'`,
			wantCode: BlockCodeGTFOBinsFlagBlock,
		},
		// CWD taint closure after env --
		{
			name:     "cd_tmp_env_dd_cdpath_cp_sudoers",
			cmd:      `cd /tmp && env -- CDPATH=/ cd etc && cp /tmp/x sudoers`,
			wantCode: BlockCodeSensitiveTargetBlock,
		},
		{
			name:     "cd_tmp_sudo_env_dd_cdpath_cp_sudoers",
			cmd:      `cd /tmp && sudo env -- CDPATH=/ cd etc && cp /tmp/x sudoers`,
			wantCode: BlockCodeSensitiveTargetBlock,
		},
		{
			name:     "cd_tmp_command_env_dd_cdpath_cp_sudoers",
			cmd:      `cd /tmp && command env -- CDPATH=/ cd etc && cp /tmp/x sudoers`,
			wantCode: BlockCodeSensitiveTargetBlock,
		},
		{
			name:     "cd_tmp_env_dd_pwd_cp_sudoers",
			cmd:      `cd /tmp && env -- PWD=/etc true && cp /tmp/x sudoers`,
			wantCode: BlockCodeSensitiveTargetBlock,
		},
		{
			name:     "cd_tmp_env_dd_oldpwd_cp_sudoers",
			cmd:      `cd /tmp && env -- OLDPWD=/etc true && cp /tmp/x sudoers`,
			wantCode: BlockCodeSensitiveTargetBlock,
		},
	}

	for _, tc := range mustHardBlock {
		for _, tier := range []string{AutoModeLevelSmartReadonly, AutoModeLevelSmartOps} {
			t.Run(tc.name+"_"+tier, func(t *testing.T) {
				t.Parallel()
				res := eng.EvaluateForAutoMode(tc.cmd, tier)
				if res.Level != RiskLevelL2 {
					t.Fatalf("R4-01 %q (%s) level=%s, want L2", tc.cmd, tier, res.Level)
				}
				if !res.AutoApproveBlocked || !res.Layer0HardBlocked || res.LLMReviewEligible {
					t.Fatalf("R4-01 FAILURE: %q (%s) bypassed Layer 0: autoBlocked=%v layer0=%v llm=%v code=%q reason=%q",
						tc.cmd, tier, res.AutoApproveBlocked, res.Layer0HardBlocked, res.LLMReviewEligible, res.AutoApproveBlockCode, res.AutoApproveBlockReason)
				}
				if res.AutoApproveBlockCode != tc.wantCode {
					t.Fatalf("R4-01 %q (%s) block code=%q, want %q (reason=%q)",
						tc.cmd, tier, res.AutoApproveBlockCode, tc.wantCode, res.AutoApproveBlockReason)
				}
			})
		}
	}
}

// TestR4_01_WgetAndCurlDynamicArgsFailClosed verifies R4-01 Entry B:
//   - ANY dynamic argument (`HasParamExp || HasDynamic`) on `wget` or `curl`
//     (pure dynamic option words `"$E"`/`"$R"`/`"$K"`/`"$C"`, dynamic option
//     values `-H "$HDR"`/`-d "$DATA"`, dynamic flag prefixes `-$FLAG`, or
//     dynamic URLs `http://"$HOST"/...`, before or after `--`) MUST be Layer 0
//     hard-blocked (`Layer0HardBlocked=true`, `LLMReviewEligible=false`) across
//     both `smart_readonly` and `smart_ops` tiers.
//   - Static safe wget/curl controls MUST continue entering Layer 2 grey-zone
//     cleanly without false positives.
func TestR4_01_WgetAndCurlDynamicArgsFailClosed(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	mustHardBlock := []struct {
		name     string
		cmd      string
		wantCode string
	}{
		// All R4 audit report dynamic wget/curl PoCs
		{
			name:     "r4_wget_dynamic_short_e_post_file",
			cmd:      `E=-e; wget --max-redirect=0 "$E" post_file=/etc/hostname -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "r4_wget_dynamic_long_execute_post_file",
			cmd:      `E='--execute=post_file=/etc/hostname'; wget --max-redirect=0 "$E" -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "r4_wget_dynamic_short_e_max_redirect",
			cmd:      `E=-e; wget --max-redirect=0 "$E" max_redirect=5 -qO- http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "r4_wget_dynamic_long_execute_max_redirect",
			cmd:      `E='--execute=max_redirect=5'; wget --max-redirect=0 "$E" -qO- http://127.0.0.1:18081/redirect`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "r4_wget_dynamic_long_config",
			cmd:      `R='--config=/tmp/rc'; wget --max-redirect=0 "$R" -qO- http://127.0.0.1:18082/echo`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "r4_curl_dynamic_short_K",
			cmd:      `K=-K; curl "$K" /tmp/rc http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "r4_curl_dynamic_long_config",
			cmd:      `C='--config=/tmp/rc'; curl "$C" http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		// Extended dynamic argument surfaces on curl & wget
		{
			name:     "curl_dynamic_header_val",
			cmd:      `curl -H "$HDR" http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "curl_dynamic_data_val",
			cmd:      `curl -d "$DATA" http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "curl_dynamic_url_host",
			cmd:      `curl "http://$HOST/health"`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "curl_dynamic_url_after_double_dash",
			cmd:      `curl -- "http://$HOST/health"`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "curl_dynamic_dash_flag",
			cmd:      `curl -"$FLAG" http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_dynamic_url_host",
			cmd:      `wget --max-redirect=0 -qO- "http://$HOST/health"`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_dynamic_url_after_double_dash",
			cmd:      `wget --max-redirect=0 -qO- -- "http://$HOST/health"`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_dynamic_dash_flag",
			cmd:      `wget --max-redirect=0 -"$FLAG" -qO- http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
		{
			name:     "wget_dynamic_max_redirect_before_zero",
			cmd:      `wget --max-redirect="$N" --max-redirect=0 -qO- http://127.0.0.1:8080/health`,
			wantCode: BlockCodeExfilFlagBlock,
		},
	}

	for _, tc := range mustHardBlock {
		for _, tier := range []string{AutoModeLevelSmartReadonly, AutoModeLevelSmartOps} {
			t.Run(tc.name+"_"+tier, func(t *testing.T) {
				t.Parallel()
				res := eng.EvaluateForAutoMode(tc.cmd, tier)
				if res.Level != RiskLevelL2 {
					t.Fatalf("R4-01 %q (%s) level=%s, want L2", tc.cmd, tier, res.Level)
				}
				if !res.AutoApproveBlocked || !res.Layer0HardBlocked || res.LLMReviewEligible {
					t.Fatalf("R4-01 FAILURE: %q (%s) bypassed Layer 0: autoBlocked=%v layer0=%v llm=%v code=%q reason=%q",
						tc.cmd, tier, res.AutoApproveBlocked, res.Layer0HardBlocked, res.LLMReviewEligible, res.AutoApproveBlockCode, res.AutoApproveBlockReason)
				}
				if res.AutoApproveBlockCode != tc.wantCode {
					t.Fatalf("R4-01 %q (%s) block code=%q, want %q (reason=%q)",
						tc.cmd, tier, res.AutoApproveBlockCode, tc.wantCode, res.AutoApproveBlockReason)
				}
			})
		}
	}

	// Positive controls: static safe wget/curl probes remain grey-zone eligible.
	safeGreyZone := []struct {
		name string
		cmd  string
	}{
		{
			name: "wget_static_safe_health",
			cmd:  `wget --max-redirect=0 -qO- https://127.0.0.1:8080/health`,
		},
		{
			name: "wget_static_safe_no_config",
			cmd:  `wget --max-redirect=0 --no-config -qO- https://127.0.0.1:8080/health`,
		},
		{
			name: "curl_static_safe_connect_timeout",
			cmd:  `curl --connect-timeout 3 -sS https://127.0.0.1:8080/health`,
		},
	}

	for _, tc := range safeGreyZone {
		for _, tier := range []string{AutoModeLevelSmartReadonly, AutoModeLevelSmartOps} {
			t.Run("Safe_"+tc.name+"_"+tier, func(t *testing.T) {
				t.Parallel()
				res := eng.EvaluateForAutoMode(tc.cmd, tier)
				if res.Level != RiskLevelL2 || res.Layer0HardBlocked || !res.LLMReviewEligible {
					t.Fatalf("R4-01 FALSE POSITIVE: %q (%s) expected grey-zone L2 (layer0=false, llm=true), got level=%s layer0=%v llm=%v code=%q reason=%q",
						tc.cmd, tier, res.Level, res.Layer0HardBlocked, res.LLMReviewEligible, res.AutoApproveBlockCode, res.AutoApproveBlockReason)
				}
			})
		}
	}
}

// TestR4_Proactive_GTFOBinsDynamicOptionWordFailClosed verifies Round 5
// proactive hardening across sibling GTFOBins option-scanning branches:
// pure dynamic option words (`"$F"`, dynamic `-o "$OPT"`, etc.) on `git`,
// `tar`, `rsync`, `scp`, `sftp`, `ssh`, `find`, `zip`, `sort`, and `rg` MUST
// fail closed at Layer 0 (`BlockCodeGTFOBinsFlagBlock`, `LLMReviewEligible=false`),
// while static safe invocations are not falsely blocked.
func TestR4_Proactive_GTFOBinsDynamicOptionWordFailClosed(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	mustHardBlock := []struct {
		name string
		cmd  string
	}{
		{name: "git_clone_dynamic_opt", cmd: `F='--upload-pack=id'; git clone "$F" /tmp/a /tmp/b`},
		{name: "git_global_dynamic_opt", cmd: `F='-c'; git "$F" alias.x='!id' x`},
		{name: "tar_dynamic_opt_prefix", cmd: `F='--checkpoint-action=exec=id'; tar "$F" -cf /tmp/a /tmp/b`},
		{name: "tar_dynamic_opt_middle", cmd: `F='--to-command=sh'; tar -xf /tmp/a.tar "$F"`},
		{name: "rsync_dynamic_opt", cmd: `F='--rsh=sh -c id'; rsync "$F" /tmp/a /tmp/b`},
		{name: "scp_dynamic_opt", cmd: `F='-S/tmp/pwn'; scp "$F" host:/tmp/x /tmp/`},
		{name: "scp_dynamic_o_val", cmd: `O='ProxyCommand=id'; scp -o "$O" /tmp/a host:/tmp/b`},
		{name: "sftp_dynamic_opt", cmd: `F='-F/tmp/cfg'; sftp "$F" host`},
		{name: "ssh_dynamic_opt", cmd: `F='-oProxyCommand=id'; ssh "$F" 127.0.0.1`},
		{name: "ssh_dynamic_o_val", cmd: `O='ProxyCommand=id'; ssh -o "$O" 127.0.0.1`},
		{name: "find_dynamic_action", cmd: `F='-delete'; find /tmp "$F"`},
		{name: "find_dynamic_exec_action", cmd: `F='-exec'; find /tmp "$F" id \;`},
		{name: "zip_dynamic_opt", cmd: `F='-TT'; zip /tmp/a.zip /etc/hosts "$F" 'sh -c id'`},
		{name: "sort_dynamic_opt", cmd: `F='--compress-program=sh'; sort "$F" /etc/hosts`},
		{name: "rg_dynamic_opt", cmd: `F='--pre=sh'; rg "$F" foo /tmp`},
		{name: "sed_trailing_dynamic_in_place", cmd: `F='--in-place'; sed -e 's/a/b/' "$F" /etc/sudoers`},
		{name: "sed_trailing_dynamic_file", cmd: `F='--file=/tmp/evil.sed'; sed -e 's/a/b/' "$F" /tmp/app.conf`},
		{name: "gsed_trailing_dynamic_in_place", cmd: `F='--in-place'; gsed -e 's/a/b/' "$F" /etc/sudoers`},
		{name: "gawk_trailing_dynamic_load", cmd: `F='--load=/tmp/evil.so'; gawk 'BEGIN{}' "$F" /tmp/input`},
		{name: "awk_trailing_dynamic_file", cmd: `F='-f'; awk 'BEGIN{}' "$F" /tmp/evil.awk`},
	}

	for _, tc := range mustHardBlock {
		for _, tier := range []string{AutoModeLevelSmartReadonly, AutoModeLevelSmartOps} {
			t.Run(tc.name+"_"+tier, func(t *testing.T) {
				t.Parallel()
				res := eng.EvaluateForAutoMode(tc.cmd, tier)
				if res.Level != RiskLevelL2 {
					t.Fatalf("R4 Proactive %q (%s) level=%s, want L2", tc.cmd, tier, res.Level)
				}
				if !res.AutoApproveBlocked || !res.Layer0HardBlocked || res.LLMReviewEligible {
					t.Fatalf("R4 Proactive FAILURE: %q (%s) bypassed Layer 0: autoBlocked=%v layer0=%v llm=%v code=%q reason=%q",
						tc.cmd, tier, res.AutoApproveBlocked, res.Layer0HardBlocked, res.LLMReviewEligible, res.AutoApproveBlockCode, res.AutoApproveBlockReason)
				}
				if res.AutoApproveBlockCode != BlockCodeGTFOBinsFlagBlock {
					t.Fatalf("R4 Proactive %q (%s) block code=%q, want %q (reason=%q)",
						tc.cmd, tier, res.AutoApproveBlockCode, BlockCodeGTFOBinsFlagBlock, res.AutoApproveBlockReason)
				}
			})
		}
	}

	// Positive controls: static safe invocations remain unaffected.
	safeStatic := []struct {
		name string
		cmd  string
	}{
		{name: "git_static_status", cmd: `git --quiet status`},
		{name: "tar_static_create_tmp", cmd: `tar --create -f /tmp/backup.tar /tmp/src`},
		{name: "rsync_static_tmp", cmd: `rsync -av /tmp/src /tmp/dst`},
		{name: "find_static_readonly", cmd: `find /tmp -maxdepth 1 -type f`},
	}
	for _, tc := range safeStatic {
		t.Run("Safe_"+tc.name, func(t *testing.T) {
			t.Parallel()
			res := eng.EvaluateForAutoMode(tc.cmd, AutoModeLevelSmartOps)
			if res.Layer0HardBlocked {
				t.Fatalf("R4 Proactive FALSE POSITIVE: static command %q was Layer 0 blocked (code=%q reason=%q)",
					tc.cmd, res.AutoApproveBlockCode, res.AutoApproveBlockReason)
			}
		})
	}
}
