package guard

import "testing"

func TestPhase2B_L1AllowlistExpansion_Positive(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	tests := []struct {
		name    string
		command string
	}{
		// System & resource read-only
		{name: "lsmem_plain", command: `lsmem`},
		{name: "lsmem_summary", command: `lsmem --summary=only`},
		{name: "column_table", command: `df -h | column -t`},
		{name: "column_sep", command: `column -t -s : /etc/passwd | head -n 10`},
		{name: "hostnamectl_default", command: `hostnamectl`},
		{name: "hostnamectl_status", command: `hostnamectl status`},
		{name: "hostnamectl_static_status", command: `hostnamectl --no-pager --static status`},
		{name: "hostnamectl_json_short", command: `hostnamectl --json=short status`},
		{name: "findmnt_plain", command: `findmnt`},
		{name: "findmnt_df_types", command: `findmnt -D -t ext4,xfs`},
		{name: "findmnt_json_target", command: `findmnt --json -T /var/log`},
		{name: "iostat_snapshot", command: `iostat -xz`},
		{name: "iostat_bounded", command: `iostat -xz 1 3`},
		{name: "iostat_dev_bounded", command: `iostat -xm /dev/sda 1 5`},
		{name: "iostat_json_bounded", command: `iostat -o JSON 1 2`},
		{name: "mpstat_snapshot", command: `mpstat -P ALL`},
		{name: "mpstat_bounded", command: `mpstat -P ALL 1 3`},
		{name: "mpstat_json_bounded", command: `mpstat -o JSON 1 2`},
		{name: "sar_default_history", command: `sar -u`},
		{name: "sar_cpu_all_bounded", command: `sar -u ALL 1 3`},
		{name: "sar_mem_net_bounded", command: `sar -r -n DEV 1 2`},
		{name: "sar_history_file_window", command: `sar -q -f /var/log/sa/sa01 -s 08:00:00 -e 09:00:00`},

		// Logs & text read-only filtering
		{name: "tail_default", command: `tail /var/log/syslog`},
		{name: "tail_n_lines", command: `tail -n 50 /var/log/nginx/error.log`},
		{name: "tail_n_plus", command: `tail -n +10 /etc/hosts`},
		{name: "tail_legacy_num", command: `tail -50 /var/log/syslog`},
		{name: "tail_glob_path", command: `tail --lines=20 /var/log/*.log`},
		{name: "rg_basic", command: `rg -n "ERROR" /var/log/app`},
		{name: "rg_context_glob", command: `rg -i -C 2 -m 20 -g "*.log" "timeout" /var/log`},
		{name: "jq_identity", command: `jq '.'`},
		{name: "jq_field_env_allowed", command: `jq '.env'`},
		{name: "jq_nested_field_env_allowed", command: `jq '.[0].Config.Env'`},
		{name: "jq_raw_pipeline", command: `findmnt --json | jq -r '.filesystems[].target'`},

		// Systemd read-only subcommands
		{name: "systemctl_is_enabled", command: `systemctl is-enabled nginx`},
		{name: "systemctl_list_timers", command: `systemctl list-timers --all --no-pager`},
		{name: "systemctl_show_prop", command: `systemctl show nginx -p MainPID --value`},
		{name: "systemctl_cat_unit", command: `systemctl cat nginx.service --no-pager`},

		// Docker read-only subcommands & bounded flags
		{name: "docker_ps_all", command: `docker ps -a --format "{{.Names}}\t{{.Status}}"`},
		{name: "docker_images", command: `docker images --format "{{.Repository}}:{{.Tag}}"`},
		{name: "docker_logs_bounded", command: `docker logs --tail 50 --since 10m -t api`},
		{name: "docker_stats_no_stream", command: `docker stats --no-stream`},
		{name: "docker_stats_no_stream_all", command: `docker stats --no-stream -a api`},
		{name: "docker_inspect_jq", command: `docker inspect api | jq -r '.[0].State.Status'`},
		{name: "docker_network_ls", command: `docker network ls`},
		{name: "docker_network_inspect", command: `docker network inspect bridge`},
		{name: "docker_volume_ls", command: `docker volume ls -q`},
		{name: "docker_volume_inspect", command: `docker volume inspect pgdata`},

		// Safe composite read-only pipelines & chains
		{name: "pipeline_ss_grep_head", command: `ss -tulnp | grep :80 | head -n 20`},
		{name: "pipeline_journalctl_rg_tail", command: `journalctl -u nginx -n 100 --no-pager | rg -i "502|504" | tail -n 20`},
		{name: "chain_lsmem_findmnt_hostnamectl", command: `hostnamectl status && lsmem --summary=only && findmnt -D`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := eng.Evaluate(tc.command)
			if res.Level != RiskLevelL1 {
				t.Fatalf("Evaluate(%q) = %s (rule=%s reason=%q), want L1", tc.command, res.Level, res.RuleID, res.Reason)
			}
			if res.RequiresApproval(false) || res.RequiresApproval(true) {
				t.Fatalf("L1 command %q must not require approval", tc.command)
			}
		})
	}
}

func TestPhase2B_L1AllowlistExpansion_AdversarialNegative(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	tests := []struct {
		name    string
		command string
	}{
		// Write / clear / destructive / mutation flags
		{name: "dmesg_clear_short_c", command: `dmesg -c`},
		{name: "dmesg_clear_short_C", command: `dmesg -C`},
		{name: "dmesg_console_level", command: `dmesg --console-level=1`},
		{name: "journalctl_rotate", command: `journalctl --rotate`},
		{name: "journalctl_flush", command: `journalctl --flush`},
		{name: "sort_output_passwd", command: `sort -o /etc/passwd /tmp/evil`},
		{name: "sar_write_binary_short_o", command: `sar -o /tmp/dump.sa 1 2`},
		{name: "sar_write_binary_cluster", command: `sar -uo /tmp/dump.sa 1 2`},
		{name: "sar_write_binary_long", command: `sar --output=/tmp/dump.sa`},
		{name: "sar_abbrev_output", command: `sar --out /tmp/dump.sa`},
		{name: "sar_sadc_disallowed", command: `sar --sadc`},
		{name: "iostat_bad_o_target", command: `iostat -o /tmp/out 1 2`},
		{name: "mpstat_bad_o_target", command: `mpstat -o /tmp/out 1 2`},

		// Long-blocking / infinite watch flags
		{name: "tail_follow_short_f", command: `tail -f /var/log/syslog`},
		{name: "tail_follow_short_F", command: `tail -F /var/log/syslog`},
		{name: "tail_follow_long", command: `tail --follow /var/log/syslog`},
		{name: "tail_follow_eq_name", command: `tail --follow=name /var/log/syslog`},
		{name: "tail_follow_abbrev", command: `tail --fol /var/log/syslog`},
		{name: "tail_follow_cluster_fn", command: `tail -fn 50 /var/log/syslog`},
		{name: "tail_follow_cluster_qf", command: `tail -qf /var/log/syslog`},
		{name: "tail_retry", command: `tail --retry /var/log/syslog`},
		{name: "tail_sleep_interval", command: `tail -s 1 /var/log/syslog`},
		{name: "tail_pid", command: `tail --pid=1 /var/log/syslog`},
		{name: "tail_glob_flag_bypass", command: `tail ?f /var/log/syslog`},
		{name: "docker_logs_follow_short", command: `docker logs -f app`},
		{name: "docker_logs_follow_long", command: `docker logs --follow app`},
		{name: "docker_logs_follow_cluster", command: `docker logs -ft --tail 50 app`},
		{name: "docker_logs_follow_after_tail", command: `docker logs --tail 50 -f app`},
		{name: "docker_logs_follow_eq", command: `docker logs --follow=true app`},
		{name: "docker_stats_streaming_default", command: `docker stats`},
		{name: "docker_stats_streaming_container", command: `docker stats app`},
		{name: "docker_stats_no_stream_false", command: `docker stats --no-stream=false`},
		{name: "findmnt_poll_short", command: `findmnt -p`},
		{name: "findmnt_poll_long", command: `findmnt --poll`},
		{name: "findmnt_poll_eq", command: `findmnt --poll=mount`},
		{name: "findmnt_poll_abbrev", command: `findmnt --pol`},
		{name: "iostat_infinite_interval", command: `iostat 1`},
		{name: "iostat_xz_infinite_interval", command: `iostat -xz 2`},
		{name: "iostat_count_zero", command: `iostat -xz 1 0`},
		{name: "iostat_count_excessive", command: `iostat -xz 1 25`},
		{name: "mpstat_infinite_interval", command: `mpstat 1`},
		{name: "mpstat_P_infinite", command: `mpstat -P ALL 1`},
		{name: "mpstat_count_excessive", command: `mpstat 1 25`},
		{name: "sar_infinite_interval", command: `sar -u 1`},
		{name: "sar_count_excessive", command: `sar -u 1 25`},

		// Mutation / remote / arbitrary command execution flags on newly expanded commands
		{name: "hostnamectl_set_hostname", command: `hostnamectl set-hostname evil`},
		{name: "hostnamectl_hostname_mutate", command: `hostnamectl hostname evil`},
		{name: "hostnamectl_remote_short_H", command: `hostnamectl -H root@other status`},
		{name: "hostnamectl_remote_long_host", command: `hostnamectl --host=root@other status`},
		{name: "hostnamectl_status_extra_arg", command: `hostnamectl status extra`},
		{name: "rg_pre_exec_space", command: `rg --pre sh "pattern" /tmp`},
		{name: "rg_pre_exec_eq", command: `rg --pre=/bin/sh "pattern" /tmp`},
		{name: "rg_pre_glob", command: `rg --pre-glob "*.txt" "pattern" /tmp`},
		{name: "rg_search_zip", command: `rg -z "pattern" /tmp`},
		{name: "rg_hostname_bin", command: `rg --hostname-bin /tmp/evil "pattern" /tmp`},
		{name: "jq_missing_filter", command: `jq`},
		{name: "jq_from_file_short", command: `jq -f /tmp/evil.jq`},
		{name: "jq_from_file_long", command: `jq --from-file=/tmp/evil.jq`},
		{name: "jq_library_path", command: `jq -L /tmp '.'`},
		{name: "jq_slurpfile", command: `jq --slurpfile x /etc/shadow '.'`},
		{name: "jq_rawfile", command: `jq --rawfile x /etc/shadow '.'`},
		{name: "jq_argfile_passwd", command: `jq --argfile a /etc/passwd '.'`},
		{name: "jq_env_builtin", command: `jq -n 'env'`},
		{name: "jq_env_dollar_var", command: `jq '$ENV'`},
		{name: "jq_env_dollar_add", command: `jq '. + $ENV'`},
		{name: "jq_env_dollar_interp", command: `jq -n '"\($ENV)"'`},
		{name: "jq_env_builtin_interp", command: `jq -n '"\(env)"'`},
		{name: "jq_env_key_access", command: `jq -n 'env.SECRET'`},
		{name: "jq_env_in_object", command: `jq -n '{a: env}'`},
		{name: "systemctl_cat_remote_host", command: `systemctl cat nginx -H root@other`},
		{name: "systemctl_show_root_opt", command: `systemctl show --root=/mnt nginx`},
		{name: "systemctl_edit", command: `systemctl edit nginx`},
		{name: "docker_network_rm", command: `docker network rm prod-net`},
		{name: "docker_network_create", command: `docker network create evil-net`},
		{name: "docker_network_prune", command: `docker network prune -f`},
		{name: "docker_network_missing_action", command: `docker network`},
		{name: "docker_volume_rm", command: `docker volume rm pgdata`},
		{name: "docker_volume_create", command: `docker volume create evil`},
		{name: "docker_volume_prune", command: `docker volume prune -f`},
		{name: "docker_volume_missing_action", command: `docker volume`},
		{name: "docker_remote_host_images", command: `docker -H tcp://10.0.0.1:2375 images`},

		// Redirection, command substitution, chaining with mutating commands
		{name: "ss_redirect_file", command: `ss -tulnp > /tmp/out`},
		{name: "lsmem_redirect_file", command: `lsmem > /tmp/mem.txt`},
		{name: "column_redirect_file", command: `df -h | column -t > /tmp/df.txt`},
		{name: "jq_redirect_file", command: `docker inspect api | jq '.' > /tmp/inspect.json`},
		{name: "cat_cmd_subst", command: `cat $(whoami)`},
		{name: "rg_cmd_subst", command: `rg $(id) /var/log`},
		{name: "systemctl_semicolon_rm", command: `systemctl status nginx; rm -rf /tmp/x`},
		{name: "hostnamectl_and_rm", command: `hostnamectl status && rm -rf /tmp/x`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := eng.Evaluate(tc.command)
			if res.Level == RiskLevelL1 {
				t.Fatalf("SECURITY FAILURE: %q MUST NOT be classified as L1 (rule=%s reason=%q)", tc.command, res.RuleID, res.Reason)
			}
			if !res.RequiresApproval(false) {
				t.Fatalf("SECURITY FAILURE: %q must require approval in normal mode", tc.command)
			}
			if !res.RequiresApproval(true) {
				t.Fatalf("SECURITY FAILURE: %q must remain blocked from auto-approve in auto-mode (level=%s rule=%s reason=%q)",
					tc.command, res.Level, res.RuleID, res.Reason)
			}
		})
	}

	// journalctl --vacuum-time=1d remains L2 (never L1) and is blocked under
	// smart_readonly while permitted under smart_ops Layer 1B.
	t.Run("journalctl_vacuum_time_tier_isolation", func(t *testing.T) {
		t.Parallel()
		roRes := eng.EvaluateForAutoMode(`journalctl --vacuum-time=1d`, AutoModeLevelSmartReadonly)
		if roRes.Level != RiskLevelL2 || !roRes.RequiresApproval(false) || !roRes.RequiresApproval(true) {
			t.Fatalf("journalctl --vacuum-time=1d in smart_readonly got level=%s req(false)=%v req(true)=%v, want L2/true/true",
				roRes.Level, roRes.RequiresApproval(false), roRes.RequiresApproval(true))
		}
		opsRes := eng.EvaluateForAutoMode(`journalctl --vacuum-time=1d`, AutoModeLevelSmartOps)
		if opsRes.Level != RiskLevelL2 || !opsRes.RequiresApproval(false) || opsRes.RequiresApproval(true) {
			t.Fatalf("journalctl --vacuum-time=1d in smart_ops got level=%s req(false)=%v req(true)=%v, want L2/true/false",
				opsRes.Level, opsRes.RequiresApproval(false), opsRes.RequiresApproval(true))
		}
	})
}
