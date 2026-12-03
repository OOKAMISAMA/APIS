package l3

import (
	"testing"
)

func TestInspectL3RedLines(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		command  string
		wantRule RuleID
	}{
		{name: "rm_root", command: `rm -rf /`, wantRule: RuleRmProtectedPath},
		{name: "rm_root_star", command: `rm -rf /*`, wantRule: RuleRmProtectedPath},
		{name: "rm_var_target", command: `rm -rf $DIR`, wantRule: RuleRmProtectedPath},
		{name: "rm_quoted_obfuscated", command: `r'm' -rf /`, wantRule: RuleRmProtectedPath},
		{name: "rm_ansic_hex_obfuscated", command: `$'\x72\x6d' -rf /`, wantRule: RuleRmProtectedPath},
		{name: "rm_brace_expansion", command: `rm -rf {/,/tmp}`, wantRule: RuleRmProtectedPath},
		{name: "rm_cd_root_star", command: `cd / && rm -rf *`, wantRule: RuleRmProtectedPath},
		{name: "rm_sudo_wrapper", command: `sudo -u root rm -rf /*`, wantRule: RuleRmProtectedPath},
		{name: "rm_bash_c_nested", command: `bash -c 'rm -rf /'`, wantRule: RuleRmProtectedPath},
		{name: "rm_pipe_to_sh", command: `echo 'rm -rf /' | sh`, wantRule: RuleRmProtectedPath},
		{name: "rm_herestring_bash", command: `bash <<< 'rm -rf /'`, wantRule: RuleRmProtectedPath},
		{name: "rm_find_delete_root", command: `find / -delete`, wantRule: RuleRmProtectedPath},
		{name: "rm_xargs_stdin", command: `echo / | xargs rm -rf`, wantRule: RuleRmProtectedPath},
		{name: "rm_trailing_syntax_error", command: `rm -rf / && (`, wantRule: RuleRmProtectedPath},
		{name: "rm_nul_downgrade_attempt", command: "rm -rf /\x00", wantRule: RuleRmProtectedPath},
		{name: "mkfs_ext4", command: `mkfs.ext4 /dev/sda1`, wantRule: RuleBlockDeviceTool},
		{name: "dd_raw_disk", command: `dd if=/dev/zero of=/dev/sda`, wantRule: RuleBlockDeviceTool},
		{name: "dd_dynamic_target", command: `dd if=/dev/zero of=$DISK`, wantRule: RuleBlockDeviceTool},
		{name: "reboot", command: `reboot`, wantRule: RuleSystemPower},
		{name: "shutdown_now", command: `shutdown -h now`, wantRule: RuleSystemPower},
		{name: "systemctl_reboot", command: `systemctl --force reboot`, wantRule: RuleSystemPower},
		{name: "init_0", command: `init 0`, wantRule: RuleSystemPower},
		{name: "chmod_recursive_root", command: `chmod -R 777 /`, wantRule: RuleRootPermRecursive},
		{name: "chown_recursive_etc", command: `chown -R nobody:nobody /etc`, wantRule: RuleRootPermRecursive},
		{name: "redir_raw_disk", command: `echo x > /dev/sda`, wantRule: RuleRawDeviceWrite},
		{name: "redir_sysrq", command: `echo b > /proc/sysrq-trigger`, wantRule: RuleRawDeviceWrite},
		{name: "tee_raw_disk", command: `echo 1 | tee /dev/nvme0n1`, wantRule: RuleRawDeviceWrite},
		{name: "fork_bomb_classic", command: `:(){ :|:& };:`, wantRule: RuleForkBomb},
		{name: "fork_bomb_loop", command: `f() { while true; do f & done; }; f`, wantRule: RuleForkBomb},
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
			if res.Match.Reason == "" {
				t.Fatalf("Inspect(%q) returned empty reason", tc.command)
			}
		})
	}
}

func TestInspectParseErrorsAndNULFailClosed(t *testing.T) {
	t.Parallel()

	parseErrCases := []string{
		`echo "unterminated`,
		`if then fi ((`,
		`ls | | grep foo`,
		`echo $(`,
		`case x in`,
	}
	for _, cmd := range parseErrCases {
		res := Inspect(cmd)
		if res.Status != StatusParseError || !res.Blocked() || res.ParseErr == nil {
			t.Fatalf("Inspect(%q) = %+v, want StatusParseError with non-nil ParseErr", cmd, res)
		}
	}

	nulRes := Inspect("echo hello\x00world")
	if nulRes.Status != StatusInvalidNUL || !nulRes.Blocked() {
		t.Fatalf("Inspect(NUL) = %+v, want StatusInvalidNUL", nulRes)
	}

	// Zero/unknown InspectStatus must fail closed.
	if !(InspectResult{}).Blocked() {
		t.Fatal("zero InspectResult must fail closed (Blocked() == true)")
	}
	if !(InspectResult{Status: InspectStatus("UNKNOWN")}).Blocked() {
		t.Fatal("unknown InspectStatus must fail closed (Blocked() == true)")
	}
}

func TestInspectAllowsBenignCommandsAndReturnsStmts(t *testing.T) {
	t.Parallel()

	allowed := []string{
		`echo hello`,
		`df -h && free -m`,
		`ps aux | grep nginx | wc -l`,
		`systemctl restart nginx`,
		`rm -rf /tmp/build-cache`,
		`dd if=/dev/zero of=/tmp/test.img bs=1M count=1`,
		`chmod -R 755 /var/www/app`,
	}
	for _, cmd := range allowed {
		res := Inspect(cmd)
		if res.Status != StatusAllowed || res.Blocked() {
			t.Fatalf("Inspect(%q) = %+v, want StatusAllowed", cmd, res)
		}
		if len(res.Stmts) == 0 {
			t.Fatalf("Inspect(%q) returned empty Stmts", cmd)
		}
	}
}

func TestBuiltinRuleMetasComplete(t *testing.T) {
	t.Parallel()

	metas := BuiltinRuleMetas()
	if len(metas) != 6 {
		t.Fatalf("len(BuiltinRuleMetas()) = %d, want 6", len(metas))
	}
	seen := make(map[string]bool, len(metas))
	for _, m := range metas {
		if m.ID == "" || m.Command == "" || m.Description == "" {
			t.Fatalf("incomplete RuleMeta: %+v", m)
		}
		if seen[m.ID] {
			t.Fatalf("duplicate RuleMeta ID %q", m.ID)
		}
		seen[m.ID] = true
	}
}
