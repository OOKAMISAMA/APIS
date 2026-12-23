package guard

import (
	"strconv"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
	"mvdan.cc/sh/v3/syntax"
)

// Positive Allowlist for Temporary Auto-Mode (auto_mode_until)
//
// Why a strict Positive Allowlist (Default-Deny) instead of a command blacklist?
// Arbitrary static Linux utilities (GTFOBins such as tar --checkpoint-action=exec,
// git -c alias.*=!, make, zip, rsync, ssh, openssl, find, etc.) can execute
// arbitrary commands even inside a single static simple command without shell
// metacharacters. Chasing GTFOBins with a denylist is structurally unsound.
//
// Therefore, during temporary `auto_mode_until`, EVERY L2 command defaults to
// AutoApproveBlocked=true unless it satisfies ALL strict static AST gates AND
// matches an explicitly validated, low-blast-radius operational command family:
//
//  1. Not downgraded from L1/L3 with an explicit no-auto hazard.
//  2. AST contains ONLY a single simple static CallExpr: no pipelines (`|`),
//     no chaining (`;`, `&&`, `||`), no compound blocks `{ }`, no subshells `( )`,
//     no control flow, no background/negated/coproc statements, no env assignments,
//     and NO I/O redirections.
//  3. No dynamic expansion whatsoever (`$VAR`, `$(...)`, `<(...)`, `{a,b}`,
//     `$'...'`, `$((...))`, ExtGlob) and NO unquoted globs.
//  4. Command name is an unquoted, unescaped, pathless static literal matching
//     one of the explicitly validated operational L2 command families:
//     - `systemctl`: start/stop/restart/reload/try-restart/reload-or-restart
//       with safe static unit names, or `daemon-reload` (no dangerous options
//       like `--root`/`-H`/`--host`, no power/mode target units).
//     - `service`: `<static-service>` + status/start/stop/restart/reload.
//     - `docker` / `podman`: start/stop/restart + static container names.
//     - `nginx`: `-t`, `-T`, `-s reload`, `-s reopen`.
//     - `supervisorctl`: status/start/stop/restart/reload + static process
//       names (no config/auth options or dangerous subcommands).
//
// Why is `pm2` intentionally EXCLUDED from the auto_mode positive allowlist?
//   1. `pm2 start <name>` falls back to `path.resolve(cwd, <name>)` when no
//      existing process matches `<name>`, directly executing extensionless
//      local files in the working directory as Node.js scripts. Filename
//      extension denylists cannot close this process-name/file-path ambiguity.
//   2. `pm2 restart` / `pm2 reload` / `pm2 stop` also accept local ecosystem
//      config files (evaluating JS configs via `require()`), and PM2 CLI
//      argument resolution semantics can drift across versions.
//   Static AST inspection cannot prove a `pm2` argument resolves strictly to
//   an already-registered process, so all `pm2` commands remain L2 with
//   AutoApproveBlocked=true (explicit human approval required).
//
// All other L2 commands (including tar, git, make, zip, rsync, ssh, openssl,
// find, curl, rm, chmod, etc.) are strictly AutoApproveBlocked=true and fall
// back to explicit human approval. Human approval and L1 read-only allowlist
// behavior remain unaffected.

const maxAutoModeArgLen = 128

// canAutoApproveL2 returns true ONLY when stmts is a single simple static
// command that passes both strict AST structural gates and the positive L2
// operational allowlist.
func canAutoApproveL2(stmts []*syntax.Stmt) bool {
	if len(stmts) != 1 {
		return false
	}
	return canAutoApproveL2Stmt(stmts[0])
}

func canAutoApproveL2Stmt(stmt *syntax.Stmt) bool {
	if stmt == nil || stmt.Cmd == nil {
		return false
	}
	if stmt.Background || stmt.Negated || stmt.Coprocess || stmt.Disown {
		return false
	}
	// Reject any I/O redirection (`>`, `>>`, `<>`, `>|`, `<`, `&>`, etc.).
	if len(stmt.Redirs) > 0 {
		return false
	}
	// Require a single simple CallExpr (no pipelines, blocks, subshells, loops, etc.).
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok {
		return false
	}
	return canAutoApproveL2CallExpr(call)
}

func canAutoApproveL2CallExpr(call *syntax.CallExpr) bool {
	if len(call.Assigns) > 0 || len(call.Args) == 0 {
		return false
	}
	// Enforce the same strict static WordPart allowlist as L1 (no $VAR, $(...),
	// <(...), {a,b}, $'...', $((...)), ExtGlob).
	for _, w := range call.Args {
		if _, ok := checkL1WordParts(w); !ok {
			return false
		}
	}
	args := l3.ResolveWords(call.Args)
	if len(args) == 0 {
		return false
	}
	// Command name must be a plain, unquoted, unescaped, pathless static literal.
	cmdWord := args[0]
	if !cmdWord.PlainLiteral || cmdWord.Literal == "" || strings.ContainsRune(cmdWord.Literal, '/') {
		return false
	}
	// Reject any unquoted glob, empty argument, or control character across all args.
	for _, arg := range args {
		if arg.HasGlob || arg.Literal == "" || len(arg.Literal) > maxAutoModeArgLen {
			return false
		}
		if hasControlOrWhitespace(arg.Literal) {
			return false
		}
	}

	literals := make([]string, len(args))
	for i, a := range args {
		literals[i] = a.Literal
	}

	switch literals[0] {
	case "systemctl":
		return allowAutoSystemctl(literals[1:])
	case "service":
		return allowAutoService(literals[1:])
	case "docker", "podman":
		return allowAutoContainerRuntime(literals[1:])
	case "nginx":
		return allowAutoNginx(literals[1:])
	case "supervisorctl":
		return allowAutoSupervisorctl(literals[1:])
	default:
		// Strict default-deny: any command outside the positive allowlist
		// requires explicit human approval even during auto_mode_until.
		return false
	}
}

func allowAutoSystemctl(args []string) bool {
	if len(args) == 0 {
		return false
	}
	// Only allow harmless display/quiet flags; reject all other flags including
	// --root, -H, --host, -M, --machine, --user, --force, --now, etc.
	positionals := make([]string, 0, len(args))
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			switch a {
			case "--no-pager", "--quiet", "-q":
				continue
			default:
				return false
			}
		}
		positionals = append(positionals, a)
	}
	if len(positionals) == 0 {
		return false
	}
	sub := positionals[0]
	units := positionals[1:]
	switch sub {
	case "daemon-reload":
		return len(units) == 0
	case "start", "stop", "restart", "reload", "try-restart", "reload-or-restart":
		if len(units) == 0 || len(units) > 16 {
			return false
		}
		for _, u := range units {
			if !isSafeSystemdUnitName(u) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func isSafeSystemdUnitName(unit string) bool {
	if unit == "" || len(unit) > maxAutoModeArgLen {
		return false
	}
	if strings.HasPrefix(unit, "-") || strings.HasPrefix(unit, ".") {
		return false
	}
	if strings.Contains(unit, "..") || strings.ContainsAny(unit, `/\`) {
		return false
	}
	for i := 0; i < len(unit); i++ {
		c := unit[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' || c == '@') {
			return false
		}
	}
	lower := strings.ToLower(unit)
	// Forbid ALL .target units (power, mode switching, runlevel, default.target, etc.).
	if strings.HasSuffix(lower, ".target") {
		return false
	}
	// Strip common systemd unit suffixes before checking blocked prefixes.
	base := lower
	for _, suf := range []string{".service", ".socket", ".timer", ".mount", ".path", ".scope", ".slice"} {
		if strings.HasSuffix(base, suf) {
			base = strings.TrimSuffix(base, suf)
			break
		}
	}
	// Strip template instance part if present (e.g. reboot@foo -> reboot).
	if idx := strings.IndexByte(base, '@'); idx >= 0 {
		base = base[:idx]
	}
	return !isDangerousPowerOrModeUnit(base)
}

func isDangerousPowerOrModeUnit(lowerBase string) bool {
	blockedPrefixes := []string{
		"reboot",
		"poweroff",
		"halt",
		"shutdown",
		"kexec",
		"rescue",
		"emergency",
		"default",
		"ctrl-alt-del",
		"exit",
		"suspend",
		"hibernate",
		"hybrid-sleep",
		"sleep",
		"final",
		"umount",
		"runlevel",
		"initrd",
		"sysinit",
		"basic",
		"multi-user",
		"graphical",
		"systemd-reboot",
		"systemd-poweroff",
		"systemd-halt",
		"systemd-kexec",
		"systemd-shutdown",
		"systemd-suspend",
		"systemd-hibernate",
		"systemd-hybrid-sleep",
		"systemd-exit",
	}
	for _, p := range blockedPrefixes {
		if lowerBase == p || strings.HasPrefix(lowerBase, p) {
			return true
		}
	}
	return false
}

func allowAutoService(args []string) bool {
	if len(args) != 2 {
		return false
	}
	name, action := args[0], args[1]
	switch action {
	case "status", "start", "stop", "restart", "reload":
	default:
		return false
	}
	if !isSafeSimpleIdentifier(name, true) {
		return false
	}
	lower := strings.ToLower(name)
	if isDangerousPowerOrModeUnit(lower) {
		return false
	}
	switch lower {
	case "single", "rc", "rcs", "killprocs", "sendsigs", "umountfs", "umountroot":
		return false
	}
	return true
}

func allowAutoContainerRuntime(args []string) bool {
	if len(args) < 2 {
		return false
	}
	// No global options before subcommand (blocks -H, --host, --context, --root, etc.).
	switch args[0] {
	case "start", "stop", "restart":
	default:
		return false
	}
	containers := make([]string, 0, len(args)-1)
	for i := 1; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			// Allow only bounded timeout option on stop/restart.
			if args[0] == "stop" || args[0] == "restart" {
				if a == "-t" || a == "--time" {
					if i+1 >= len(args) || !isBoundedSmallUint(args[i+1], 300) {
						return false
					}
					i++
					continue
				}
				if strings.HasPrefix(a, "--time=") {
					val := strings.TrimPrefix(a, "--time=")
					if !isBoundedSmallUint(val, 300) {
						return false
					}
					continue
				}
			}
			return false
		}
		if !isSafeSimpleIdentifier(a, false) {
			return false
		}
		containers = append(containers, a)
	}
	return len(containers) >= 1 && len(containers) <= 16
}

func allowAutoNginx(args []string) bool {
	if len(args) == 1 {
		return args[0] == "-t" || args[0] == "-T"
	}
	if len(args) == 2 && args[0] == "-s" {
		return args[1] == "reload" || args[1] == "reopen"
	}
	return false
}

func allowAutoSupervisorctl(args []string) bool {
	if len(args) == 0 {
		return false
	}
	// No global options before subcommand (blocks -c, -s, -u, -p, etc.).
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "status":
		if len(rest) > 16 {
			return false
		}
		for _, p := range rest {
			if !isSafeSupervisorProcessName(p) {
				return false
			}
		}
		return true
	case "reload":
		return len(rest) == 0
	case "start", "stop", "restart":
		if len(rest) == 0 || len(rest) > 16 {
			return false
		}
		for _, p := range rest {
			if !isSafeSupervisorProcessName(p) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func isSafeSupervisorProcessName(name string) bool {
	if name == "" || len(name) > maxAutoModeArgLen {
		return false
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, ":") {
		return false
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' || c == ':') {
			return false
		}
	}
	return true
}

func isSafeSimpleIdentifier(s string, allowAt bool) bool {
	if s == "" || len(s) > maxAutoModeArgLen {
		return false
	}
	if strings.HasPrefix(s, "-") || strings.HasPrefix(s, ".") {
		return false
	}
	if strings.Contains(s, "..") || strings.ContainsAny(s, `/\`) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-' ||
			(allowAt && c == '@')
		if !ok {
			return false
		}
	}
	return true
}

func isBoundedSmallUint(s string, maxVal int) bool {
	if s == "" || len(s) > 4 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(s)
	return err == nil && n >= 0 && n <= maxVal
}

func hasControlOrWhitespace(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}
