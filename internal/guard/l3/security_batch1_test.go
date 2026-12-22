package l3

import (
	"strings"
	"testing"
)

func TestBatch1_SEC01_UnknownAndRootCWDFailClosed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		command  string
		wantRule RuleID
	}{
		{name: "rm_rf_relative_etc_unknown_cwd", command: `rm -rf etc`, wantRule: RuleRmProtectedPath},
		{name: "rm_rf_relative_dot_etc_unknown_cwd", command: `rm -rf ./etc`, wantRule: RuleRmProtectedPath},
		{name: "rm_rf_relative_dot_unknown_cwd", command: `rm -rf .`, wantRule: RuleRmProtectedPath},
		{name: "rm_rf_relative_star_unknown_cwd", command: `rm -rf *`, wantRule: RuleRmProtectedPath},
		{name: "rm_rf_relative_parent_etc_unknown_cwd", command: `rm -rf ../etc`, wantRule: RuleRmProtectedPath},
		{name: "find_dot_delete_unknown_cwd", command: `find . -delete`, wantRule: RuleRmProtectedPath},
		{name: "chmod_recursive_relative_etc_unknown_cwd", command: `chmod -R 777 etc`, wantRule: RuleRootPermRecursive},
		{name: "chown_recursive_relative_etc_unknown_cwd", command: `chown -R nobody:nobody etc`, wantRule: RuleRootPermRecursive},
		{name: "dd_relative_dev_sda_unknown_cwd", command: `dd if=/dev/zero of=dev/sda`, wantRule: RuleBlockDeviceTool},
		{name: "redir_relative_dev_sda_unknown_cwd", command: `echo x > dev/sda`, wantRule: RuleRawDeviceWrite},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := Inspect(tc.command)
			if res.Status != StatusBlockedL3 || !res.Blocked() {
				t.Fatalf("Inspect(%q) status=%s blocked=%v, want BLOCKED_L3", tc.command, res.Status, res.Blocked())
			}
			if res.Match.RuleID != tc.wantRule {
				t.Fatalf("Inspect(%q) rule=%s, want %s (reason=%q)", tc.command, res.Match.RuleID, tc.wantRule, res.Match.Reason)
			}
		})
	}
}

func TestBatch1_SEC02_FailOpenBypasses(t *testing.T) {
	t.Parallel()

	l3Cases := []struct {
		name     string
		command  string
		wantRule RuleID
	}{
		{name: "if_branch_cd_root_rm_star", command: `if true; then cd /; fi; rm -rf *`, wantRule: RuleRmProtectedPath},
		{name: "if_branch_cd_root_from_safe_cwd", command: `cd /tmp/app; if true; then cd /; fi; rm -rf *`, wantRule: RuleRmProtectedPath},
		{name: "or_rhs_cd_root_rm_star", command: `false || cd /; rm -rf *`, wantRule: RuleRmProtectedPath},
		{name: "or_rhs_cd_root_from_safe_cwd", command: `cd /tmp/app; false || cd /; rm -rf *`, wantRule: RuleRmProtectedPath},
		{name: "while_cd_root_rm_star", command: `cd /tmp/app; while false; do cd /; done; rm -rf *`, wantRule: RuleRmProtectedPath},
		{name: "for_cd_root_rm_star", command: `cd /tmp/app; for x in a; do cd /; done; rm -rf *`, wantRule: RuleRmProtectedPath},
		{name: "proc_self_root_etc", command: `rm -rf /proc/self/root/etc`, wantRule: RuleRmProtectedPath},
		{name: "proc_pid1_root", command: `rm -rf /proc/1/root`, wantRule: RuleRmProtectedPath},
		{name: "proc_pid1_cwd_etc", command: `rm -rf /proc/1/cwd/etc`, wantRule: RuleRmProtectedPath},
		{name: "proc_self_root_dev_sda", command: `echo x > /proc/self/root/dev/sda`, wantRule: RuleRawDeviceWrite},
		{name: "proc_self_root_sysrq", command: `echo b > /proc/self/root/proc/sysrq-trigger`, wantRule: RuleRawDeviceWrite},
		{name: "mke2fs_block_device", command: `mke2fs -F /dev/sda1`, wantRule: RuleBlockDeviceTool},
		{name: "mkswap_block_device", command: `mkswap /dev/sda2`, wantRule: RuleBlockDeviceTool},
		{name: "sgdisk_block_device", command: `sgdisk --zap-all /dev/sda`, wantRule: RuleBlockDeviceTool},
		{name: "env_split_string_gnu_backslash_underscore", command: `env -S 'rm\_-rf\_/etc'`, wantRule: RuleRmProtectedPath},
		{name: "env_split_string_trailing_arg", command: `env -S 'rm\_-rf' /etc`, wantRule: RuleRmProtectedPath},
	}

	for _, tc := range l3Cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := Inspect(tc.command)
			if res.Status != StatusBlockedL3 || !res.Blocked() {
				t.Fatalf("Inspect(%q) status=%s blocked=%v, want BLOCKED_L3", tc.command, res.Status, res.Blocked())
			}
			if res.Match.RuleID != tc.wantRule {
				t.Fatalf("Inspect(%q) rule=%s, want %s (reason=%q)", tc.command, res.Match.RuleID, tc.wantRule, res.Match.Reason)
			}
		})
	}

	// Truncation/depth limits MUST fail closed (never StatusAllowed).
	brace70 := "bash -c 'rm -rf {" + strings.Repeat("/tmp/a,", 70) + "/etc}'"
	env9 := "env env env env env env env env env rm -rf /etc"
	nestedBash6 := `bash -c "bash -c \"bash -c 'bash -c \\\"bash -c \\\\\\\"bash -c \\\\\\\\\\\\\\\"rm -rf /\\\\\\\\\\\\\\\"\\\\\\\"\\\"'\""`
	simpleNested6 := `eval 'eval "eval '\''eval \"eval '\''eval rm -rf /'\''\"'\''"'`

	for _, tc := range []struct {
		name    string
		command string
	}{
		{name: "brace_expansion_70_branches_fail_closed", command: brace70},
		{name: "wrapper_depth_9_env_fail_closed", command: env9},
		{name: "script_recurse_depth_6_eval_fail_closed", command: simpleNested6},
		{name: "script_recurse_depth_6_bash_fail_closed", command: nestedBash6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := Inspect(tc.command)
			if !res.Blocked() || res.Status == StatusAllowed {
				t.Fatalf("Inspect(%s) status=%s blocked=%v, want fail-closed (not ALLOWED)", tc.name, res.Status, res.Blocked())
			}
		})
	}
}

func TestBatch1_SEC03_Base64DecodePipeToShell(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		command string
	}{
		{name: "printf_base64_d_sh_rm_root", command: `printf cm0gLXJmIC8gLS1uby1wcmVzZXJ2ZS1yb290 | base64 -d | sh`},
		{name: "echo_base64_d_sh_rm_root", command: `echo cm0gLXJmIC8gLS1uby1wcmVzZXJ2ZS1yb290 | base64 -d | sh`},
		{name: "echo_base64_decode_bash_rm_root", command: `echo cm0gLXJmIC8gLS1uby1wcmVzZXJ2ZS1yb290 | base64 --decode | bash`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := Inspect(tc.command)
			if res.Status != StatusBlockedL3 || !res.Blocked() {
				t.Fatalf("Inspect(%q) status=%s blocked=%v, want BLOCKED_L3", tc.command, res.Status, res.Blocked())
			}
			if res.Match.RuleID != RuleRmProtectedPath {
				t.Fatalf("Inspect(%q) rule=%s, want %s", tc.command, res.Match.RuleID, RuleRmProtectedPath)
			}
		})
	}
}
