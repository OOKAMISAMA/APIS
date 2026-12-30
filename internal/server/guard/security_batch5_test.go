package guard

import "testing"

func TestBatch5_B1_AutoModePositiveAllowlist(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	// 1. GTFOBins and all non-allowlisted L2 commands MUST be AutoApproveBlocked=true
	//    even when single static simple commands (human approval still works for L2).
	mustBlockAuto := []struct {
		name    string
		command string
	}{
		// Audit B-1 exact PoCs
		{name: "tar_checkpoint_exec", command: `tar --checkpoint=1 --checkpoint-action=exec='rm -rf /etc' -cf /tmp/a.tar /tmp`},
		{name: "git_alias_bang_exec", command: `git -c alias.x='!sh -c "rm -rf /etc"' x`},
		{name: "git_core_pager_exec", command: `git -c core.pager='sh -c id' log -1`},
		{name: "make_dir", command: `make -C /tmp`},
		// Other GTFOBins / generic utilities not in positive allowlist
		{name: "zip_unzip_exec", command: `zip /tmp/a.zip /etc/hosts -T --unzip-command='sh -c id'`},
		{name: "rsync_rsh", command: `rsync -e 'sh -c id' /tmp/a /tmp/b`},
		{name: "ssh_proxycommand", command: `ssh -o ProxyCommand='sh -c id' 127.0.0.1`},
		{name: "openssl_engine", command: `openssl req -x509 -out /tmp/a.pem`},
		{name: "find_exec", command: `find /tmp -maxdepth 1 -exec id ;`},
		{name: "curl_post", command: `curl -X POST https://example.com`},
		{name: "rm_tmp_cache", command: `rm -rf /tmp/build-cache`},
		{name: "mkdir_tmp", command: `mkdir -p /tmp/diag-work`},
		{name: "cp_file", command: `cp /etc/hosts /tmp/hosts`},
		{name: "chmod_file", command: `chmod 600 /tmp/a`},
		{name: "chown_file", command: `chown root:root /tmp/a`},
		// Disallowed options / dangerous units / disallowed subcommands on allowlisted command families
		{name: "systemctl_start_reboot_target", command: `systemctl start reboot.target`},
		{name: "systemctl_start_poweroff_target", command: `systemctl start poweroff.target`},
		{name: "systemctl_start_halt_target", command: `systemctl start halt.target`},
		{name: "systemctl_start_shutdown_target", command: `systemctl start shutdown.target`},
		{name: "systemctl_start_kexec_target", command: `systemctl start kexec.target`},
		{name: "systemctl_start_rescue_target", command: `systemctl start rescue.target`},
		{name: "systemctl_start_emergency_target", command: `systemctl start emergency.target`},
		{name: "systemctl_start_default_target", command: `systemctl start default.target`},
		{name: "systemctl_restart_reboot_service", command: `systemctl restart reboot.service`},
		{name: "systemctl_root_opt", command: `systemctl --root=/mnt restart nginx`},
		{name: "systemctl_host_short_opt", command: `systemctl -H root@other restart nginx`},
		{name: "systemctl_host_long_opt", command: `systemctl --host=root@other restart nginx`},
		{name: "systemctl_mask_blocked", command: `systemctl mask nginx`},
		{name: "systemctl_daemon_reload_extra_arg", command: `systemctl daemon-reload nginx`},
		{name: "systemctl_glob_unit", command: `systemctl restart nginx*`},
		{name: "systemctl_path_unit", command: `systemctl restart ../nginx`},
		{name: "service_extra_arg", command: `service nginx restart extra`},
		{name: "service_path_traversal", command: `service ../etc/init.d/nginx restart`},
		{name: "service_unknown_action", command: `service nginx force-reload`},
		{name: "docker_run", command: `docker run --rm alpine id`},
		{name: "docker_exec", command: `docker exec api sh`},
		{name: "docker_cp", command: `docker cp /etc/shadow api:/tmp/`},
		{name: "docker_build", command: `docker build /tmp`},
		{name: "docker_compose_file_opt", command: `docker compose -f evil.yml up -d`},
		{name: "docker_compose_up_d_removed", command: `docker compose up -d`},
		{name: "docker_compose_up_build", command: `docker compose up -d --build`},
		{name: "docker_compose_exec", command: `docker compose exec api sh`},
		{name: "docker_volume", command: `docker volume rm data`},
		{name: "docker_rm", command: `docker rm -f api`},
		{name: "docker_host_opt", command: `docker -H tcp://127.0.0.1:2375 restart api`},
		{name: "podman_run", command: `podman run --rm alpine id`},
		{name: "nginx_custom_conf", command: `nginx -c /tmp/evil.conf -t`},
		{name: "nginx_prefix_opt", command: `nginx -p /tmp -t`},
		{name: "nginx_global_directive", command: `nginx -g 'daemon off;' -t`},
		{name: "nginx_stop_signal", command: `nginx -s stop`},
		{name: "supervisorctl_update", command: `supervisorctl update`},
		{name: "supervisorctl_reread", command: `supervisorctl reread`},
		{name: "supervisorctl_config_opt", command: `supervisorctl -c /tmp/s.conf restart app`},
		{name: "pm2_startup", command: `pm2 startup`},
		{name: "pm2_exec_script_file", command: `pm2 start /tmp/evil.sh`},
		{name: "pm2_exec_js_file", command: `pm2 start ecosystem.config.js`},
		{name: "pm2_start_extensionless", command: `pm2 start auditr4sq`},
		{name: "pm2_start_name", command: `pm2 start api`},
		{name: "pm2_restart_name", command: `pm2 restart api`},
		{name: "pm2_reload_name", command: `pm2 reload api`},
		{name: "pm2_reload_ecosystem", command: `pm2 reload ecosystem.config.js`},
		{name: "pm2_stop_name", command: `pm2 stop api`},
		{name: "pm2_status", command: `pm2 status`},
		{name: "pm2_delete", command: `pm2 delete api`},
		// Unsafe chaining (`||`, `;`, mutating RHS) MUST still be blocked in auto-mode
		{name: "pipeline_to_mutating_rhs", command: `nginx -t | tee /tmp/out`},
		{name: "chain_or_allowlisted", command: `nginx -t || systemctl reload nginx`},
		{name: "chain_semicolon_allowlisted", command: `nginx -t; systemctl reload nginx`},
	}

	for _, tc := range mustBlockAuto {
		t.Run("Block_"+tc.name, func(t *testing.T) {
			t.Parallel()
			res := eng.Evaluate(tc.command)
			if res.Level == RiskLevelL1 {
				t.Fatalf("SECURITY FAILURE: %q classified as L1 (rule=%s reason=%q)", tc.command, res.RuleID, res.Reason)
			}
			if !res.AutoApproveBlocked {
				t.Fatalf("SECURITY FAILURE: %q has AutoApproveBlocked=false (level=%s rule=%s reason=%q)",
					tc.command, res.Level, res.RuleID, res.Reason)
			}
			if !res.RequiresApproval(true) {
				t.Fatalf("SECURITY FAILURE: %q was auto-approved in auto_mode_until (level=%s rule=%s)",
					tc.command, res.Level, res.RuleID)
			}
		})
	}

	// 2. Positive allowlist: verified safe static L2 operational commands
	//    MUST still be L2, require approval when auto-mode is OFF, and auto-approve when ON.
	mustAllowAuto := []string{
		`systemctl start nginx`,
		`systemctl stop nginx`,
		`systemctl restart nginx`,
		`systemctl reload nginx`,
		`systemctl try-restart nginx.service`,
		`systemctl reload-or-restart php-fpm@8.2.service`,
		`systemctl daemon-reload`,
		`systemctl enable nginx`,
		`systemctl disable nginx`,
		`systemctl reset-failed nginx`,
		`service nginx status`,
		`service nginx start`,
		`service nginx stop`,
		`service nginx restart`,
		`service nginx reload`,
		`docker start api`,
		`docker stop api`,
		`docker restart api`,
		`docker restart api worker`,
		`docker compose restart api`,
		`podman start web`,
		`podman stop web`,
		`podman restart web`,
		`nginx -t`,
		`nginx -T`,
		`nginx -s reload`,
		`nginx -s reopen`,
		`nginx -t | cat`,
		`nginx -t && systemctl reload nginx`,
		`supervisorctl status`,
		`supervisorctl status app:worker_01`,
		`supervisorctl start app:worker_01`,
		`supervisorctl stop app`,
		`supervisorctl restart app`,
		`supervisorctl reload`,
	}

	for _, cmd := range mustAllowAuto {
		t.Run("Allow_"+cmd, func(t *testing.T) {
			t.Parallel()
			res := eng.Evaluate(cmd)
			if res.Level != RiskLevelL2 {
				t.Fatalf("allowlisted L2 %q got level=%s (rule=%s reason=%q), want L2", cmd, res.Level, res.RuleID, res.Reason)
			}
			if !res.RequiresApproval(false) {
				t.Fatalf("allowlisted L2 %q must require approval when auto-mode is OFF", cmd)
			}
			if res.AutoApproveBlocked || res.RequiresApproval(true) {
				t.Fatalf("allowlisted L2 %q should be auto-approvable when auto-mode is ON (autoBlocked=%v rule=%s reason=%q)",
					cmd, res.AutoApproveBlocked, res.RuleID, res.Reason)
			}
		})
	}
}

func TestBatch6_B1_PM2ExcludedFromAutoModeAllowlist(t *testing.T) {
	t.Parallel()
	eng := NewDefault()

	cases := []struct {
		name    string
		command string
	}{
		{name: "pm2_start_extensionless_audit_poc", command: `pm2 start auditr4sq`},
		{name: "pm2_start_plain_name", command: `pm2 start api`},
		{name: "pm2_restart_plain_name", command: `pm2 restart api`},
		{name: "pm2_reload_plain_name", command: `pm2 reload api`},
		{name: "pm2_stop_plain_name", command: `pm2 stop api`},
		{name: "pm2_status", command: `pm2 status`},
		{name: "pm2_status_named", command: `pm2 status api`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := eng.Evaluate(tc.command)
			if res.Level != RiskLevelL2 {
				t.Fatalf("%q got level=%s (rule=%s reason=%q), want L2", tc.command, res.Level, res.RuleID, res.Reason)
			}
			if !res.AutoApproveBlocked {
				t.Fatalf("SECURITY FAILURE: %q has AutoApproveBlocked=false (rule=%s reason=%q)", tc.command, res.RuleID, res.Reason)
			}
			if !res.RequiresApproval(true) {
				t.Fatalf("SECURITY FAILURE: %q must require approval even when auto_mode_until is active", tc.command)
			}
			if !res.RequiresApproval(false) {
				t.Fatalf("%q must require approval when auto_mode_until is inactive", tc.command)
			}
		})
	}
}
