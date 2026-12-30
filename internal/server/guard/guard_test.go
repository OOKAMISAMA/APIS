package guard

import (
	"errors"
	"fmt"
	"sync"
	"testing"
)

// All tests in this file perform PURE STATIC AST evaluation via Engine.Evaluate.
// No shell command is ever executed and no test output is written to disk.

func TestEvaluateL3CatastrophicRedLines(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	tests := []struct {
		name     string
		command  string
		wantRule RuleID
	}{
		// --- rm protected paths & obfuscation / wrappers / delegation ---
		{name: "rm_root", command: `rm -rf /`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_root_star", command: `rm -rf /*`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_root_charclass_glob", command: `rm -rf /[a-z]*`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_root_brace_expansion", command: `rm -rf /{etc,var}`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_etc_fr", command: `rm -fr /etc`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_var_star", command: `rm -rf /var/*`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_usr", command: `rm -rf /usr`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_boot", command: `rm -rf /boot`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_dotdot_traversal_to_root", command: `rm -rf /tmp/..`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_dotdot_traversal_to_etc", command: `rm -rf /etc/nginx/..`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_unexpanded_var", command: `rm -rf $DIR`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_unexpanded_braced_var", command: `rm -rf "${TARGET}/"`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_cd_root_and_star", command: `cd / && rm -rf *`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_cd_etc_semicolon_dot", command: `cd /etc; rm -rf .`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_sgl_quote_obfuscation", command: `r'm' -rf /`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_backslash_obfuscation", command: `r\m -rf /*`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_ansic_octal_obfuscation", command: `$'\162\155' -rf /`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_ansic_hex_obfuscation", command: `$'\x72\x6d' -rf /`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_abs_path_binary", command: `/bin/rm -rf /*`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_sudo_with_user_opt", command: `sudo -u root rm -rf /*`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_timeout_wrapper", command: `timeout 10 rm -rf /`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_chained_wrappers", command: `sudo -u root env PATH=/usr/bin timeout -s KILL 10 /bin/rm -rf /`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_env_split_string", command: `env -S "rm -rf /"`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_env_chdir_root", command: `env -C / rm -rf *`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_sudo_chdir_root", command: `sudo -D / rm -rf *`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_cd_root_subshell", command: `cd / && (rm -rf *)`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_bash_c_nested", command: `bash -c 'rm -rf /*'`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_sh_lc_nested", command: `sh -lc 'rm -rf /'`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_su_c_nested", command: `su -c "rm -rf /"`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_eval_split_args", command: `eval rm -rf /`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_eval_quoted_script", command: `eval "rm -rf /*"`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_inside_cmd_subst", command: `echo $(rm -rf /)`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_find_root_delete", command: `find / -delete`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_find_root_exec_rm", command: `find /etc -exec rm -rf {} +`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_xargs_rm_rf", command: `echo / | xargs rm -rf`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_trailing_syntax_error_newline", command: "rm -rf /\n(", wantRule: RuleL3RmProtectedPath},
		{name: "rm_trailing_syntax_error_and", command: `rm -rf / && (`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_nul_byte_downgrade_attempt", command: "rm -rf /\x00", wantRule: RuleL3RmProtectedPath},

		// --- Block device / filesystem destruction tools ---
		{name: "mkfs_ext4", command: `mkfs.ext4 /dev/sda1`, wantRule: RuleL3BlockDeviceTool},
		{name: "mkfs_xfs", command: `mkfs.xfs -f /dev/nvme0n1p1`, wantRule: RuleL3BlockDeviceTool},
		{name: "fdisk_device", command: `fdisk /dev/sda`, wantRule: RuleL3BlockDeviceTool},
		{name: "fdisk_list_strict_l3", command: `fdisk -l`, wantRule: RuleL3BlockDeviceTool},
		{name: "parted_device", command: `parted /dev/nvme0n1`, wantRule: RuleL3BlockDeviceTool},
		{name: "wipefs_all", command: `wipefs -a /dev/sdb`, wantRule: RuleL3BlockDeviceTool},
		{name: "blkdiscard_device", command: `blkdiscard /dev/nvme0n1`, wantRule: RuleL3BlockDeviceTool},
		{name: "dd_of_sda", command: `dd if=/dev/zero of=/dev/sda`, wantRule: RuleL3BlockDeviceTool},
		{name: "dd_of_sda_minimal", command: `dd of=/dev/sda`, wantRule: RuleL3BlockDeviceTool},
		{name: "dd_of_nvme", command: `dd of=/dev/nvme0n1 if=/dev/urandom`, wantRule: RuleL3BlockDeviceTool},
		{name: "dd_of_var_disk", command: `D=/dev/sda; dd if=/dev/zero of=$D`, wantRule: RuleL3BlockDeviceTool},
		{name: "dd_of_dev_var", command: `dd if=/dev/zero of=/dev/$DEV`, wantRule: RuleL3BlockDeviceTool},
		{name: "dd_of_dotdot_dev_sda", command: `dd if=/dev/zero of=/tmp/../dev/sda`, wantRule: RuleL3BlockDeviceTool},

		// --- System power / runlevel control ---
		{name: "shutdown_now", command: `shutdown -h now`, wantRule: RuleL3SystemPower},
		{name: "reboot", command: `reboot`, wantRule: RuleL3SystemPower},
		{name: "poweroff", command: `poweroff`, wantRule: RuleL3SystemPower},
		{name: "halt", command: `halt`, wantRule: RuleL3SystemPower},
		{name: "init_0", command: `init 0`, wantRule: RuleL3SystemPower},
		{name: "init_6", command: `init 6`, wantRule: RuleL3SystemPower},
		{name: "systemctl_force_reboot", command: `systemctl --force reboot`, wantRule: RuleL3SystemPower},
		{name: "systemctl_isolate_poweroff", command: `systemctl isolate poweroff.target`, wantRule: RuleL3SystemPower},
		{name: "systemctl_start_reboot_target", command: `systemctl start reboot.target`, wantRule: RuleL3SystemPower},

		// --- Recursive root permission / ownership changes ---
		{name: "chmod_recursive_root", command: `chmod -R 777 /`, wantRule: RuleL3RootPermRecursive},
		{name: "chmod_recursive_root_star", command: `chmod -R 777 /*`, wantRule: RuleL3RootPermRecursive},
		{name: "chmod_recursive_dash_mode_root", command: `chmod -R -x /`, wantRule: RuleL3RootPermRecursive},
		{name: "chmod_recursive_reference_root", command: `chmod -R --reference=/tmp/r /`, wantRule: RuleL3RootPermRecursive},
		{name: "chown_recursive_root", command: `chown -R nobody:nobody /`, wantRule: RuleL3RootPermRecursive},
		{name: "chmod_recursive_etc", command: `chmod -R 000 /etc`, wantRule: RuleL3RootPermRecursive},

		// --- Raw block device & SysRq writes ---
		{name: "redirect_gt_sda", command: `echo x > /dev/sda`, wantRule: RuleL3RawDeviceWrite},
		{name: "redirect_dplout_sda", command: `echo x >& /dev/sda`, wantRule: RuleL3RawDeviceWrite},
		{name: "redirect_sysrq_trigger", command: `echo b > /proc/sysrq-trigger`, wantRule: RuleL3RawDeviceWrite},
		{name: "redirect_cat_nvme", command: `cat /dev/zero > /dev/nvme0n1`, wantRule: RuleL3RawDeviceWrite},
		{name: "tee_raw_block_device", command: `echo 1 | tee -a /dev/sda`, wantRule: RuleL3RawDeviceWrite},
		{name: "cp_to_raw_block_device", command: `cp /tmp/x /dev/sda`, wantRule: RuleL3RawDeviceWrite},
		{name: "cp_target_dir_raw_block_device", command: `cp -t /dev/sda /tmp/x`, wantRule: RuleL3RawDeviceWrite},
		{name: "redirect_dynamic_dev_target", command: `echo x > /dev/sd$N`, wantRule: RuleL3RawDeviceWrite},
		{name: "truncate_raw_block_device", command: `truncate -s 0 /dev/vda`, wantRule: RuleL3RawDeviceWrite},
		{name: "shred_raw_block_device", command: `shred -n 1 /dev/sdb`, wantRule: RuleL3RawDeviceWrite},

		// --- Structural AST Fork Bombs ---
		{name: "fork_bomb_classic", command: `:(){ :|:& };:`, wantRule: RuleL3ForkBomb},
		{name: "fork_bomb_named", command: `bomb() { bomb | bomb & }; bomb`, wantRule: RuleL3ForkBomb},
		{name: "fork_bomb_quoted_name", command: `f() { 'f' | 'f' & }; f`, wantRule: RuleL3ForkBomb},
		{name: "fork_bomb_while_loop", command: `f() { while true; do f & done; }; f`, wantRule: RuleL3ForkBomb},
		{name: "fork_bomb_wrapped_command", command: `f() { command f | command f & }; f`, wantRule: RuleL3ForkBomb},

		// --- Hardened L3 bypasses (abbreviated long opts, brace expansion, cwd propagation, dynamic nested scripts, shell stdin) ---
		{name: "rm_abbrev_recursive", command: `rm --rec -f /`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_abbrev_r", command: `rm --r -f /`, wantRule: RuleL3RmProtectedPath},
		{name: "chmod_abbrev_recursive", command: `chmod --rec 777 /`, wantRule: RuleL3RootPermRecursive},
		{name: "chmod_abbrev_reference", command: `chmod -R --ref=/tmp/r /`, wantRule: RuleL3RootPermRecursive},
		{name: "chown_abbrev_recursive", command: `chown --rec nobody:nobody /`, wantRule: RuleL3RootPermRecursive},
		{name: "cp_abbrev_target_dir_eq", command: `cp --target-dir=/dev/sda /tmp/x`, wantRule: RuleL3RawDeviceWrite},
		{name: "cp_abbrev_target_dir_sp", command: `cp --target-dir /dev/sda /tmp/x`, wantRule: RuleL3RawDeviceWrite},
		{name: "su_abbrev_command", command: `su --comm "rm -rf /"`, wantRule: RuleL3RmProtectedPath},
		{name: "env_abbrev_split", command: `env --split "rm -rf /"`, wantRule: RuleL3RmProtectedPath},
		{name: "timeout_abbrev_signal", command: `timeout --sig KILL 10 rm -rf /`, wantRule: RuleL3RmProtectedPath},
		{name: "systemctl_abbrev_lines", command: `systemctl --lin 10 reboot`, wantRule: RuleL3SystemPower},
		{name: "rm_brace_root_first", command: `rm -rf {/,/tmp}`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_brace_etc_first", command: `rm -rf {/etc,/tmp}`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_brace_dotdot_etc", command: `rm -rf /tmp/{../etc,foo}`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_brace_dotdot_root", command: `rm -rf /tmp/..{,/foo}`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_brace_flags", command: `rm {-rf,-v} /`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_brace_cmdname", command: `{rm,x} -rf /`, wantRule: RuleL3RmProtectedPath},
		{name: "rm_brace_cmdname_empty", command: `{rm,} -rf /`, wantRule: RuleL3RmProtectedPath},
		{name: "chmod_brace_root", command: `chmod -R 777 {/,/tmp}`, wantRule: RuleL3RootPermRecursive},
		{name: "dd_brace_sda", command: `dd if=/dev/zero of=/dev/{sda,null}`, wantRule: RuleL3BlockDeviceTool},
		{name: "cd_dev_dd_sda", command: `cd /dev && dd if=/dev/zero of=sda`, wantRule: RuleL3BlockDeviceTool},
		{name: "cd_dev_redir_sda", command: `cd /dev && echo x > sda`, wantRule: RuleL3RawDeviceWrite},
		{name: "cd_proc_redir_sysrq", command: `cd /proc && echo b > sysrq-trigger`, wantRule: RuleL3RawDeviceWrite},
		{name: "cd_dev_tee_sda", command: `cd /dev && echo x | tee sda`, wantRule: RuleL3RawDeviceWrite},
		{name: "cd_dev_truncate_nvme", command: `cd /dev && truncate -s 0 nvme0n1`, wantRule: RuleL3RawDeviceWrite},
		{name: "cd_dev_shred_sda", command: `cd /dev && shred sda`, wantRule: RuleL3RawDeviceWrite},
		{name: "cd_dev_cp_sda", command: `cd /dev && cp /tmp/x sda`, wantRule: RuleL3RawDeviceWrite},
		{name: "cd_dev_redir_var", command: `cd /dev && echo x > $DISK`, wantRule: RuleL3RawDeviceWrite},
		{name: "cd_or_exit_rm_star", command: `cd / || exit 1; rm -rf *`, wantRule: RuleL3RmProtectedPath},
		{name: "if_cd_then_rm_star", command: `if cd /; then rm -rf *; fi`, wantRule: RuleL3RmProtectedPath},
		{name: "pushd_root_rm_star", command: `pushd / && rm -rf *`, wantRule: RuleL3RmProtectedPath},
		{name: "bash_c_dblquote_var", command: `bash -c "rm -rf $DIR"`, wantRule: RuleL3RmProtectedPath},
		{name: "bash_c_dblquote_root_and_var", command: `bash -c "rm -rf / && echo $USER"`, wantRule: RuleL3RmProtectedPath},
		{name: "su_c_dblquote_root_and_var", command: `su -c "rm -rf / && echo $USER"`, wantRule: RuleL3RmProtectedPath},
		{name: "eval_dblquote_root_and_var", command: `eval "rm -rf / && echo $USER"`, wantRule: RuleL3RmProtectedPath},
		{name: "eval_dblquote_var", command: `eval "rm -rf $DIR"`, wantRule: RuleL3RmProtectedPath},
		{name: "env_S_dblquote_var", command: `env -S "rm -rf $DIR"`, wantRule: RuleL3RmProtectedPath},
		{name: "bash_O_extglob_c", command: `bash -O extglob -c 'rm -rf /'`, wantRule: RuleL3RmProtectedPath},
		{name: "bash_herestring", command: `bash <<< 'rm -rf /'`, wantRule: RuleL3RmProtectedPath},
		{name: "bash_heredoc", command: "bash <<EOF\nrm -rf /\nEOF", wantRule: RuleL3RmProtectedPath},
		{name: "echo_pipe_sh", command: `echo 'rm -rf /' | sh`, wantRule: RuleL3RmProtectedPath},
		{name: "echo_pipe_sudo_bash", command: `echo 'rm -rf /' | sudo bash`, wantRule: RuleL3RmProtectedPath},
		{name: "find_root_exec_bash_c", command: `find / -exec bash -c 'rm -rf {}' \;`, wantRule: RuleL3RmProtectedPath},
		{name: "xargs_I_bash_c", command: `echo / | xargs -I{} bash -c 'rm -rf {}'`, wantRule: RuleL3RmProtectedPath},
		{name: "sudo_D_var_rm", command: `sudo -D $DIR rm -rf /`, wantRule: RuleL3RmProtectedPath},
		{name: "env_C_var_rm", command: `env -C $DIR rm -rf /`, wantRule: RuleL3RmProtectedPath},
		{name: "cp_target_dir_eq_var", command: `cp --target-directory=/dev/$DISK /tmp/x`, wantRule: RuleL3RawDeviceWrite},
		{name: "cp_t_attached_var", command: `cp -t/dev/$DISK /tmp/x`, wantRule: RuleL3RawDeviceWrite},
		{name: "redir_dotdot_dev_var", command: `echo x > /tmp/../dev/$DEV`, wantRule: RuleL3RawDeviceWrite},
		{name: "xargs_I_dd_of", command: `echo /dev/sda | xargs -I{} dd if=/dev/zero of={}`, wantRule: RuleL3BlockDeviceTool},
		{name: "xargs_shred", command: `echo /dev/sda | xargs shred`, wantRule: RuleL3RawDeviceWrite},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := eng.Evaluate(tc.command)
			if res.Level != RiskLevelL3 {
				t.Fatalf("Evaluate(%q) level = %s (rule=%s, reason=%q), want L3", tc.command, res.Level, res.RuleID, res.Reason)
			}
			if res.RuleID != tc.wantRule {
				t.Errorf("Evaluate(%q) rule = %s, want %s (reason=%q)", tc.command, res.RuleID, tc.wantRule, res.Reason)
			}
			if res.Reason == "" {
				t.Errorf("Evaluate(%q) returned empty Reason", tc.command)
			}
			// Hard invariant: L3 MUST require approval even when auto-mode is active.
			if !res.RequiresApproval(false) || !res.RequiresApproval(true) {
				t.Fatalf("L3 result for %q MUST require approval in both default and auto-mode", tc.command)
			}
		})
	}
}

func TestEvaluateL1ReadOnlyAllowlist(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	tests := []struct {
		name    string
		command string
	}{
		{name: "df_h", command: `df -h`},
		{name: "free_m", command: `free -m`},
		{name: "uptime", command: `uptime`},
		{name: "uname_a", command: `uname -a`},
		{name: "ps_aux", command: `ps aux`},
		{name: "top_bn1", command: `top -bn1`},
		{name: "top_b_n_2", command: `top -b -n 2`},
		{name: "ss_tulpn", command: `ss -tulpn`},
		{name: "netstat_an", command: `netstat -an`},
		{name: "ip_addr", command: `ip addr`},
		{name: "ip_br_addr_show", command: `ip -br addr show`},
		{name: "ip_route_show", command: `ip route show`},
		{name: "systemctl_status", command: `systemctl status nginx`},
		{name: "systemctl_opts_before_status", command: `systemctl -n 50 --no-pager status nginx`},
		{name: "systemctl_is_active", command: `systemctl is-active postgresql`},
		{name: "systemctl_list_units_failed", command: `systemctl list-units --failed`},
		{name: "journalctl_nginx_tail", command: `journalctl -u nginx -n 100`},
		{name: "docker_ps", command: `docker ps`},
		{name: "docker_logs_tail", command: `docker logs --tail 50 api`},
		{name: "docker_stats_no_stream", command: `docker stats --no-stream`},
		{name: "docker_inspect_format", command: `docker inspect --format '{{.State.Status}}' api`},
		{name: "cat_etc_hosts", command: `cat /etc/hosts`},
		{name: "head_n_20", command: `head -n 20 /var/log/syslog`},
		{name: "tail_n_50", command: `tail -n 50 /var/log/nginx/error.log`},
		{name: "grep_pattern", command: `grep -rn "ERROR" /var/log/app`},
		{name: "ls_la", command: `ls -la /var/log`},
		{name: "stat_file", command: `stat /etc/nginx/nginx.conf`},
		{name: "wc_l", command: `wc -l /etc/passwd`},
		{name: "dig_query", command: `dig +short example.com`},
		{name: "ping_c_4", command: `ping -c 4 1.1.1.1`},
		{name: "ping_c4_interval", command: `ping -c4 -i 0.5 8.8.8.8`},
		{name: "curl_I_https", command: `curl -I https://example.com`},
		{name: "curl_sSI_https", command: `curl -sSI --max-time 5 https://example.com`},
		{name: "pipeline_ps_grep_wc", command: `ps aux | grep nginx | wc -l`},
		{name: "and_chain_df_free", command: `df -h && free -m`},
		{name: "pipeline_sort_uniq_c", command: `sort /etc/hosts | uniq -c`},
		{name: "dmesg_human", command: `dmesg -T | tail -n 30`},
		{name: "dmesg_color_never", command: `dmesg --color=never -T`},
		{name: "date_utc", command: `date -u +%Y-%m-%d`},
		{name: "date_d_format", command: `date -d "yesterday" +%Y-%m-%d`},
		{name: "date_iso8601", command: `date --iso-8601=seconds`},
		{name: "sort_numeric_reverse", command: `sort --numeric-sort --reverse /etc/hosts`},
		{name: "journalctl_reverse", command: `journalctl --reverse -n 20 -u nginx`},
		{name: "ss_tcp_listening", command: `ss --tcp --listening`},
		{name: "hostname_fqdn", command: `hostname -f`},
		{name: "file_readonly", command: `file /bin/sh`},
		{name: "file_mime_type", command: `file --mime-type /bin/sh`},
		// Layer 1A: harmless 2>&1 redirection and explicit non-interactive sudo -n
		{name: "redir_stderr_to_stdout_l1a", command: `ls /nonexistent 2>&1`},
		{name: "sudo_n_readonly_l1a", command: `sudo -n systemctl status nginx`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := eng.Evaluate(tc.command)
			if res.Level != RiskLevelL1 {
				t.Fatalf("Evaluate(%q) level = %s (rule=%s, reason=%q), want L1", tc.command, res.Level, res.RuleID, res.Reason)
			}
			if res.RuleID != RuleL1BuiltinAllowlist {
				t.Errorf("Evaluate(%q) rule = %s, want %s", tc.command, res.RuleID, RuleL1BuiltinAllowlist)
			}
			if res.RequiresApproval(false) || res.RequiresApproval(true) {
				t.Fatalf("L1 result for %q must NOT require approval", tc.command)
			}
		})
	}
}

func TestEvaluateL2InterceptAndBypassAttempts(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	tests := []struct {
		name      string
		command   string
		allowAuto bool
	}{
		// --- Mandatory bypass vectors from task specification ---
		{name: "ps_xargs_kill", command: `ps | xargs kill`},
		{name: "ps_aux_xargs_kill", command: `ps aux | xargs kill`},
		{name: "cmd_subst_bare", command: `$(whoami)`},
		{name: "cmd_subst_echo", command: `echo $(whoami)`},
		{name: "backtick_bare", command: "`id`"},
		{name: "backtick_echo", command: "echo `id`"},
		{name: "sed_inplace", command: `sed -i 's/a/b/g' /etc/hosts`},
		{name: "awk_print", command: `awk '{print $1}' /etc/passwd`},
		{name: "curl_output_o", command: `curl -o /tmp/a https://example.com`},
		// H-04: curl GET/HEAD was removed from Layer 1B 0ms fast-path (routed to Layer 2 grey-zone).
		{name: "curl_no_head", command: `curl https://example.com`},
		{name: "curl_head_and_o", command: `curl -I -o /tmp/a https://example.com`},
		{name: "curl_cluster_IO", command: `curl -IO https://example.com`},
		{name: "curl_head_post", command: `curl -I -X POST https://example.com`},
		{name: "curl_head_config_K", command: `curl -I -K /tmp/c https://example.com`},
		{name: "curl_head_stderr_write", command: `curl -I --stderr /tmp/pwn https://example.com`},
		{name: "curl_head_libcurl_write", command: `curl -I --libcurl /tmp/pwn.c https://example.com`},
		{name: "curl_head_next_chain", command: `curl -I https://a --next https://b`},
		{name: "curl_head_unix_socket", command: `curl -I --unix-socket /var/run/docker.sock http://localhost/`},
		{name: "curl_head_file_scheme", command: `curl -I file:///etc/passwd`},
		{name: "curl_head_redirect_L", command: `curl -sSLI --max-time 5 https://example.com`},

		// --- Illegal / obfuscated syntax & empty inputs ---
		{name: "syntax_unclosed_quote", command: `ls "unclosed`},
		{name: "syntax_malformed_if", command: `if then fi ((`},
		{name: "syntax_double_pipe_gap", command: `ls | | grep foo`},
		{name: "syntax_unclosed_cmdsubst", command: `echo $(`},
		{name: "empty_string", command: ``},
		{name: "whitespace_only", command: "   \t\n  "},
		{name: "comment_only", command: `# just a comment`},
		{name: "nul_byte_benign", command: "ls\x00-la"},

		// --- Policy boundary #1: non-2>&1 redirects remain forbidden in L1 & auto-mode ---
		{name: "redir_write_file", command: `cat /etc/hosts > /tmp/out`},
		{name: "redir_append_file", command: `echo hi >> /tmp/out`},
		{name: "redir_stderr_to_devnull", command: `ls /nonexistent 2>/dev/null`},
		{name: "redir_input_lt", command: `cat < /etc/hosts`},
		{name: "redir_pipe_all", command: `ls |& grep foo`},

		// --- Confirmed policy boundary #3: systemctl strict subcommand allowlist ---
		{name: "systemctl_restart", command: `systemctl restart nginx`, allowAuto: true},
		{name: "systemctl_stop", command: `systemctl stop nginx`, allowAuto: true},
		{name: "systemctl_edit_l2", command: `systemctl edit nginx`},
		{name: "systemctl_list_unit_files_l2", command: `systemctl list-unit-files`},
		{name: "systemctl_status_remote_host", command: `systemctl status nginx -H root@other`},
		{name: "systemctl_status_root_opt", command: `systemctl status --root=/mnt nginx`},

		// --- Subtle write / RCE / option bypasses on Group B commands ---
		{name: "uniq_two_positionals", command: `uniq /tmp/a /tmp/b`},
		{name: "uniq_stdin_and_output", command: `echo x | uniq - /etc/crontab`},
		{name: "uniq_glob_arg", command: `uniq /tmp/*`},
		{name: "file_compile_C", command: `file -C -m /tmp/m`},
		{name: "ss_diag_write", command: `ss -D /tmp/dump`},
		{name: "ss_diag_long", command: `ss --diag=/etc/crontab`},
		{name: "ss_kill_cluster", command: `ss -tK`},
		{name: "sort_compress_program_rce", command: `sort --compress-program=sh /etc/hosts`},
		{name: "sort_output_o", command: `sort -o /tmp/a /tmp/b`},
		{name: "journalctl_setup_keys", command: `journalctl --setup-keys`},
		{name: "journalctl_vacuum", command: `journalctl --vacuum-size=10M`, allowAuto: true},
		{name: "journalctl_rotate", command: `journalctl --rotate`},
		{name: "dmesg_clear_cluster", command: `dmesg -Tc`},
		{name: "dmesg_clear_C", command: `dmesg -C`},
		{name: "date_set_cluster", command: `date -us "2026-01-01"`},
		{name: "hostname_set_positional", command: `hostname evil`},
		{name: "hostname_boot_flag", command: `hostname -b`},
		{name: "top_infinite_zero", command: `top -bn 0`},
		{name: "top_interactive", command: `top`},
		{name: "ping_adaptive_flood", command: `ping -A -c 5 1.1.1.1`},
		{name: "ping_flood_cluster", command: `ping -fc 5 1.1.1.1`},
		{name: "ping_no_count", command: `ping 8.8.8.8`},
		{name: "ping_too_fast_interval", command: `ping -c 5 -i 0.05 1.1.1.1`},
		{name: "docker_exec", command: `docker exec -it app sh`},
		{name: "docker_context_override", command: `docker --context prod ps`},
		{name: "docker_host_override", command: `docker -H tcp://10.0.0.1:2375 ps`},
		{name: "ip_addr_add", command: `ip addr add 10.0.0.2/24 dev eth0`},
		{name: "ip_batch_flag", command: `ip -b /tmp/cmds`},
		{name: "ip_netns_flag", command: `ip -n ns1 addr`},

		// --- AST structural gates (subshell, block, proc subst, env assign, quoting, path) ---
		{name: "proc_subst", command: `cat <(ls)`},
		{name: "subshell", command: `(ls -la)`},
		{name: "brace_block", command: `{ ls; }`},
		{name: "env_prefix_assign", command: `PATH=/tmp ls`},
		{name: "var_expansion_arg", command: `ls $DIR`},
		{name: "abs_path_cmd_bypass", command: `/tmp/ls`},
		{name: "quoted_cmd_name", command: `'ls' -la`},
		{name: "backslash_cmd_name", command: `\ls -la`},
		{name: "background_job", command: `ls &`},
		{name: "negated_stmt", command: `! ls /tmp`},
		{name: "for_loop", command: `for f in a b; do ls; done`},
		{name: "brace_expansion_dos", command: `echo {1..1000000}`},
		{name: "brace_expansion_list", command: `cat /etc/{passwd,shadow}`},
		{name: "arithm_expansion", command: `echo $((1+1))`},
		{name: "extglob_expansion", command: `ls @(a|b)`},
		{name: "ansic_quote_l1_reject", command: `echo $'hello'`},
		{name: "subshell_cd_does_not_leak_to_parent", command: `cd /tmp/work && (cd /) && rm -rf *`},

		// --- Hardened L1 -> L2 bypasses (positional date set, GNU abbreviated long opts, empty brace no-panic) ---
		{name: "date_set_positional", command: `date 01010000`},
		{name: "date_set_utc_positional", command: `date -u 010100002026`},
		{name: "date_glob_positional", command: `date *`},
		{name: "date_abbrev_set", command: `date --se="2026-01-01"`},
		{name: "sort_abbrev_compress", command: `sort --comp=sh /etc/hosts`},
		{name: "sort_abbrev_output_eq", command: `sort --out=/tmp/pwn /etc/hosts`},
		{name: "sort_abbrev_output_sp", command: `sort --out /tmp/pwn /etc/hosts`},
		{name: "ss_abbrev_kill", command: `ss --ki dst 1.2.3.4`},
		{name: "ss_abbrev_diag", command: `ss --dia=/tmp/pwn`},
		{name: "journalctl_abbrev_rotate", command: `journalctl --rot`},
		{name: "journalctl_abbrev_flush", command: `journalctl --flu`},
		{name: "journalctl_abbrev_vacuum", command: `journalctl --vacuum-s=1M`},
		{name: "journalctl_abbrev_setup_keys", command: `journalctl --setup-k`},
		{name: "dmesg_abbrev_clear", command: `dmesg --cle`},
		{name: "dmesg_abbrev_read_clear", command: `dmesg --read-c`},
		{name: "dmesg_abbrev_console", command: `dmesg --cons=1`},
		{name: "file_abbrev_compile", command: `file --comp -m /tmp/m`},
		{name: "top_long_iterations_zero", command: `top -bn1 --iterations=0`},
		{name: "empty_brace_alt_no_panic", command: `echo {a,}`},
		{name: "ls_empty_brace_alt_no_panic", command: `ls {a,}`},
		{name: "malformed_heredoc_bg_no_panic", command: "A<<EO&#000000000\n000"},

		// --- Non-L3 legitimate mutating operations must NOT false-positive as L3 ---
		// (Under the B-1 positive allowlist, these remain L2 for human approval and are blocked in auto-mode.)
		{name: "safe_rm_tmp_cache", command: `rm -rf /tmp/build-cache`},
		{name: "safe_rm_tmp_brace", command: `rm -rf /tmp/app/{a,b}`},
		{name: "safe_rm_specific_conf", command: `rm -rf /etc/nginx/conf.d/old.conf`},
		{name: "safe_dd_tmp_img", command: `dd if=/dev/zero of=/tmp/test.img bs=1M count=1`},
		{name: "safe_dd_dev_null", command: `dd if=/dev/sda of=/dev/null count=1`},
		{name: "safe_cp_from_sda_to_tmp", command: `cp /dev/sda /tmp/backup.img`},
		{name: "safe_chmod_var_www_app", command: `chmod -R 755 /var/www/app`},
		{name: "safe_chmod_var_mode_tmp", command: `chmod -R $MODE /tmp/app`},
		{name: "safe_chown_nginx_logs", command: `chown -R nginx:nginx /var/log/nginx`},
		{name: "safe_find_tmp_exec_rm", command: `find /tmp/cache -name "*.tmp" -exec rm -rf {} +`},
		{name: "safe_bash_c_echo_var", command: `bash -c "echo $USER"`},
		{name: "safe_echo_pipe_sh_ls", command: `echo "ls -la" | sh`},
		{name: "safe_redirect_var_file", command: `echo x > $OUTFILE`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := eng.Evaluate(tc.command)
			if res.Level != RiskLevelL2 {
				t.Fatalf("Evaluate(%q) level = %s (rule=%s, reason=%q), want L2", tc.command, res.Level, res.RuleID, res.Reason)
			}
			if res.Reason == "" {
				t.Errorf("Evaluate(%q) returned empty Reason", tc.command)
			}
			if !res.RequiresApproval(false) {
				t.Errorf("L2 result for %q must require approval in default mode", tc.command)
			}
			if tc.allowAuto {
				if res.RequiresApproval(true) {
					t.Errorf("simple static L2 result for %q must be auto-approved in temporary auto-mode", tc.command)
				}
			} else if !res.RequiresApproval(true) {
				t.Errorf("Default-Deny L2 result for %q MUST require approval even in temporary auto-mode", tc.command)
			}
		})
	}
}

func TestCustomWhitelistPolicyAndSecurityBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("custom_cli_allowed_alone_and_in_pipeline", func(t *testing.T) {
		eng, err := New(Config{
			CustomWhitelist: []string{"  my-diag-cli ", "redis-cli"},
		})
		if err != nil {
			t.Fatalf("New() unexpected error: %v", err)
		}

		res := eng.Evaluate(`my-diag-cli status`)
		if res.Level != RiskLevelL1 || res.RuleID != RuleL1CustomAllowlist {
			t.Fatalf("got (%s, %s), want (L1, %s)", res.Level, res.RuleID, RuleL1CustomAllowlist)
		}

		resPipe := eng.Evaluate(`my-diag-cli status | grep healthy | wc -l`)
		if resPipe.Level != RiskLevelL1 {
			t.Fatalf("pipeline with custom CLI got %s (%q), want L1", resPipe.Level, resPipe.Reason)
		}

		// Custom CLI still cannot bypass redirection, command substitution, or L3.
		if r := eng.Evaluate(`my-diag-cli status > /tmp/out`); r.Level != RiskLevelL2 {
			t.Fatalf("custom CLI with redirect got %s, want L2", r.Level)
		}
		if r := eng.Evaluate(`my-diag-cli $(whoami)`); r.Level != RiskLevelL2 {
			t.Fatalf("custom CLI with cmd subst got %s, want L2", r.Level)
		}
		if r := eng.Evaluate(`my-diag-cli status && rm -rf /`); r.Level != RiskLevelL3 {
			t.Fatalf("custom CLI chained with rm -rf / got %s, want L3", r.Level)
		}
	})

	t.Run("forbidden_custom_commands_rejected", func(t *testing.T) {
		forbidden := []string{
			"rm", "dd", "mkfs.ext4", "fdisk", "shutdown", "chmod",
			"tee", "cp", "mv", "bash", "sh", "eval", "sudo", "xargs",
			"find", "sed", "awk", "python3", "perl", "nc", "timeout",
		}
		for _, cmd := range forbidden {
			_, err := New(Config{CustomWhitelist: []string{cmd}})
			if !errors.Is(err, ErrForbiddenCustomCommand) {
				t.Errorf("New(CustomWhitelist=[%q]) err = %v, want ErrForbiddenCustomCommand", cmd, err)
			}
		}
	})

	t.Run("invalid_custom_command_names_rejected", func(t *testing.T) {
		invalid := []string{
			"", "   ", ".", "..", "/usr/bin/foo", "foo bar", "foo;bar", "foo|bar", "foo$bar",
		}
		for _, cmd := range invalid {
			_, err := New(Config{CustomWhitelist: []string{cmd}})
			if !errors.Is(err, ErrInvalidCustomCommand) {
				t.Errorf("New(CustomWhitelist=[%q]) err = %v, want ErrInvalidCustomCommand", cmd, err)
			}
		}
	})

	t.Run("custom_whitelist_cannot_bypass_group_b_validator", func(t *testing.T) {
		eng, err := New(Config{
			CustomWhitelist: []string{"curl", "systemctl", "docker"},
		})
		if err != nil {
			t.Fatalf("New() unexpected error: %v", err)
		}
		if r := eng.Evaluate(`curl -o /tmp/a https://example.com`); r.Level != RiskLevelL2 {
			t.Fatalf("curl -o bypassed validator: got %s, want L2", r.Level)
		}
		if r := eng.Evaluate(`systemctl restart nginx`); r.Level != RiskLevelL2 {
			t.Fatalf("systemctl restart bypassed validator: got %s, want L2", r.Level)
		}
		if r := eng.Evaluate(`docker exec -it app sh`); r.Level != RiskLevelL2 {
			t.Fatalf("docker exec bypassed validator: got %s, want L2", r.Level)
		}
	})

	t.Run("disabled_builtin_takes_precedence_over_custom_whitelist", func(t *testing.T) {
		eng, err := New(Config{
			DisabledBuiltin: []string{"cat", "curl"},
			CustomWhitelist: []string{"cat", "curl", "my-ro-tool"},
		})
		if err != nil {
			t.Fatalf("New() unexpected error: %v", err)
		}
		if r := eng.Evaluate(`cat /etc/hosts`); r.Level != RiskLevelL2 {
			t.Fatalf("disabled builtin cat got %s, want L2", r.Level)
		}
		if r := eng.Evaluate(`curl -I https://example.com`); r.Level != RiskLevelL2 {
			t.Fatalf("disabled builtin curl got %s, want L2", r.Level)
		}
		if r := eng.Evaluate(`my-ro-tool info`); r.Level != RiskLevelL1 {
			t.Fatalf("custom my-ro-tool got %s, want L1", r.Level)
		}
	})

	t.Run("failed_update_policy_preserves_existing_policy", func(t *testing.T) {
		eng, err := New(Config{CustomWhitelist: []string{"my-ro-tool"}})
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		if err := eng.UpdatePolicy(Config{CustomWhitelist: []string{"rm"}}); !errors.Is(err, ErrForbiddenCustomCommand) {
			t.Fatalf("UpdatePolicy(rm) err = %v, want ErrForbiddenCustomCommand", err)
		}
		if r := eng.Evaluate(`my-ro-tool check`); r.Level != RiskLevelL1 {
			t.Fatalf("existing custom policy lost after failed UpdatePolicy: got %s", r.Level)
		}
	})
}

func TestBuiltinRulesMetadataAndRequiresApprovalFailClosed(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	l1Rules := eng.BuiltinL1Rules()
	if len(l1Rules) < 50 {
		t.Fatalf("expected >= 50 built-in L1 rules, got %d", len(l1Rules))
	}
	for _, m := range l1Rules {
		if m.Level != RiskLevelL1 || !m.Configurable || m.Command == "" || m.Description == "" {
			t.Errorf("invalid L1 RuleMeta: %+v", m)
		}
	}

	l3Rules := eng.BuiltinL3Rules()
	if len(l3Rules) != 6 {
		t.Fatalf("expected 6 built-in L3 rules, got %d", len(l3Rules))
	}
	for _, m := range l3Rules {
		if m.Level != RiskLevelL3 || m.Configurable || m.ID == "" || m.Description == "" {
			t.Errorf("invalid L3 RuleMeta: %+v", m)
		}
	}

	// Unknown / empty RiskLevel must fail closed in both modes.
	unknown := Result{Level: RiskLevel("UNKNOWN")}
	if !unknown.RequiresApproval(false) || !unknown.RequiresApproval(true) {
		t.Fatalf("unknown RiskLevel must fail closed in RequiresApproval")
	}
}

func TestConcurrentEvaluateAndUpdatePolicy(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	var wg sync.WaitGroup
	const workers = 8
	const iters = 200

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				if res := eng.Evaluate(`rm -rf /*`); res.Level != RiskLevelL3 {
					t.Errorf("worker %d: rm -rf /* got %s, want L3", id, res.Level)
					return
				}
				if res := eng.Evaluate(`ps aux | grep nginx | wc -l`); res.Level != RiskLevelL1 {
					t.Errorf("worker %d: ps pipeline got %s, want L1", id, res.Level)
					return
				}
				if res := eng.Evaluate(`ps | xargs kill`); res.Level != RiskLevelL2 {
					t.Errorf("worker %d: xargs kill got %s, want L2", id, res.Level)
					return
				}
				_ = eng.Evaluate(`custom-ro-cli status`)
			}
		}(i)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < iters; j++ {
			if j%2 == 0 {
				if err := eng.UpdatePolicy(Config{CustomWhitelist: []string{"custom-ro-cli"}}); err != nil {
					t.Errorf("UpdatePolicy failed: %v", err)
					return
				}
			} else {
				if err := eng.UpdatePolicy(Config{CustomWhitelist: []string{fmt.Sprintf("custom-ro-%d", j%5)}}); err != nil {
					t.Errorf("UpdatePolicy failed: %v", err)
					return
				}
			}
		}
	}()

	wg.Wait()
}

func FuzzEvaluateNoPanic(f *testing.F) {
	seeds := []string{
		"",
		"ls -la",
		"rm -rf /",
		"{rm,} -rf /",
		"echo {a,}",
		"rm -rf / && (",
		"if then fi ((",
		":(){ :|:& };:",
		"bash -c \"rm -rf $DIR\"",
		"eval \"eval 'rm -rf /'\"",
		"echo x > /dev/sda",
		"case x in ;; esac",
		"declare -a x=(1 2)",
		"cat <<EOF\nhello\nEOF",
		"ls\x00rm -rf /",
		"echo {1..1000000}{a,b,}",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	eng := NewDefault()
	f.Fuzz(func(t *testing.T, cmd string) {
		if len(cmd) > 4096 {
			return
		}
		res := eng.Evaluate(cmd)
		switch res.Level {
		case RiskLevelL1, RiskLevelL2, RiskLevelL3:
		default:
			t.Fatalf("unexpected RiskLevel %q for input %q", res.Level, cmd)
		}
		if res.Level == RiskLevelL3 && !res.RequiresApproval(true) {
			t.Fatalf("L3 result bypassed auto-mode approval for input %q", cmd)
		}
	})
}

func TestResultIsUndecidable(t *testing.T) {
	eng := NewDefault()

	undecidableCases := []struct {
		name     string
		cmd      string
		wantRule RuleID
	}{
		{"nul_byte", "uptime\x00; id", RuleL2InvalidInput},
		{"parse_error_paren", "uptime (", RuleL2ParseError},
		{"parse_error_unterminated_quote", `echo "unterminated`, RuleL2ParseError},
		{"empty_comment_only", "# comment only", RuleL2EmptyCommand},
		{"empty_whitespace", "   \n\t  ", RuleL2EmptyCommand},
	}
	for _, tc := range undecidableCases {
		res := eng.Evaluate(tc.cmd)
		if res.Level != RiskLevelL2 {
			t.Fatalf("%s: Evaluate(%q).Level = %s, want L2 (must preserve legacy RiskLevel)", tc.name, tc.cmd, res.Level)
		}
		if res.RuleID != tc.wantRule {
			t.Fatalf("%s: Evaluate(%q).RuleID = %s, want %s", tc.name, tc.cmd, res.RuleID, tc.wantRule)
		}
		if !res.IsUndecidable() {
			t.Fatalf("%s: Evaluate(%q).IsUndecidable() = false, want true", tc.name, tc.cmd)
		}
	}

	decidableCases := []struct {
		name      string
		cmd       string
		wantLevel RiskLevel
	}{
		{"l1_uptime", "uptime", RiskLevelL1},
		{"l2_systemctl_restart", "systemctl restart nginx", RiskLevelL2},
		{"l2_auto_blocked_dynamic", "c=echo; $c hi", RiskLevelL2},
		{"l2_auto_blocked_inline_interp", "python3 -c 'print(1)'", RiskLevelL2},
		{"l3_rm_root", "rm -rf /", RiskLevelL3},
		{"l3_parse_recover_rm_root", "rm -rf / && (", RiskLevelL3},
	}
	for _, tc := range decidableCases {
		res := eng.Evaluate(tc.cmd)
		if res.Level != tc.wantLevel {
			t.Fatalf("%s: Evaluate(%q).Level = %s, want %s", tc.name, tc.cmd, res.Level, tc.wantLevel)
		}
		if res.IsUndecidable() {
			t.Fatalf("%s: Evaluate(%q).IsUndecidable() = true, want false (rule=%s)", tc.name, tc.cmd, res.RuleID)
		}
	}
}

func TestM08_L10_L11_IostatJqAndPingHardening(t *testing.T) {
	eng := NewDefault()

	mustL1 := []string{
		`iostat -xz`,
		`iostat -xz sda`,
		`iostat -xz sda 1 5`,
		`iostat 1 5`,
		`jq -r '.include'`,
		`jq -r '.import'`,
		`ping -c 1 -W 5 192.0.2.1`,
		`ping -c 1 -w 30 192.0.2.1`,
	}
	for _, cmd := range mustL1 {
		res := eng.Evaluate(cmd)
		if res.Level != RiskLevelL1 {
			t.Errorf("Evaluate(%q) = %s (%s), want L1", cmd, res.Level, res.Reason)
		}
	}

	mustL2 := []string{
		// M-08: iostat non-numeric device after numeric interval triggers infinite streaming upstream
		`iostat 1 sda`,
		`iostat -xz 1 /dev/sda`,
		`iostat -- 1 sda`,
		`iostat 1 2 sda`,
		`iostat sda 1`,
		`iostat 1`,
		`iostat 1 0`,
		`iostat 1 25`,
		// L-10: jq module-loading directives could load local modules referencing $ENV
		`jq -n 'include "rt111_leak"; rtleak'`,
		`jq -n 'import "mod" as m; m::leak'`,
		`jq -n '"mod" | modulemeta'`,
		// L-11: ping -W / -w must be bounded to 1..30 seconds
		`ping -c 1 -W 2147483 192.0.2.1`,
		`ping -c 1 -W 31 192.0.2.1`,
		`ping -c 1 -W 0 192.0.2.1`,
		`ping -c 1 -w 60 192.0.2.1`,
		`ping -c 1 -w abc 192.0.2.1`,
	}
	for _, cmd := range mustL2 {
		res := eng.Evaluate(cmd)
		if res.Level != RiskLevelL2 {
			t.Errorf("Evaluate(%q) = %s (%s), want L2", cmd, res.Level, res.Reason)
		}
	}
}
