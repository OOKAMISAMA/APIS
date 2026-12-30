package l3

import "testing"

// TestR3_02_DynamicShellOptionBeforeStaticC verifies R3-02 in internal/guard/l3:
//   - Dynamic shell option tokens (`"$OPTS"`, `"-c$OPT"`, etc.) preceding a
//     static `-c` (or combined short flag containing `c`, such as `-lc`/`-ec`/`-xc`)
//     MUST NOT terminate option scanning early; the subsequent script MUST be
//     recursively inspected by `checkL3Script` and classified as L3 when it
//     contains catastrophic payloads.
//   - `bash -o "$OPT" -c 'rm -rf /'` and `eval "$PREFIX" 'rm -rf /'` MUST also
//     classify as L3.
//   - Static controls: `bash -x -c 'rm -rf /'` stays L3, while
//     `bash deploy.sh -c 'rm -rf /'` and `bash -- -c 'rm -rf /'` stop scanning
//     at the static positional/`--` and MUST NOT be misclassified as nested `-c`.
func TestR3_02_DynamicShellOptionBeforeStaticC(t *testing.T) {
	t.Parallel()

	mustBeL3 := []struct {
		name     string
		command  string
		wantRule RuleID
	}{
		{
			name:     "r3_02_poc_dynamic_opts_before_c",
			command:  `OPTS=-x; bash "$OPTS" -c 'rm -rf /'`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "dynamic_opts_before_lc",
			command:  `bash "$OPTS" -lc 'rm -rf /'`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "dynamic_opts_before_ec",
			command:  `bash "$OPTS" -ec 'rm -rf /'`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "dynamic_opts_before_xc",
			command:  `sh "$OPTS" -xc 'rm -rf /etc'`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "dynamic_o_option_arg_before_c",
			command:  `bash -o "$OPT" -c 'rm -rf /'`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "dynamic_opts_before_c_dashdash",
			command:  `bash "$OPTS" -c -- 'rm -rf /'`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "dynamic_static_prefix_c_flag",
			command:  `bash "-c$OPT" 'rm -rf /'`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "static_c_followed_by_dynamic_script_with_l3",
			command:  `bash -c "$VAR; rm -rf /"`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "static_c_followed_by_dynamic_opt_and_l3_script",
			command:  `bash -c "$OPTS" 'rm -rf /'`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "static_control_bash_x_c",
			command:  `bash -x -c 'rm -rf /'`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "eval_dynamic_prefix_before_static_l3",
			command:  `eval "$PREFIX" 'rm -rf /'`,
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "eval_dashdash_dynamic_prefix_before_static_l3",
			command:  `eval -- "$PREFIX" 'rm -rf /'`,
			wantRule: RuleRmProtectedPath,
		},
	}

	for _, tc := range mustBeL3 {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := Inspect(tc.command)
			if res.Status != StatusBlockedL3 || !res.Blocked() {
				t.Fatalf("R3-02 FAILURE: Inspect(%q) got status=%s blocked=%v autoBlocked=%v (match=%+v), want BLOCKED_L3",
					tc.command, res.Status, res.Blocked(), res.AutoApproveBlocked, res.Match)
			}
			if res.Match.RuleID != tc.wantRule {
				t.Fatalf("R3-02 Inspect(%q) rule=%s, want %s (reason=%q)",
					tc.command, res.Match.RuleID, tc.wantRule, res.Match.Reason)
			}
		})
	}

	// Non-L3 controls: static script files and `--` stop option scanning and
	// MUST NOT treat trailing `-c 'rm -rf /'` as a nested shell script.
	nonL3ScriptControls := []struct {
		name           string
		command        string
		wantAutoBlock  bool
	}{
		{
			name:          "static_script_file_with_c_arg",
			command:       `bash deploy.sh -c 'rm -rf /'`,
			wantAutoBlock: true,
		},
		{
			name:          "dashdash_before_c",
			command:       `bash -- -c 'rm -rf /'`,
			wantAutoBlock: true,
		},
		{
			name:          "dynamic_opts_then_static_script_file_with_c_arg",
			command:       `bash "$OPTS" deploy.sh -c 'rm -rf /'`,
			wantAutoBlock: true,
		},
		{
			name:          "eval_static_echo_benign",
			command:       `eval echo 'rm -rf /'`,
			wantAutoBlock: false,
		},
		{
			name:          "eval_static_echo_with_dynamic_arg",
			command:       `eval echo "$VAR" 'rm -rf /'`,
			wantAutoBlock: false,
		},
	}

	for _, tc := range nonL3ScriptControls {
		t.Run("Control_"+tc.name, func(t *testing.T) {
			t.Parallel()
			res := Inspect(tc.command)
			if res.Status == StatusBlockedL3 || res.Blocked() {
				t.Fatalf("R3-02 FALSE POSITIVE: Inspect(%q) was misclassified as L3 (rule=%s reason=%q)",
					tc.command, res.Match.RuleID, res.Match.Reason)
			}
			if tc.wantAutoBlock && !res.AutoApproveBlocked {
				t.Fatalf("R3-02 control Inspect(%q) expected AutoApproveBlocked=true, got false", tc.command)
			}
		})
	}
}
