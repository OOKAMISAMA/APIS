package l3

import (
	"strings"
	"testing"
)

func TestExtractCommandKey_BasicAndSubcommandWhitelist(t *testing.T) {
	tests := []struct {
		name string
		cmd  string
		want string
	}{
		{name: "simple_df", cmd: "df -h /var/lib/docker", want: "df"},
		{name: "simple_ps", cmd: "ps aux", want: "ps"},
		{name: "simple_grep", cmd: "grep -rn 'error' /var/log/syslog", want: "grep"},
		{name: "simple_tail", cmd: "tail -n 100 /var/log/nginx/error.log", want: "tail"},
		{name: "absolute_path_basename", cmd: "/usr/bin/docker logs --tail 200 api-prod-01", want: "docker logs"},
		{name: "uppercase_program_and_subcmd", cmd: "/USR/BIN/SYSTEMCTL STATUS nginx.service", want: "systemctl status"},
		{name: "kubectl_with_namespace_flag", cmd: "kubectl -n prod-payments get pods -o wide", want: "kubectl get"},
		{name: "kubectl_with_long_flags", cmd: "kubectl --context prod-eu --kubeconfig /root/.kube/config describe pod web-1", want: "kubectl describe"},
		{name: "docker_with_host_flag", cmd: "docker -H unix:///var/run/docker.sock ps -a", want: "docker ps"},
		{name: "docker_flags_only", cmd: "docker --version", want: "docker"},
		{name: "systemctl_with_no_pager", cmd: "systemctl --no-pager restart nginx", want: "systemctl restart"},
		{name: "journalctl_with_unit_flag", cmd: "journalctl -u secret-internal-app.service -n 50 --no-pager", want: "journalctl"},
		{name: "git_with_C_dir", cmd: "git -C /srv/private-repo status --short", want: "git status"},
		{name: "ip_with_family_flag", cmd: "ip -4 addr show dev eth0", want: "ip addr"},
		{name: "ip_with_netns_flag", cmd: "ip -n tenant-netns link show", want: "ip link"},
		{name: "ss_flags_only", cmd: "ss -tulpn", want: "ss"},
		{name: "apt_install", cmd: "apt -y install htop", want: "apt install"},
		{name: "apt_get_with_option", cmd: "apt-get -o Dpkg::Options::=--force-confold upgrade", want: "apt-get upgrade"},
		{name: "yum_info", cmd: "yum -q info openssl", want: "yum info"},
		{name: "dnf_list", cmd: "dnf list installed", want: "dnf list"},
		{name: "helm_list", cmd: "helm -n payments list", want: "helm list"},
		{name: "crictl_ps", cmd: "crictl -r unix:///run/containerd/containerd.sock ps", want: "crictl ps"},
		{name: "podman_logs", cmd: "podman logs -f worker", want: "podman logs"},
		{name: "service_never_leaks_service_name", cmd: "service nginx status", want: "service"},
		{name: "service_billing_api_never_leaks", cmd: "service billing-api status", want: "service"},
		{name: "service_verb_only", cmd: "service status", want: "service status"},
		{name: "kubectl_verbose_flag", cmd: "kubectl --v 6 get pods", want: "kubectl get"},
		{name: "kubectl_profile_flag", cmd: "kubectl --profile prod-secret get pods", want: "kubectl get"},
		{name: "kubectl_output_short_flag", cmd: "kubectl -o json get pods", want: "kubectl get"},
		{name: "kubectl_field_selector_flag", cmd: "kubectl --field-selector status.phase=Running get pods", want: "kubectl get"},
		{name: "kubectl_unknown_flag_fail_closed", cmd: "kubectl --unknown-flag secret-val get pods", want: "kubectl"},
		{name: "kubectl_unknown_short_flag_fail_closed", cmd: "kubectl -Z secret-val get pods", want: "kubectl"},
		{name: "git_super_prefix_flag", cmd: "git --super-prefix secrets status", want: "git status"},
		{name: "git_unknown_flag_fail_closed", cmd: "git --mystery-opt secrets status", want: "git"},
		{name: "ufw_status", cmd: "ufw status verbose", want: "ufw status"},
		{name: "firewall_cmd_flags_only", cmd: "firewall-cmd --list-all", want: "firewall-cmd"},
		{name: "nginx_test_flag", cmd: "nginx -t", want: "nginx"},
		{name: "nginx_signal_flag", cmd: "nginx -s reload", want: "nginx"},
		{name: "supervisorctl_status", cmd: "supervisorctl -c /etc/supervisord.conf status all", want: "supervisorctl status"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractCommandKey(tc.cmd)
			if got != tc.want {
				t.Fatalf("ExtractCommandKey(%q) = %q, want %q", tc.cmd, got, tc.want)
			}
		})
	}
}

func TestExtractCommandKey_WrapperUnwrappingAndCompounds(t *testing.T) {
	tests := []struct {
		name string
		cmd  string
		want string
	}{
		{name: "sudo_simple", cmd: "sudo -u root -n /usr/bin/systemctl restart sshd", want: "systemctl restart"},
		{name: "env_assignments", cmd: "env FOO=secret BAR=123 docker inspect web", want: "docker inspect"},
		{name: "inline_env_assignment", cmd: "PGPASSWORD=supersecret psql -h 10.0.0.5 -U admin", want: "psql"},
		{name: "timeout_wrapper", cmd: "timeout -s TERM 30s /bin/journalctl -u nginx -n 20", want: "journalctl"},
		{name: "nice_nohup_chain", cmd: "nice -n 10 nohup /usr/local/bin/kubectl get nodes", want: "kubectl get"},
		{name: "stacked_wrappers", cmd: "sudo -n env LANG=C timeout 5s nice -n 5 docker logs api", want: "docker logs"},
		{name: "pipeline_first_cmd", cmd: "docker logs api-01 2>&1 | grep -i 'token=secret' | tail -n 20", want: "docker logs"},
		{name: "and_chain_first_cmd", cmd: "systemctl is-active nginx && curl -s http://127.0.0.1/health", want: "systemctl is-active"},
		{name: "leading_var_assignment_stmt", cmd: "TOKEN=abc123; docker ps -q", want: "docker ps"},
		{name: "subshell_wrapped", cmd: "(sudo systemctl status redis)", want: "systemctl status"},
		{name: "time_clause", cmd: "time git log -n 5", want: "git log"},
		{name: "sudo_alone", cmd: "sudo -v", want: "sudo"},
		{name: "quoted_cmd_name", cmd: `"/usr/bin/docker" 'logs' container1`, want: "docker logs"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractCommandKey(tc.cmd)
			if got != tc.want {
				t.Fatalf("ExtractCommandKey(%q) = %q, want %q", tc.cmd, got, tc.want)
			}
		})
	}
}

func TestExtractCommandKey_SecurityNoLeakageAndFallbacks(t *testing.T) {
	isStrictCommandKey := func(s string) bool {
		parts := strings.Split(s, " ")
		if len(parts) < 1 || len(parts) > 2 {
			return false
		}
		for _, p := range parts {
			if len(p) == 0 || len(p) > 32 {
				return false
			}
			for i := 0; i < len(p); i++ {
				c := p[i]
				if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
					return false
				}
			}
		}
		return true
	}

	sensitiveTokens := []string{
		"sk-live-secret-998877",
		"supersecretpass",
		"10.244.12.88",
		"192.168.1.99",
		"/etc/shadow",
		"bearer",
		"my-secret-ns",
		"my-secret-unit",
		"secret_container",
		"postgres://admin:pwd@db:5432",
		"prod-secret",
		"billing-api",
		"secrets",
		"secret-val",
	}

	cases := []struct {
		name string
		cmd  string
		want string
	}{
		{
			name: "curl_with_bearer_token_and_ip",
			cmd:  `curl -s -H "Authorization: Bearer sk-live-secret-998877" https://10.244.12.88:8443/v1/secrets`,
			want: "curl",
		},
		{
			name: "mysql_with_inline_password",
			cmd:  `mysql -h 192.168.1.99 -u root -psupersecretpass -e "SHOW DATABASES;"`,
			want: "mysql",
		},
		{
			name: "psql_with_dsn",
			cmd:  `psql "postgres://admin:pwd@db:5432/prod" -c "SELECT 1"`,
			want: "psql",
		},
		{
			name: "cat_sensitive_path",
			cmd:  `cat /etc/shadow`,
			want: "cat",
		},
		{
			name: "kubectl_flag_value_not_leaked_as_subcmd",
			cmd:  `kubectl -n my-secret-ns --token sk-live-secret-998877`,
			want: "kubectl",
		},
		{
			name: "journalctl_unit_not_leaked",
			cmd:  `journalctl -u my-secret-unit --since "2026-12-28 00:00:00"`,
			want: "journalctl",
		},
		{
			name: "docker_dynamic_subcmd_does_not_scan_past",
			cmd:  `docker $ACTION secret_container`,
			want: "docker",
		},
		{
			name: "docker_path_arg_does_not_scan_past",
			cmd:  `docker /etc/shadow secret_container`,
			want: "docker",
		},
		{
			name: "docker_assignment_arg_rejected",
			cmd:  `docker TOKEN=sk-live-secret-998877 ps`,
			want: "docker",
		},
		{
			name: "docker_cmdsubst_subcmd_rejected",
			cmd:  `docker $(echo logs) secret_container`,
			want: "docker",
		},
		{
			name: "dynamic_head_var",
			cmd:  `$MY_CMD --password supersecretpass`,
			want: CommandKeyUnknown,
		},
		{
			name: "dynamic_head_cmdsubst",
			cmd:  `$(which curl) https://10.244.12.88`,
			want: CommandKeyUnknown,
		},
		{
			name: "empty_input",
			cmd:  "   \t\n  ",
			want: CommandKeyUnknown,
		},
		{
			name: "comment_only",
			cmd:  "# docker logs secret_container",
			want: CommandKeyUnknown,
		},
		{
			name: "assignment_only",
			cmd:  "SECRET=sk-live-secret-998877",
			want: CommandKeyUnknown,
		},
		{
			name: "malformed_syntax_unclosed_quote",
			cmd:  `docker logs "unclosed sk-live-secret-998877`,
			want: CommandKeyUnknown,
		},
		{
			name: "malformed_syntax_invalid_compound",
			cmd:  `if then fi ((`,
			want: CommandKeyUnknown,
		},
		{
			name: "malformed_env_S_fails_closed",
			cmd:  `env -S "'unclosed docker ps"`,
			want: CommandKeyUnknown,
		},
		{
			name: "overlong_command_name_falls_back_to_other",
			cmd:  `./this_command_name_is_definitely_longer_than_thirty_two_chars_12345 --arg 1`,
			want: CommandKeyOther,
		},
		{
			name: "non_ascii_command_falls_back_to_other",
			cmd:  `测试命令 --arg 1`,
			want: CommandKeyOther,
		},
		{
			name: "overlong_subcmd_falls_back_to_cmd_only",
			cmd:  `docker this_subcommand_exceeds_thirty_two_characters_limit_999`,
			want: "docker",
		},
		{
			name: "trailing_slash_directory_as_cmd",
			cmd:  `/usr/bin/ --help`,
			want: CommandKeyUnknown,
		},
		{
			name: "deep_wrapper_chain_fails_closed",
			cmd:  "sudo sudo sudo sudo sudo sudo sudo sudo sudo docker ps",
			want: CommandKeyUnknown,
		},
		{
			name: "kubectl_v_flag_no_leak",
			cmd:  "kubectl --v 6 get pods",
			want: "kubectl get",
		},
		{
			name: "kubectl_profile_no_leak",
			cmd:  "kubectl --profile prod-secret get pods",
			want: "kubectl get",
		},
		{
			name: "kubectl_output_json_no_leak",
			cmd:  "kubectl -o json get pods",
			want: "kubectl get",
		},
		{
			name: "service_billing_api_no_leak",
			cmd:  "service billing-api status",
			want: "service",
		},
		{
			name: "git_super_prefix_no_leak",
			cmd:  "git --super-prefix secrets status",
			want: "git status",
		},
		{
			name: "kubectl_non_verb_subcmd_rejected",
			cmd:  "kubectl secret-ns",
			want: "kubectl",
		},
		{
			name: "unknown_flag_stops_subcmd_extraction",
			cmd:  "docker --unknown-opt secret-val ps",
			want: "docker",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractCommandKey(tc.cmd)
			if got != tc.want {
				t.Fatalf("ExtractCommandKey(%q) = %q, want %q", tc.cmd, got, tc.want)
			}
			if !isStrictCommandKey(got) {
				t.Fatalf("ExtractCommandKey(%q) = %q violates strict command key charset/length policy", tc.cmd, got)
			}
			lower := strings.ToLower(got)
			for _, secret := range sensitiveTokens {
				if strings.Contains(lower, strings.ToLower(secret)) {
					t.Fatalf("ExtractCommandKey(%q) = %q leaked sensitive token %q", tc.cmd, got, secret)
				}
			}
		})
	}
}

func TestExtractCommandKey_SanitizeCommandKeyDirect(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "valid_single", in: "curl", want: "curl"},
		{name: "valid_two_token", in: "DOCKER LOGS", want: "docker logs"},
		{name: "valid_kubectl_get", in: "kubectl get", want: "kubectl get"},
		{name: "valid_unknown", in: CommandKeyUnknown, want: CommandKeyUnknown},
		{name: "valid_other", in: CommandKeyOther, want: CommandKeyOther},
		{name: "reject_sk_secret", in: "sk-live-secret-998877", want: CommandKeyOther},
		{name: "reject_pk_secret", in: "pk-live-token-123", want: CommandKeyOther},
		{name: "reject_ghp_secret", in: "ghp_1234567890abcdef", want: CommandKeyOther},
		{name: "reject_xoxb_secret", in: "xoxb-12345-secret", want: CommandKeyOther},
		{name: "reject_apis_st_secret", in: "apis_st_1234567890abcdef", want: CommandKeyOther},
		{name: "reject_ipv4", in: "10.244.12.88", want: CommandKeyOther},
		{name: "reject_ipv6", in: "2001:db8::1", want: CommandKeyOther},
		{name: "reject_high_entropy_token", in: "a9k2m7p4x8q1z5w3b6", want: CommandKeyOther},
		{name: "reject_hex_hash", in: "deadbeef0123456789abcdef", want: CommandKeyOther},
		{name: "reject_pure_digits", in: "123456", want: CommandKeyOther},
		{name: "reject_kubectl_non_verb", in: "kubectl secret-ns", want: CommandKeyOther},
		{name: "reject_service_name", in: "service billing-api", want: CommandKeyOther},
		{name: "reject_unlisted_cli_two_token", in: "curl secret-host", want: CommandKeyOther},
		{name: "reject_three_tokens", in: "kubectl get pods", want: CommandKeyOther},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeCommandKey(tc.in)
			if got != tc.want {
				t.Fatalf("SanitizeCommandKey(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
