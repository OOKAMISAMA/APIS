package l3

import (
	"math"
	"net/netip"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

const (
	// CommandKeyUnknown is returned when the raw command is empty, fails AST
	// parsing, has no static command name, or fails wrapper unwrapping.
	CommandKeyUnknown = "unknown"
	// CommandKeyOther is returned when the extracted command token does not
	// conform to the strict low-cardinality command key character/length policy.
	CommandKeyOther = "other"

	maxFingerprintASTDepth = 16
	maxCommandKeyTokenLen  = 32
)

func isValidCommandKeyChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '_' || b == '-'
}

func isValidCommandKeyToken(s string) bool {
	if len(s) == 0 || len(s) > maxCommandKeyTokenLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isValidCommandKeyChar(s[i]) {
			return false
		}
	}
	return true
}

func isValidCommandKeyFinal(s string) bool {
	if idx := strings.IndexByte(s, ' '); idx >= 0 {
		first := s[:idx]
		rest := s[idx+1:]
		if strings.IndexByte(rest, ' ') >= 0 {
			return false
		}
		return isValidCommandKeyToken(first) && isValidCommandKeyToken(rest)
	}
	return isValidCommandKeyToken(s)
}

type subcommandFlagSpec struct {
	shortBool map[byte]bool
	shortVal  map[byte]bool
	longBool  map[string]bool
	longVal   map[string]bool
	verbs     map[string]bool
}

func verbSet(verbs ...string) map[string]bool {
	m := make(map[string]bool, len(verbs))
	for _, v := range verbs {
		m[v] = true
	}
	return m
}

// subcommandWhitelist defines the set of CLI tools whose first positional
// subcommand is preserved in the normalized command fingerprint (e.g. "docker logs"),
// along with explicit global boolean/value flag tables and an explicit verb
// whitelist per CLI.
//
// Fail-closed guarantees:
//   - Any unknown '-'/'--' global option before the subcommand immediately stops
//     subcommand extraction and falls back to `<cmd>`.
//   - A candidate subcommand is emitted ONLY if it matches the CLI's explicit
//     verb whitelist; otherwise extraction falls back to `<cmd>` so service names,
//     namespaces, flag values, or secrets can never leak into command_key.
var subcommandWhitelist = map[string]subcommandFlagSpec{
	"docker": {
		shortBool: map[byte]bool{'D': true, 'v': true},
		shortVal:  map[byte]bool{'H': true, 'l': true, 'c': true},
		longBool: map[string]bool{
			"--debug": true, "--tls": true, "--tlsverify": true, "--version": true,
		},
		longVal: map[string]bool{
			"--host": true, "--log-level": true, "--context": true, "--config": true,
			"--tlscacert": true, "--tlscert": true, "--tlskey": true,
		},
		verbs: verbSet(
			"ps", "logs", "inspect", "stats", "exec", "images", "compose", "info",
			"version", "restart", "start", "stop", "run", "build", "pull", "push",
			"rm", "rmi", "top", "port", "diff", "events", "network", "volume",
			"system", "container", "image", "cp", "kill", "pause", "unpause",
			"prune", "tag", "login", "logout", "wait", "update", "create",
		),
	},
	"podman": {
		shortBool: map[byte]bool{'v': true},
		shortVal:  map[byte]bool{'c': true, 'r': true},
		longBool: map[string]bool{
			"--remote": true, "--version": true,
		},
		longVal: map[string]bool{
			"--connection": true, "--url": true, "--identity": true, "--log-level": true,
			"--root": true, "--runroot": true, "--runtime": true, "--storage-driver": true,
			"--cgroup-manager": true, "--events-backend": true, "--network-config-dir": true,
			"--tmpdir": true, "--namespace": true,
		},
		verbs: verbSet(
			"ps", "logs", "inspect", "stats", "exec", "images", "compose", "info",
			"version", "restart", "start", "stop", "run", "build", "pull", "push",
			"rm", "rmi", "top", "port", "events", "network", "volume", "pod",
			"system", "container", "image", "cp", "kill", "pause", "unpause",
			"play", "generate",
		),
	},
	"kubectl": {
		shortBool: map[byte]bool{'A': true},
		shortVal:  map[byte]bool{'n': true, 's': true, 'o': true, 'l': true, 'f': true},
		longBool: map[string]bool{
			"--insecure-skip-tls-verify": true, "--disable-compression": true,
			"--match-server-version": true, "--warnings-as-errors": true,
			"--all-namespaces": true,
		},
		longVal: map[string]bool{
			"--namespace": true, "--context": true, "--kubeconfig": true, "--cluster": true,
			"--user": true, "--server": true, "--token": true, "--as": true, "--as-group": true,
			"--as-uid": true, "--certificate-authority": true, "--client-certificate": true,
			"--client-key": true, "--request-timeout": true, "--cache-dir": true,
			"--output": true, "--v": true, "--vmodule": true, "--profile": true,
			"--profile-output": true, "--username": true, "--password": true,
			"--selector": true, "--field-selector": true, "--tls-server-name": true,
			"--kube-apiserver": true,
		},
		verbs: verbSet(
			"get", "describe", "logs", "exec", "apply", "delete", "top", "rollout",
			"scale", "config", "cluster-info", "version", "events", "explain",
			"api-resources", "api-versions", "auth", "cordon", "uncordon", "drain",
			"taint", "label", "annotate", "patch", "edit", "create", "replace",
			"port-forward", "cp", "attach", "run", "expose", "set", "diff", "wait",
			"debug", "kustomize",
		),
	},
	"helm": {
		shortBool: map[byte]bool{'d': true},
		shortVal:  map[byte]bool{'n': true},
		longBool: map[string]bool{
			"--debug": true, "--kube-insecure-skip-tls-verify": true,
		},
		longVal: map[string]bool{
			"--namespace": true, "--kube-context": true, "--kubeconfig": true,
			"--kube-apiserver": true, "--kube-token": true, "--kube-as-user": true,
			"--kube-as-group": true, "--kube-ca-file": true, "--kube-tls-server-name": true,
			"--registry-config": true, "--repository-cache": true, "--repository-config": true,
			"--burst-limit": true, "--qps": true,
		},
		verbs: verbSet(
			"list", "status", "get", "history", "install", "upgrade", "rollback",
			"uninstall", "delete", "template", "lint", "show", "search", "repo",
			"dependency", "env", "version", "test", "diff", "pull", "push",
			"package", "verify",
		),
	},
	"crictl": {
		shortBool: map[byte]bool{'D': true, 'v': true},
		shortVal:  map[byte]bool{'r': true, 'i': true, 'c': true, 't': true},
		longBool: map[string]bool{
			"--debug": true, "--version": true,
		},
		longVal: map[string]bool{
			"--runtime-endpoint": true, "--image-endpoint": true, "--config": true, "--timeout": true,
		},
		verbs: verbSet(
			"ps", "pods", "logs", "inspect", "inspectp", "inspecti", "images",
			"stats", "statsp", "exec", "info", "version", "pull", "rm", "rmp",
			"rmi", "start", "stop", "stopp", "run", "runp", "create", "events",
			"port-forward",
		),
	},
	"systemctl": {
		shortBool: map[byte]bool{'a': true, 'l': true, 'q': true, 'r': true, 'i': true, 'f': true},
		shortVal:  map[byte]bool{'H': true, 'M': true, 't': true, 'p': true, 'n': true, 's': true, 'o': true},
		longBool: map[string]bool{
			"--no-pager": true, "--no-legend": true, "--no-block": true,
			"--no-ask-password": true, "--no-wall": true, "--full": true,
			"--all": true, "--plain": true, "--quiet": true, "--system": true,
			"--user": true, "--global": true, "--runtime": true, "--now": true,
			"--force": true, "--failed": true, "--recursive": true, "--value": true,
			"--wait": true, "--version": true,
		},
		longVal: map[string]bool{
			"--host": true, "--machine": true, "--type": true, "--state": true,
			"--property": true, "--lines": true, "--root": true, "--signal": true,
			"--kill-whom": true, "--output": true, "--job-mode": true, "--preset-mode": true,
		},
		verbs: verbSet(
			"status", "start", "stop", "restart", "reload", "try-restart",
			"reload-or-restart", "is-active", "is-enabled", "is-failed",
			"is-system-running", "list-units", "list-unit-files", "list-sockets",
			"list-timers", "list-dependencies", "cat", "show", "enable", "disable",
			"mask", "unmask", "daemon-reload", "reset-failed", "kill", "help",
		),
	},
	"journalctl": {},
	"git": {
		shortBool: map[byte]bool{'p': true, 'P': true, 'R': true},
		shortVal:  map[byte]bool{'C': true, 'c': true},
		longBool: map[string]bool{
			"--paginate": true, "--no-pager": true, "--bare": true,
			"--no-replace-objects": true, "--literal-pathspecs": true,
			"--glob-pathspecs": true, "--noglob-pathspecs": true,
			"--icase-pathspecs": true, "--no-optional-locks": true, "--version": true,
		},
		longVal: map[string]bool{
			"--git-dir": true, "--work-tree": true, "--namespace": true,
			"--config-env": true, "--exec-path": true, "--super-prefix": true,
			"--list-cmds": true,
		},
		verbs: verbSet(
			"status", "log", "diff", "branch", "show", "rev-parse", "fetch", "pull",
			"checkout", "switch", "tag", "remote", "describe", "stash", "commit",
			"add", "push", "merge", "rebase", "reset", "restore", "cherry-pick",
			"blame", "grep", "ls-files", "ls-tree", "cat-file", "config", "clone",
			"init", "worktree", "submodule", "reflog", "shortlog", "clean", "gc",
			"fsck", "version",
		),
	},
	"ip": {
		shortBool: map[byte]bool{
			'4': true, '6': true, 'B': true, '0': true, 'o': true, 'r': true,
			's': true, 'd': true, 'h': true, 'j': true, 'p': true, 'c': true, 'V': true,
		},
		shortVal: map[byte]bool{'n': true, 'b': true, 'f': true, 'l': true},
		longBool: map[string]bool{
			"--oneline": true, "--resolve": true, "--stats": true, "--statistics": true,
			"--details": true, "--human": true, "--human-readable": true, "--json": true,
			"--pretty": true, "--brief": true, "--all": true, "--version": true,
		},
		longVal: map[string]bool{
			"--netns": true, "--batch": true, "--family": true, "--color": true,
			"--loops": true, "--rcvbuf": true,
		},
		verbs: verbSet(
			"addr", "address", "link", "route", "rule", "neigh", "neighbour",
			"netns", "tunnel", "tuntap", "maddr", "mroute", "monitor", "xfrm",
			"vrf", "tcp_metrics", "token", "macsec", "mptcp",
		),
	},
	"ss": {},
	"apt": {
		shortBool: map[byte]bool{'y': true, 'q': true, 's': true, 'd': true, 'f': true, 'm': true, 'u': true, 'V': true},
		shortVal:  map[byte]bool{'c': true, 'o': true, 't': true},
		longBool: map[string]bool{
			"--yes": true, "--assume-yes": true, "--quiet": true, "--simulate": true,
			"--dry-run": true, "--fix-broken": true, "--no-install-recommends": true,
		},
		longVal: map[string]bool{
			"--config-file": true, "--option": true, "--target-release": true,
		},
		verbs: verbSet(
			"list", "search", "show", "update", "install", "reinstall", "remove",
			"autoremove", "upgrade", "full-upgrade", "edit-sources", "satisfy",
			"policy", "depends", "rdepends", "clean", "autoclean", "purge",
		),
	},
	"apt-get": {
		shortBool: map[byte]bool{'y': true, 'q': true, 's': true, 'd': true, 'f': true, 'm': true, 'u': true, 'V': true},
		shortVal:  map[byte]bool{'c': true, 'o': true, 't': true},
		longBool: map[string]bool{
			"--yes": true, "--assume-yes": true, "--quiet": true, "--simulate": true,
			"--dry-run": true, "--fix-broken": true, "--no-install-recommends": true,
		},
		longVal: map[string]bool{
			"--config-file": true, "--option": true, "--target-release": true,
		},
		verbs: verbSet(
			"update", "upgrade", "dist-upgrade", "dselect-upgrade", "install",
			"reinstall", "remove", "purge", "source", "build-dep", "check",
			"download", "clean", "autoclean", "autoremove", "changelog",
			"indextargets",
		),
	},
	"yum": {
		shortBool: map[byte]bool{'y': true, 'q': true, 'v': true, 'C': true},
		shortVal:  map[byte]bool{'c': true, 'R': true, 'x': true, 'e': true, 'd': true},
		longBool: map[string]bool{
			"--assumeyes": true, "--assumeno": true, "--quiet": true,
			"--verbose": true, "--cacheonly": true, "--nogpgcheck": true,
		},
		longVal: map[string]bool{
			"--config": true, "--releasever": true, "--enablerepo": true,
			"--disablerepo": true, "--exclude": true, "--installroot": true, "--setopt": true,
		},
		verbs: verbSet(
			"info", "list", "search", "provides", "whatprovides", "repolist",
			"repoinfo", "check-update", "install", "update", "upgrade", "remove",
			"erase", "autoremove", "clean", "makecache", "history", "group",
			"grouplist", "groupinfo", "deplist", "check",
		),
	},
	"dnf": {
		shortBool: map[byte]bool{'y': true, 'q': true, 'v': true, 'C': true},
		shortVal:  map[byte]bool{'c': true, 'R': true, 'x': true, 'e': true, 'd': true},
		longBool: map[string]bool{
			"--assumeyes": true, "--assumeno": true, "--quiet": true,
			"--verbose": true, "--cacheonly": true, "--nogpgcheck": true,
		},
		longVal: map[string]bool{
			"--config": true, "--releasever": true, "--enablerepo": true,
			"--disablerepo": true, "--exclude": true, "--installroot": true, "--setopt": true,
		},
		verbs: verbSet(
			"info", "list", "search", "provides", "whatprovides", "repolist",
			"repoinfo", "check-update", "install", "update", "upgrade", "remove",
			"erase", "autoremove", "clean", "makecache", "history", "group",
			"grouplist", "groupinfo", "deplist", "check", "module", "downgrade",
			"reinstall",
		),
	},
	"service": {
		longBool: map[string]bool{"--status-all": true, "--full-restart": true},
		verbs: verbSet(
			"status", "start", "stop", "restart", "reload", "force-reload",
			"condrestart", "try-restart",
		),
	},
	"ufw": {
		longBool: map[string]bool{"--dry-run": true, "--force": true},
		verbs: verbSet(
			"status", "enable", "disable", "reload", "reset", "allow", "deny",
			"reject", "limit", "delete", "insert", "prepend", "route", "logging",
			"default", "app", "show", "version",
		),
	},
	"firewall-cmd": {},
	"nginx":        {},
	"supervisorctl": {
		shortBool: map[byte]bool{'i': true},
		shortVal:  map[byte]bool{'c': true, 's': true, 'u': true, 'p': true},
		longBool:  map[string]bool{"--interactive": true},
		longVal: map[string]bool{
			"--configuration": true, "--serverurl": true, "--username": true, "--password": true,
		},
		verbs: verbSet(
			"status", "start", "stop", "restart", "reload", "reread", "update",
			"avail", "pid", "tail", "fg", "clear", "maintail", "shutdown",
			"version", "add", "remove", "signal",
		),
	},
}

var secretCommandKeyPrefixes = []string{
	"sk-",
	"pk-",
	"rk-",
	"ghp_",
	"gho_",
	"ghu_",
	"ghs_",
	"ghr_",
	"xoxb-",
	"xoxp-",
	"xoxa-",
	"xoxr-",
	"xoxs-",
	"apis_st_",
	"glpat-",
	"npm_",
	"pypi-",
	"hf_",
}

func isSuspiciousCommandToken(tok string) bool {
	if tok == "" || tok == "." || tok == ".." {
		return true
	}
	// Reject IPv4 / IPv6 literals (e.g. 10.244.12.88).
	if _, err := netip.ParseAddr(tok); err == nil {
		return true
	}
	// Reject well-known secret/API token prefixes.
	for _, prefix := range secretCommandKeyPrefixes {
		if strings.HasPrefix(tok, prefix) {
			return true
		}
	}
	// Reject AWS access keys / JWT prefixes when long enough to be credentials.
	if len(tok) >= 16 && (strings.HasPrefix(tok, "akia") || strings.HasPrefix(tok, "asia") || strings.HasPrefix(tok, "eyj")) {
		return true
	}

	var (
		hasDigit  bool
		hasLetter bool
		allDigits = true
		allHex    = true
	)
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		isDigit := c >= '0' && c <= '9'
		isLetter := c >= 'a' && c <= 'z'
		isHex := isDigit || (c >= 'a' && c <= 'f')
		if isDigit {
			hasDigit = true
		} else {
			allDigits = false
		}
		if isLetter {
			hasLetter = true
		}
		if !isHex {
			allHex = false
		}
	}

	// Reject pure numeric tokens (no legitimate CLI executable is purely digits).
	if allDigits {
		return true
	}
	// Reject long hex strings containing both hex digits and letters (hashes/tokens).
	if len(tok) >= 16 && allHex && hasDigit && hasLetter {
		return true
	}
	// Reject high-entropy long strings (e.g. random tokens/secrets).
	if len(tok) >= 16 {
		entropy := shannonEntropy(tok)
		if (hasDigit && hasLetter && entropy >= 3.6) || entropy >= 4.2 {
			return true
		}
	}
	return false
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	n := float64(len(s))
	var h float64
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		h -= p * math.Log2(p)
	}
	return h
}

// SanitizeCommandKey validates and normalizes a command fingerprint key as the
// single source of truth shared by ExtractCommandKey and store persistence.
//
// Rules:
//   - Empty/whitespace input returns "".
//   - Output strictly conforms to `^[a-z0-9._-]{1,32}( [a-z0-9._-]{1,32})?$`.
//   - Rejects IPv4/IPv6 literals, known secret/token prefixes (sk-, pk-, ghp_,
//     xoxb-, apis_st_, etc.), pure numeric tokens, and high-entropy long strings.
//   - Two-token keys (`<cmd> <subcmd>`) MUST match a whitelisted CLI in
//     subcommandWhitelist AND an explicitly allowed verb for that CLI.
//   - Any rejected non-empty key degrades to CommandKeyOther ("other").
func SanitizeCommandKey(key string) string {
	ck := strings.ToLower(strings.TrimSpace(key))
	if ck == "" {
		return ""
	}
	if !isValidCommandKeyFinal(ck) {
		return CommandKeyOther
	}
	if idx := strings.IndexByte(ck, ' '); idx >= 0 {
		cmd := ck[:idx]
		sub := ck[idx+1:]
		spec, ok := subcommandWhitelist[cmd]
		if !ok || !spec.verbs[sub] {
			return CommandKeyOther
		}
		if isSuspiciousCommandToken(cmd) || isSuspiciousCommandToken(sub) {
			return CommandKeyOther
		}
		return cmd + " " + sub
	}
	if isSuspiciousCommandToken(ck) {
		return CommandKeyOther
	}
	return ck
}

// ExtractCommandKey extracts a low-cardinality, sanitized command fingerprint
// from a raw shell command string using the L3 Bash AST parser.
//
// Security guarantees:
//   - Never falls back to regex or raw string splitting when AST parsing fails.
//   - Strips prefix wrappers (sudo, env, timeout, nice, nohup, etc.) and extracts
//     only the lowercase basename of the primary executable plus (for whitelisted
//     subcommand CLIs) an explicitly whitelisted subcommand verb.
//   - Fails closed on any unknown '-'/'--' global flag before the subcommand.
//   - Never emits arguments, flags, paths, IPs, credentials, or variable expansions.
//   - Always returns a string strictly matching `^[a-z0-9._-]{1,32}( [a-z0-9._-]{1,32})?$`,
//     falling back to "unknown" or "other".
func ExtractCommandKey(rawCmd string) string {
	if strings.TrimSpace(rawCmd) == "" {
		return CommandKeyUnknown
	}

	stmts, err := ParseStmts(rawCmd)
	if err != nil || len(stmts) == 0 {
		return CommandKeyUnknown
	}

	call := findFirstCallExpr(stmts, 0)
	if call == nil || len(call.Args) == 0 {
		return CommandKeyUnknown
	}

	resolved := ResolveWords(call.Args)
	unwrapped, _, truncated, envSInvalid := unwrapCommandArgs(resolved, "")
	if truncated || envSInvalid || len(unwrapped) == 0 {
		return CommandKeyUnknown
	}

	head := unwrapped[0]
	if head.HasParamExp || head.HasDynamic || head.HasGlob || head.HasBrace {
		return CommandKeyUnknown
	}

	rawProg := strings.TrimSpace(head.Literal)
	if rawProg == "" || strings.HasSuffix(rawProg, "/") || rawProg == "." || rawProg == ".." {
		return CommandKeyUnknown
	}

	cmd := strings.ToLower(cmdBaseName(rawProg))
	if cmd == "" || cmd == "." || cmd == ".." || cmd == "/" {
		return CommandKeyUnknown
	}
	if !isValidCommandKeyToken(cmd) {
		return CommandKeyOther
	}

	candidate := cmd
	if spec, ok := subcommandWhitelist[cmd]; ok && len(unwrapped) > 1 {
		if subcmd := extractSubcommand(unwrapped, spec); subcmd != "" {
			candidate = cmd + " " + subcmd
		}
	}

	return SanitizeCommandKey(candidate)
}

func extractSubcommand(args []ResolvedWord, spec subcommandFlagSpec) string {
	if len(spec.verbs) == 0 {
		return ""
	}
	i := 1
	for i < len(args) {
		w := args[i]
		if w.HasParamExp || w.HasDynamic || w.HasGlob || w.HasBrace {
			return ""
		}
		tok := strings.TrimSpace(w.Literal)
		if tok == "" || tok == "--" {
			return ""
		}
		if len(tok) >= 2 && tok[0] == '-' {
			if strings.HasPrefix(tok, "--") {
				if eq := strings.IndexByte(tok, '='); eq > 0 {
					flagName := tok[:eq]
					if spec.longVal[flagName] || spec.longBool[flagName] {
						i++
						continue
					}
					// Fail-closed on unknown --flag=value option.
					return ""
				}
				if spec.longVal[tok] {
					i += 2
					continue
				}
				if spec.longBool[tok] {
					i++
					continue
				}
				// Fail-closed on unknown --flag option.
				return ""
			}

			// Short flag (-x), flag cluster (-xy), or attached value (-nprod).
			consumedNext := false
			for j := 1; j < len(tok); j++ {
				c := tok[j]
				if spec.shortVal[c] {
					if j == len(tok)-1 {
						consumedNext = true
					}
					break
				}
				if spec.shortBool[c] {
					continue
				}
				// Fail-closed on unknown short flag.
				return ""
			}
			if consumedNext {
				i += 2
			} else {
				i++
			}
			continue
		}

		// First non-flag positional token: must strictly match the CLI verb whitelist.
		if strings.HasPrefix(tok, "-") || strings.ContainsAny(tok, "/$=") {
			return ""
		}
		sub := strings.ToLower(tok)
		if sub == "." || sub == ".." || !isValidCommandKeyToken(sub) {
			return ""
		}
		if !spec.verbs[sub] {
			return ""
		}
		return sub
	}
	return ""
}

func findFirstCallExpr(stmts []*syntax.Stmt, depth int) *syntax.CallExpr {
	if depth > maxFingerprintASTDepth {
		return nil
	}
	for _, stmt := range stmts {
		if call := findFirstCallInStmt(stmt, depth+1); call != nil {
			return call
		}
	}
	return nil
}

func findFirstCallInStmt(stmt *syntax.Stmt, depth int) *syntax.CallExpr {
	if stmt == nil || stmt.Cmd == nil || depth > maxFingerprintASTDepth {
		return nil
	}
	switch c := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		if len(c.Args) > 0 {
			return c
		}
		return nil
	case *syntax.BinaryCmd:
		if call := findFirstCallInStmt(c.X, depth+1); call != nil {
			return call
		}
		return findFirstCallInStmt(c.Y, depth+1)
	case *syntax.Subshell:
		return findFirstCallExpr(c.Stmts, depth+1)
	case *syntax.Block:
		return findFirstCallExpr(c.Stmts, depth+1)
	case *syntax.TimeClause:
		return findFirstCallInStmt(c.Stmt, depth+1)
	case *syntax.CoprocClause:
		return findFirstCallInStmt(c.Stmt, depth+1)
	case *syntax.IfClause:
		if call := findFirstCallExpr(c.Cond, depth+1); call != nil {
			return call
		}
		if call := findFirstCallExpr(c.Then, depth+1); call != nil {
			return call
		}
		if c.Else != nil {
			return findFirstCallInStmt(&syntax.Stmt{Cmd: c.Else}, depth+1)
		}
		return nil
	case *syntax.WhileClause:
		if call := findFirstCallExpr(c.Cond, depth+1); call != nil {
			return call
		}
		return findFirstCallExpr(c.Do, depth+1)
	case *syntax.ForClause:
		return findFirstCallExpr(c.Do, depth+1)
	case *syntax.CaseClause:
		for _, item := range c.Items {
			if call := findFirstCallExpr(item.Stmts, depth+1); call != nil {
				return call
			}
		}
		return nil
	default:
		return nil
	}
}
