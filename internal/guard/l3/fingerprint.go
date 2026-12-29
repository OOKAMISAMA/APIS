package l3

import (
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
	shortVal map[byte]bool
	longVal  map[string]bool
}

// subcommandWhitelist defines the set of CLI tools whose first positional
// subcommand is preserved in the normalized command fingerprint (e.g. "docker logs"),
// along with known global value-taking flags that may appear before the subcommand
// so flag values (namespaces, unit names, hosts, configs) are never mistaken for
// subcommands or leaked into analytics tables.
var subcommandWhitelist = map[string]subcommandFlagSpec{
	"docker": {
		shortVal: map[byte]bool{'H': true, 'l': true, 'c': true},
		longVal: map[string]bool{
			"--host": true, "--log-level": true, "--context": true, "--config": true,
			"--tlscacert": true, "--tlscert": true, "--tlskey": true,
		},
	},
	"podman": {
		shortVal: map[byte]bool{'c': true, 'r': true},
		longVal: map[string]bool{
			"--connection": true, "--url": true, "--identity": true, "--log-level": true,
			"--root": true, "--runroot": true, "--runtime": true, "--storage-driver": true,
			"--cgroup-manager": true, "--events-backend": true, "--network-config-dir": true,
		},
	},
	"kubectl": {
		shortVal: map[byte]bool{'n': true, 's': true},
		longVal: map[string]bool{
			"--namespace": true, "--context": true, "--kubeconfig": true, "--cluster": true,
			"--user": true, "--server": true, "--token": true, "--as": true, "--as-group": true,
			"--certificate-authority": true, "--client-certificate": true, "--client-key": true,
			"--request-timeout": true, "--cache-dir": true,
		},
	},
	"helm": {
		shortVal: map[byte]bool{'n': true},
		longVal: map[string]bool{
			"--namespace": true, "--kube-context": true, "--kubeconfig": true,
			"--kube-apiserver": true, "--kube-token": true, "--kube-as-user": true,
			"--kube-as-group": true, "--kube-ca-file": true, "--registry-config": true,
			"--repository-cache": true, "--repository-config": true,
		},
	},
	"crictl": {
		shortVal: map[byte]bool{'r': true, 'i': true, 'c': true, 't': true},
		longVal: map[string]bool{
			"--runtime-endpoint": true, "--image-endpoint": true, "--config": true, "--timeout": true,
		},
	},
	"systemctl": {
		shortVal: map[byte]bool{'H': true, 'M': true, 't': true, 'p': true, 'n': true, 's': true, 'o': true},
		longVal: map[string]bool{
			"--host": true, "--machine": true, "--type": true, "--state": true,
			"--property": true, "--lines": true, "--root": true, "--signal": true,
			"--kill-whom": true, "--output": true, "--job-mode": true,
		},
	},
	"journalctl": {
		shortVal: map[byte]bool{
			'u': true, 'n': true, 'p': true, 't': true, 'g': true,
			'S': true, 'U': true, 'D': true, 'F': true, 'o': true, 'M': true,
		},
		longVal: map[string]bool{
			"--unit": true, "--user-unit": true, "--lines": true, "--priority": true,
			"--identifier": true, "--grep": true, "--since": true, "--until": true,
			"--directory": true, "--file": true, "--field": true, "--output": true,
			"--machine": true, "--namespace": true, "--root": true, "--cursor": true,
			"--after-cursor": true, "--facility": true, "--vacuum-size": true,
			"--vacuum-time": true, "--vacuum-files": true,
		},
	},
	"git": {
		shortVal: map[byte]bool{'C': true, 'c': true},
		longVal: map[string]bool{
			"--git-dir": true, "--work-tree": true, "--namespace": true,
			"--config-env": true, "--exec-path": true,
		},
	},
	"ip": {
		shortVal: map[byte]bool{'n': true, 'b': true, 'f': true},
		longVal: map[string]bool{
			"--netns": true, "--batch": true, "--family": true, "--color": true,
		},
	},
	"ss": {},
	"apt": {
		shortVal: map[byte]bool{'c': true, 'o': true, 't': true},
		longVal: map[string]bool{
			"--config-file": true, "--option": true, "--target-release": true,
		},
	},
	"apt-get": {
		shortVal: map[byte]bool{'c': true, 'o': true, 't': true},
		longVal: map[string]bool{
			"--config-file": true, "--option": true, "--target-release": true,
		},
	},
	"yum": {
		shortVal: map[byte]bool{'c': true, 'R': true, 'x': true, 'e': true, 'd': true},
		longVal: map[string]bool{
			"--config": true, "--releasever": true, "--enablerepo": true,
			"--disablerepo": true, "--exclude": true, "--installroot": true, "--setopt": true,
		},
	},
	"dnf": {
		shortVal: map[byte]bool{'c': true, 'R': true, 'x': true, 'e': true, 'd': true},
		longVal: map[string]bool{
			"--config": true, "--releasever": true, "--enablerepo": true,
			"--disablerepo": true, "--exclude": true, "--installroot": true, "--setopt": true,
		},
	},
	"service":      {},
	"ufw":          {},
	"firewall-cmd": {},
	"nginx": {
		shortVal: map[byte]bool{'c': true, 'p': true, 'e': true, 'g': true, 's': true},
	},
	"supervisorctl": {
		shortVal: map[byte]bool{'c': true, 's': true, 'u': true, 'p': true},
		longVal: map[string]bool{
			"--configuration": true, "--serverurl": true, "--username": true, "--password": true,
		},
	},
}

// ExtractCommandKey extracts a low-cardinality, sanitized command fingerprint
// from a raw shell command string using the L3 Bash AST parser.
//
// Security guarantees:
//   - Never falls back to regex or raw string splitting when AST parsing fails.
//   - Strips prefix wrappers (sudo, env, timeout, nice, nohup, etc.) and extracts
//     only the lowercase basename of the primary executable plus (for whitelisted
//     subcommand CLIs) a safe first subcommand token.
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

	if !isValidCommandKeyFinal(candidate) {
		return CommandKeyOther
	}
	return candidate
}

func extractSubcommand(args []ResolvedWord, spec subcommandFlagSpec) string {
	idx := consumeWrapperOptions(args, 1, spec.shortVal, spec.longVal)
	if idx >= len(args) {
		return ""
	}
	w := args[idx]
	if w.HasParamExp || w.HasDynamic || w.HasGlob || w.HasBrace {
		return ""
	}
	tok := strings.TrimSpace(w.Literal)
	if tok == "" || strings.HasPrefix(tok, "-") || strings.ContainsAny(tok, "/$=") {
		return ""
	}
	sub := strings.ToLower(tok)
	if sub == "." || sub == ".." || !isValidCommandKeyToken(sub) {
		return ""
	}
	return sub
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
