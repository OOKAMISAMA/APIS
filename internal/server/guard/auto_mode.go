package guard

import (
	"strconv"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
	"mvdan.cc/sh/v3/syntax"
)

// Layer 1B: Extended Positive Allowlist for Smart Auto Mode (`smart_ops` ONLY)
//
// In Smart Auto Mode v1.15.0:
//   - `smart_readonly` ONLY auto-approves Layer 1A (L1 read-only allowlist) in
//     the deterministic fast path and sends non-Layer-0 grey-zone commands to
//     the Layer 2 LLM reviewer.
//   - `smart_ops` additionally auto-approves Layer 1B commands in 0ms / 0 tokens
//     when they pass ALL strict AST structural gates and match an explicitly
//     validated, low-blast-radius operational L2 command family:
//       * `systemctl`: start/stop/restart/reload/try-restart/reload-or-restart/
//         enable/disable/reset-failed with safe static unit names, or `daemon-reload`.
//       * `service`: `<static-service>` + status/start/stop/restart/reload.
//       * `docker` / `podman`: start/stop/restart + static container names.
//       * `docker compose` / `docker-compose`: up -d/--detach (no --build),
//         restart/stop/start/pull/ps/logs (no -f/--follow) + static service names.
//       * `nginx`: `-t`, `-T`, `-s reload`, `-s reopen`.
//       * `supervisorctl`: status/start/stop/restart/reload + static process names.
//       * `curl`: pure read-only GET/HEAD HTTP(S) health probes (strict flag allowlist).
//       * `journalctl`: bounded `--vacuum-size=<literal>` / `--vacuum-time=<literal>`.
//
// Safe AST structural gate for Layer 1B:
//   - Single top-level statement (no `;` or newline statement lists).
//   - Bounded `&&` logical chain (up to 4 sub-statements); NO `||`, `&`, subshells,
//     blocks, control flow, or env assignments.
//   - Each sub-statement may be a single command or a bounded pipeline (<= 5 stages)
//     whose head matches Layer 1A or Layer 1B and whose trailing stages ALL match
//     Layer 1A (L1 read-only filters).
//   - Harmless `2>&1` redirection allowed; ALL other redirections forbidden.
//   - Restricted `sudo -n` / `sudo --non-interactive` prefix allowed (max 1 unwrap,
//     no `-u`/`-E`/`-i`/`-s`/`-C`/`-g`/`-D`, no bare sudo).
//   - Strict static WordPart allowlist: no `$VAR`, `$(...)`, `<(...)`, `{a,b}`,
//     `$'...'`, `$((...))`, ExtGlob, or unquoted globs.

const (
	maxAutoModeArgLen      = 128
	maxAutoCurlArgLen      = 512
	maxLayer1BChain        = 4
	maxLayer1BPipeSegments = 5
)

// canAutoApproveL2 returns true ONLY when stmts passes Layer 1B structural gates
// and every sub-statement satisfies Layer 1A (L1 read-only) or Layer 1B (safe L2).
func canAutoApproveL2(stmts []*syntax.Stmt, policy *policySnapshot) bool {
	if len(stmts) != 1 {
		return false
	}
	chain, ok := flattenLayer1BAndChain(stmts[0])
	if !ok || len(chain) == 0 || len(chain) > maxLayer1BChain {
		return false
	}
	for _, sub := range chain {
		if !canAutoApproveL2SubStmt(sub, policy) {
			return false
		}
	}
	return true
}

func flattenLayer1BAndChain(stmt *syntax.Stmt) ([]*syntax.Stmt, bool) {
	if stmt == nil || stmt.Cmd == nil {
		return nil, false
	}
	if stmt.Background || stmt.Negated || stmt.Coprocess || stmt.Disown {
		return nil, false
	}
	if !allHarmlessL1Redirs(stmt.Redirs) {
		return nil, false
	}
	if bin, ok := stmt.Cmd.(*syntax.BinaryCmd); ok {
		if bin.Op == syntax.AndStmt {
			left, lok := flattenLayer1BAndChain(bin.X)
			if !lok {
				return nil, false
			}
			right, rok := flattenLayer1BAndChain(bin.Y)
			if !rok {
				return nil, false
			}
			return append(left, right...), true
		}
		if bin.Op != syntax.Pipe {
			// Reject `||`, `|&`, etc.
			return nil, false
		}
	}
	return []*syntax.Stmt{stmt}, true
}

func canAutoApproveL2SubStmt(stmt *syntax.Stmt, policy *policySnapshot) bool {
	segs, _, ok := flattenPipeSegments(stmt)
	if !ok || len(segs) == 0 || len(segs) > maxLayer1BPipeSegments {
		return false
	}

	// Head segment: must be a simple CallExpr matching either Layer 1A or Layer 1B.
	headCall, isCall := segs[0].Cmd.(*syntax.CallExpr)
	if !isCall || !allHarmlessL1Redirs(segs[0].Redirs) {
		return false
	}
	if _, _, l1OK := checkL1CallExpr(headCall, policy); !l1OK {
		if !canAutoApproveL2CallExpr(headCall) {
			return false
		}
	}

	// All trailing pipeline stages MUST strictly satisfy Layer 1A (L1 read-only).
	for _, seg := range segs[1:] {
		if seg.Background || seg.Negated || seg.Coprocess || seg.Disown || !allHarmlessL1Redirs(seg.Redirs) {
			return false
		}
		segCall, ok := seg.Cmd.(*syntax.CallExpr)
		if !ok {
			return false
		}
		if _, _, l1OK := checkL1CallExpr(segCall, policy); !l1OK {
			return false
		}
	}
	return true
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

	// Allow restricted non-interactive `sudo -n` / `sudo --non-interactive` prefix.
	if args[0].PlainLiteral && args[0].Literal == "sudo" {
		inner, sudoOK, _ := unwrapSafeNonInteractiveSudo(args)
		if !sudoOK {
			return false
		}
		args = inner
	}

	// Command name must be a plain, unquoted, unescaped, pathless static literal.
	cmdWord := args[0]
	if !cmdWord.PlainLiteral || cmdWord.Literal == "" || strings.ContainsRune(cmdWord.Literal, '/') {
		return false
	}

	// Reject any unquoted glob, empty argument, or control character across all args.
	isCurl := cmdWord.Literal == "curl"
	maxLen := maxAutoModeArgLen
	if isCurl {
		maxLen = maxAutoCurlArgLen
	}
	for _, arg := range args {
		if arg.HasGlob || arg.Literal == "" || len(arg.Literal) > maxLen {
			return false
		}
		if isCurl {
			if hasASCIIControl(arg.Literal) {
				return false
			}
		} else {
			if hasControlOrWhitespace(arg.Literal) {
				return false
			}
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
	case "docker":
		if len(literals) >= 2 && literals[1] == "compose" {
			return allowAutoDockerCompose(literals[2:])
		}
		return allowAutoContainerRuntime(literals[1:])
	case "podman":
		return allowAutoContainerRuntime(literals[1:])
	case "docker-compose":
		return allowAutoDockerCompose(literals[1:])
	case "nginx":
		return allowAutoNginx(literals[1:])
	case "supervisorctl":
		return allowAutoSupervisorctl(literals[1:])
	case "curl":
		return allowAutoCurl(literals[1:])
	case "journalctl":
		return allowAutoJournalctlVacuum(literals[1:])
	default:
		// Strict default-deny for Layer 1B fast-path.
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
	case "reset-failed":
		if len(units) > 16 {
			return false
		}
		for _, u := range units {
			if !isSafeSystemdUnitName(u) {
				return false
			}
		}
		return true
	case "start", "stop", "restart", "reload", "try-restart", "reload-or-restart", "enable", "disable":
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

// allowAutoDockerCompose validates `docker compose` / `docker-compose` subcommands.
// Strictly forbids global options before the subcommand (`-f`/`--file`/`--env-file`/
// `--project-directory`), `--privileged`, `--build`, `exec`, `run`, `down`, `rm`, etc.
func allowAutoDockerCompose(args []string) bool {
	if len(args) == 0 {
		return false
	}
	// Reject any global option before subcommand (including -f, --file, --env-file, etc.).
	sub := args[0]
	if strings.HasPrefix(sub, "-") {
		return false
	}
	rest := args[1:]

	switch sub {
	case "up":
		hasDetach := false
		services := make([]string, 0, len(rest))
		for i := 0; i < len(rest); i++ {
			a := rest[i]
			if strings.HasPrefix(a, "-") {
				switch a {
				case "-d", "--detach":
					hasDetach = true
				case "--no-build", "--no-deps", "--no-recreate", "--wait":
					continue
				default:
					// Explicitly blocks --build, --privileged, -f, --file, --env-file, etc.
					return false
				}
				continue
			}
			if !isSafeSimpleIdentifier(a, false) {
				return false
			}
			services = append(services, a)
		}
		return hasDetach && len(services) <= 16

	case "restart", "stop":
		services := make([]string, 0, len(rest))
		for i := 0; i < len(rest); i++ {
			a := rest[i]
			if strings.HasPrefix(a, "-") {
				if a == "-t" || a == "--timeout" {
					if i+1 >= len(rest) || !isBoundedSmallUint(rest[i+1], 300) {
						return false
					}
					i++
					continue
				}
				if strings.HasPrefix(a, "--timeout=") {
					if !isBoundedSmallUint(strings.TrimPrefix(a, "--timeout="), 300) {
						return false
					}
					continue
				}
				return false
			}
			if !isSafeSimpleIdentifier(a, false) {
				return false
			}
			services = append(services, a)
		}
		return len(services) <= 16

	case "start":
		if len(rest) > 16 {
			return false
		}
		for _, a := range rest {
			if strings.HasPrefix(a, "-") || !isSafeSimpleIdentifier(a, false) {
				return false
			}
		}
		return true

	case "pull":
		services := make([]string, 0, len(rest))
		for _, a := range rest {
			if strings.HasPrefix(a, "-") {
				if a == "-q" || a == "--quiet" {
					continue
				}
				return false
			}
			if !isSafeSimpleIdentifier(a, false) {
				return false
			}
			services = append(services, a)
		}
		return len(services) <= 16

	case "ps":
		services := make([]string, 0, len(rest))
		for _, a := range rest {
			if strings.HasPrefix(a, "-") {
				switch a {
				case "-a", "--all", "-q", "--quiet", "--services":
					continue
				default:
					return false
				}
			}
			if !isSafeSimpleIdentifier(a, false) {
				return false
			}
			services = append(services, a)
		}
		return len(services) <= 16

	case "logs":
		services := make([]string, 0, len(rest))
		for i := 0; i < len(rest); i++ {
			a := rest[i]
			if strings.HasPrefix(a, "-") {
				switch {
				case a == "-t" || a == "--timestamps" || a == "--no-color" || a == "--no-log-prefix":
					continue
				case a == "-n" || a == "--tail":
					if i+1 >= len(rest) || !isBoundedSmallUint(rest[i+1], 2000) {
						return false
					}
					i++
					continue
				case strings.HasPrefix(a, "--tail="):
					if !isBoundedSmallUint(strings.TrimPrefix(a, "--tail="), 2000) {
						return false
					}
					continue
				case a == "--since" || a == "--until":
					if i+1 >= len(rest) || !isSafeDurationOrTimestamp(rest[i+1]) {
						return false
					}
					i++
					continue
				case strings.HasPrefix(a, "--since="):
					if !isSafeDurationOrTimestamp(strings.TrimPrefix(a, "--since=")) {
						return false
					}
					continue
				case strings.HasPrefix(a, "--until="):
					if !isSafeDurationOrTimestamp(strings.TrimPrefix(a, "--until=")) {
						return false
					}
					continue
				default:
					// Strictly blocks -f / --follow and unknown options.
					return false
				}
			}
			if !isSafeSimpleIdentifier(a, false) {
				return false
			}
			services = append(services, a)
		}
		return len(services) <= 16

	default:
		// Strictly blocks exec, run, down, rm, cp, build, config, etc.
		return false
	}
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

// allowAutoCurl allows strictly read-only GET/HEAD HTTP(S) health probes under
// Layer 1B (`smart_ops`). All upload, write, @file, socket, config, non-HTTP(S),
// and mutating HTTP method flags are rejected.
func allowAutoCurl(args []string) bool {
	allowedNoValShort := map[byte]bool{
		's': true, 'S': true, 'f': true, 'I': true, 'i': true,
		'L': true, 'k': true, 'v': true, '4': true, '6': true, 'g': true,
	}
	allowedValShort := map[byte]bool{
		'm': true, 'w': true, 'H': true, 'A': true, 'X': true,
	}
	allowedNoValLong := map[string]bool{
		"--silent": true, "--show-error": true, "--fail": true,
		"--head": true, "--include": true, "--location": true,
		"--insecure": true, "--verbose": true, "--ipv4": true, "--ipv6": true,
		"--http1.1": true, "--http2": true, "--globoff": true, "--compressed": true,
	}
	allowedValLong := map[string]bool{
		"--max-time": true, "--connect-timeout": true, "--write-out": true,
		"--header": true, "--user-agent": true, "--resolve": true,
		"--max-redirs": true, "--request": true,
	}

	endOfOpts := false
	var urls []string

	validateVal := func(flagName, val string) bool {
		if val == "" {
			return false
		}
		switch flagName {
		case "-H", "--header", "-w", "--write-out":
			if strings.HasPrefix(strings.TrimSpace(val), "@") {
				return false
			}
		case "-X", "--request":
			if val != "GET" && val != "HEAD" {
				return false
			}
		case "-m", "--max-time", "--connect-timeout":
			if !isSafePositiveFloatOrUint(val, 120) {
				return false
			}
		case "--max-redirs":
			if !isBoundedSmallUint(val, 20) {
				return false
			}
		}
		return true
	}

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if !endOfOpts {
			if tok == "--" {
				endOfOpts = true
				continue
			}
			if strings.HasPrefix(tok, "--") {
				flag := tok
				hasEq := false
				eqVal := ""
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
					hasEq = true
					eqVal = tok[eq+1:]
				}
				if allowedNoValLong[flag] {
					if hasEq {
						return false
					}
					continue
				}
				if allowedValLong[flag] {
					val := eqVal
					if !hasEq {
						if i+1 >= len(args) {
							return false
						}
						i++
						val = args[i]
					}
					if !validateVal(flag, val) {
						return false
					}
					continue
				}
				return false
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if allowedNoValShort[ch] {
						continue
					}
					if allowedValShort[ch] {
						var val string
						if j == len(tok)-1 {
							if i+1 >= len(args) {
								return false
							}
							i++
							val = args[i]
						} else {
							val = tok[j+1:]
						}
						if !validateVal("-"+string(ch), val) {
							return false
						}
						break
					}
					return false
				}
				continue
			}
			if tok == "-" {
				return false
			}
		}
		urls = append(urls, tok)
	}

	if len(urls) == 0 || len(urls) > 4 {
		return false
	}
	for _, u := range urls {
		if hasControlOrWhitespace(u) {
			return false
		}
		lower := strings.ToLower(u)
		if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			return false
		}
	}
	return true
}

// allowAutoJournalctlVacuum allows bounded systemd journal log cleanup via
// `--vacuum-size=<literal>` or `--vacuum-time=<literal>` under Layer 1B (`smart_ops`).
func allowAutoJournalctlVacuum(args []string) bool {
	if len(args) == 0 {
		return false
	}
	hasVacuum := false
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch {
		case tok == "--no-pager" || tok == "--quiet" || tok == "-q" || tok == "--system" || tok == "--user":
			continue
		case strings.HasPrefix(tok, "--vacuum-size="):
			val := strings.TrimPrefix(tok, "--vacuum-size=")
			if !isSafeVacuumLiteral(val) {
				return false
			}
			hasVacuum = true
		case tok == "--vacuum-size":
			if i+1 >= len(args) || !isSafeVacuumLiteral(args[i+1]) {
				return false
			}
			i++
			hasVacuum = true
		case strings.HasPrefix(tok, "--vacuum-time="):
			val := strings.TrimPrefix(tok, "--vacuum-time=")
			if !isSafeVacuumLiteral(val) {
				return false
			}
			hasVacuum = true
		case tok == "--vacuum-time":
			if i+1 >= len(args) || !isSafeVacuumLiteral(args[i+1]) {
				return false
			}
			i++
			hasVacuum = true
		default:
			return false
		}
	}
	return hasVacuum
}

func isSafeVacuumLiteral(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	if s[0] < '0' || s[0] > '9' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= '0' && c <= '9') ||
			(c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			c == '.'
		if !ok {
			return false
		}
	}
	return true
}

func isSafeDurationOrTimestamp(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	if strings.HasPrefix(s, "-") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= '0' && c <= '9') ||
			(c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			c == '-' || c == ':' || c == '.' || c == '+'
		if !ok {
			return false
		}
	}
	return true
}

func isSafePositiveFloatOrUint(s string, maxVal float64) bool {
	if s == "" || len(s) > 16 {
		return false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 || v > maxVal {
		return false
	}
	return true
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
	if s == "" || len(s) > 5 {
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

func hasASCIIControl(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}
