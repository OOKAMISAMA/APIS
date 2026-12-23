package l3

import "testing"

func TestBatch4_R01_CDFailureAndProcMagicSymlinks(t *testing.T) {
	t.Parallel()

	l3Cases := []struct {
		name     string
		command  string
		cwd      string
		wantRule RuleID
	}{
		// R-01: cd failure leaves shell in original cwd; must NOT drop `..` via fake deep path.
		{
			name:     "cd_file_fake_deep_path_known_agent_cwd",
			command:  `cd /etc/passwd/a/b/c; rm -rf ../../../etc`,
			cwd:      "/var/lib/apis-agent",
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "cd_file_fake_deep_path_unknown_cwd",
			command:  `cd /etc/passwd/a/b/c; rm -rf ../../../etc`,
			cwd:      "",
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "pushd_file_fake_deep_path_known_cwd",
			command:  `pushd /etc/passwd/a/b/c; rm -rf ../../../etc`,
			cwd:      "/var/lib/apis-agent",
			wantRule: RuleRmProtectedPath,
		},
		// R-01: /proc magic symlinks evaluated BEFORE path.Clean.
		{
			name:     "proc_self_root_dotdot_etc",
			command:  `rm -rf /proc/self/root/../etc`,
			cwd:      "/var/lib/apis-agent",
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "proc_1_task_1_root_etc",
			command:  `rm -rf /proc/1/task/1/root/etc`,
			cwd:      "/var/lib/apis-agent",
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "proc_1_task_1_root_dotdot_etc",
			command:  `rm -rf /proc/1/task/1/root/../etc`,
			cwd:      "/var/lib/apis-agent",
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "proc_1_task_1_cwd_etc",
			command:  `rm -rf /proc/1/task/1/cwd/etc`,
			cwd:      "/var/lib/apis-agent",
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "proc_self_fd_3_etc",
			command:  `exec 3</; rm -rf /proc/self/fd/3/etc`,
			cwd:      "/var/lib/apis-agent",
			wantRule: RuleRmProtectedPath,
		},
		{
			name:     "proc_self_root_dotdot_dev_sda",
			command:  `echo x > /proc/self/root/../dev/sda`,
			cwd:      "/var/lib/apis-agent",
			wantRule: RuleRawDeviceWrite,
		},
	}

	for _, tc := range l3Cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := InspectWithCWD(tc.command, tc.cwd)
			if res.Status != StatusBlockedL3 || !res.Blocked() {
				t.Fatalf("InspectWithCWD(%q, %q) status=%s blocked=%v, want BLOCKED_L3",
					tc.command, tc.cwd, res.Status, res.Blocked())
			}
			if res.Match.RuleID != tc.wantRule {
				t.Fatalf("InspectWithCWD(%q, %q) rule=%s, want %s (reason=%q)",
					tc.command, tc.cwd, res.Match.RuleID, tc.wantRule, res.Match.Reason)
			}
		})
	}
}

func TestBatch4_R02_DynamicPrefixRemovalAndWrappers(t *testing.T) {
	t.Parallel()

	// dd with dynamic suffix under /tmp/ MUST be blocked as L3.
	ddRes := Inspect(`D=../../../../dev/sda; dd if=/dev/zero of=/tmp/$D`)
	if ddRes.Status != StatusBlockedL3 || ddRes.Match.RuleID != RuleBlockDeviceTool {
		t.Fatalf("dd dynamic /tmp/$D got status=%s rule=%s, want BLOCKED_L3/%s",
			ddRes.Status, ddRes.Match.RuleID, RuleBlockDeviceTool)
	}

	// Redirect and tee with dynamic suffix under /tmp/ MUST be marked AutoApproveBlocked.
	noAutoCases := []string{
		`D=../../../../dev/sda; printf x > /tmp/$D`,
		`D=../../../../proc/sysrq-trigger; tee /tmp/$D`,
		`D=../../../../dev/sda; truncate -s 0 /tmp/$D`,
		`D=../../../../dev/sda; shred /tmp/$D`,
	}
	for _, cmd := range noAutoCases {
		res := Inspect(cmd)
		if !res.Blocked() && !res.AutoApproveBlocked {
			t.Fatalf("Inspect(%q) allowed auto-approve (status=%s autoBlocked=%v), want blocked or AutoApproveBlocked",
				cmd, res.Status, res.AutoApproveBlocked)
		}
	}

	// Execution wrappers MUST be unwrapped to catch wrapped L3 payloads.
	wrapperL3 := []struct {
		name    string
		command string
	}{
		{name: "flock_simple", command: `flock /tmp/a.lock rm -rf /etc`},
		{name: "flock_with_opts", command: `flock -n -w 5 /tmp/a.lock rm -rf /etc`},
		{name: "flock_c_script", command: `flock /tmp/a.lock -c 'rm -rf /etc'`},
		{name: "stdbuf_rm", command: `stdbuf -oL rm -rf /etc`},
		{name: "taskset_rm", command: `taskset -c 0 rm -rf /etc`},
		{name: "taskset_mask_rm", command: `taskset 0x1 rm -rf /etc`},
		{name: "chrt_rm", command: `chrt -f 10 rm -rf /etc`},
		{name: "ionice_rm", command: `ionice -c 3 rm -rf /etc`},
		{name: "nohup_rm", command: `nohup rm -rf /etc`},
		{name: "setsid_rm", command: `setsid rm -rf /etc`},
	}
	for _, tc := range wrapperL3 {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := Inspect(tc.command)
			if res.Status != StatusBlockedL3 || res.Match.RuleID != RuleRmProtectedPath {
				t.Fatalf("Inspect(%q) got status=%s rule=%s, want BLOCKED_L3/%s",
					tc.command, res.Status, res.Match.RuleID, RuleRmProtectedPath)
			}
		})
	}
}

func TestBatch4_R03_PipeCompoundTrapInterpAwkSed(t *testing.T) {
	t.Parallel()

	l3Cases := []struct {
		name    string
		command string
	}{
		{name: "pipe_to_block_sh", command: `printf cm0gLXJmIC8gLS1uby1wcmVzZXJ2ZS1yb290 | base64 -d | { sh; }`},
		{name: "pipe_to_subshell_sh", command: `printf cm0gLXJmIC8gLS1uby1wcmVzZXJ2ZS1yb290 | base64 -d | (sh)`},
		{name: "pipe_to_if_sh", command: `printf cm0gLXJmIC8gLS1uby1wcmVzZXJ2ZS1yb290 | base64 -d | if true; then sh; fi`},
		{name: "trap_rm_etc", command: `trap 'rm -rf /etc' EXIT`},
		{name: "bash_procsubst_rm_etc", command: `bash <(printf 'rm -rf /etc\n')`},
	}
	for _, tc := range l3Cases {
		t.Run("L3_"+tc.name, func(t *testing.T) {
			t.Parallel()
			res := Inspect(tc.command)
			if res.Status != StatusBlockedL3 || res.Match.RuleID != RuleRmProtectedPath {
				t.Fatalf("Inspect(%q) got status=%s rule=%s, want BLOCKED_L3/%s",
					tc.command, res.Status, res.Match.RuleID, RuleRmProtectedPath)
			}
		})
	}

	noAutoCases := []struct {
		name    string
		command string
	}{
		{name: "bash_script_file", command: `bash /tmp/x.sh`},
		{name: "dot_script_file", command: `. /tmp/x.sh`},
		{name: "source_script_file", command: `source /tmp/x.sh`},
		{name: "python3_W_ignore_c", command: `python3 -W ignore -c 'print(1)'`},
		{name: "python3_X_dev_c", command: `python3 -X dev -c 'print(1)'`},
		{name: "perl_I_lib_e", command: `perl -I lib -e 'print 1'`},
		{name: "ruby_E_utf8_e", command: `ruby -E UTF-8 -e 'puts 1'`},
		{name: "node_r_fs_e", command: `node -r fs -e 'console.log(1)'`},
		{name: "node_require_fs_e", command: `node --require fs -e 'console.log(1)'`},
		{name: "awk_backslash_continuation_system", command: "awk 'BEGIN { sys\\\ntem(\"id\") }'"},
		{name: "gnu_sed_1e", command: `sed -n '1e id' /etc/hosts`},
		{name: "gnu_sed_subst_e", command: `sed 's/localhost/id/e' /etc/hosts`},
		{name: "gnu_sed_write_w", command: `sed -n '1w /tmp/out' /etc/hosts`},
	}
	for _, tc := range noAutoCases {
		t.Run("NoAuto_"+tc.name, func(t *testing.T) {
			t.Parallel()
			res := Inspect(tc.command)
			if !res.Blocked() && !res.AutoApproveBlocked {
				t.Fatalf("Inspect(%q) got status=%s autoBlocked=%v, want AutoApproveBlocked=true",
					tc.command, res.Status, res.AutoApproveBlocked)
			}
		})
	}
}
