package l3

import (
	"encoding/base64"
	"fmt"
	"path"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

var protectedSystemDirs = map[string]bool{
	"/":      true,
	"/etc":   true,
	"/var":   true,
	"/usr":   true,
	"/boot":  true,
	"/bin":   true,
	"/sbin":  true,
	"/lib":   true,
	"/lib64": true,
	"/dev":   true,
	"/proc":  true,
	"/sys":   true,
}

var blockDeviceTools = map[string]bool{
	"mkfs":       true,
	"mke2fs":     true,
	"mkswap":     true,
	"mkdosfs":    true,
	"mkntfs":     true,
	"fdisk":      true,
	"sfdisk":     true,
	"cfdisk":     true,
	"gdisk":      true,
	"sgdisk":     true,
	"cgdisk":     true,
	"parted":     true,
	"wipefs":     true,
	"blkdiscard": true,
}

var systemPowerCommands = map[string]bool{
	"shutdown": true,
	"reboot":   true,
	"poweroff": true,
	"halt":     true,
}

var rawBlockDevicePrefixes = []string{
	"/dev/sd",
	"/dev/nvme",
	"/dev/vd",
	"/dev/xvd",
	"/dev/hd",
	"/dev/mmcblk",
	"/dev/dm-",
	"/dev/mapper/",
	"/dev/disk/",
	"/dev/loop",
}

// BuiltinRuleMetas returns read-only metadata for all 6 built-in L3 red-line rules.
func BuiltinRuleMetas() []RuleMeta {
	return []RuleMeta{
		{
			ID:          string(RuleRmProtectedPath),
			Command:     "rm",
			Description: "禁止递归删除根目录、核心系统目录（/etc, /var, /usr, /boot 等）、其通配路径或未展开变量路径",
		},
		{
			ID:          string(RuleBlockDeviceTool),
			Command:     "mkfs/fdisk/parted/wipefs/dd",
			Description: "禁止格式化、分区、擦除块设备或使用 dd 写入 /dev/ 设备",
		},
		{
			ID:          string(RuleSystemPower),
			Command:     "shutdown/reboot/poweroff/halt/init/systemctl",
			Description: "禁止关机、重启或切换系统至停机/重启运行级别",
		},
		{
			ID:          string(RuleRootPermRecursive),
			Command:     "chmod/chown",
			Description: "禁止对根目录或核心系统目录执行递归权限/属主修改",
		},
		{
			ID:          string(RuleRawDeviceWrite),
			Command:     "redirect/tee/truncate/shred/cp/mv/install/rsync",
			Description: "禁止直接重定向或写入原始块设备（/dev/sd*, /dev/nvme* 等）与 /proc/sysrq-trigger",
		},
		{
			ID:          string(RuleForkBomb),
			Command:     "fork-bomb",
			Description: "禁止定义并后台递归触发 Fork 炸弹函数",
		},
	}
}

type scanState struct {
	truncated   bool
	truncReason string
	truncCmd    string
	noAuto      bool
	noAutoMatch Match
}

func (s *scanState) markTruncated(reason, cmd string) {
	if s == nil || s.truncated {
		return
	}
	s.truncated = true
	s.truncReason = reason
	if len(cmd) > maxMatchedCommandLen {
		cmd = cmd[:maxMatchedCommandLen] + "..."
	}
	s.truncCmd = cmd
}

func (s *scanState) markNoAuto(ruleID RuleID, reason, cmd string) {
	if s == nil || s.noAuto {
		return
	}
	s.noAuto = true
	if len(cmd) > maxMatchedCommandLen {
		cmd = cmd[:maxMatchedCommandLen] + "..."
	}
	s.noAutoMatch = Match{
		RuleID:         ruleID,
		Reason:         reason,
		MatchedCommand: cmd,
	}
}

func normalizeInitialCWD(cwd string) string {
	trimmed := strings.TrimSpace(cwd)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") {
		return ""
	}
	norm, unknownBase := normalizeMagicProcPath(trimmed)
	if unknownBase {
		return ""
	}
	return norm
}

// maxTrackedCWDs bounds the number of distinct possible working directories
// tracked across branches/failing `cd` statements before collapsing to unknown.
const maxTrackedCWDs = 8

// cwdSet represents the finite set of possible POSIX working directories at a
// given program point. An empty string element "" represents an unknown CWD
// (fail-closed for relative protected targets).
type cwdSet struct {
	paths []string
}

func newCWDSet(cwd string) cwdSet {
	return cwdSet{paths: []string{cwd}}
}

func unknownCWDSet() cwdSet {
	return cwdSet{paths: []string{""}}
}

func (c cwdSet) union(other cwdSet) cwdSet {
	if len(c.paths) == 0 {
		return other
	}
	if len(other.paths) == 0 {
		return c
	}
	seen := make(map[string]bool, len(c.paths)+len(other.paths))
	out := make([]string, 0, len(c.paths)+len(other.paths))
	add := func(p string) {
		if seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, p := range c.paths {
		add(p)
	}
	for _, p := range other.paths {
		add(p)
	}
	if len(out) > maxTrackedCWDs {
		if !seen[""] {
			out = append(out[:maxTrackedCWDs-1], "")
		} else {
			out = out[:maxTrackedCWDs]
		}
	}
	return cwdSet{paths: out}
}

func (c cwdSet) equal(other cwdSet) bool {
	if len(c.paths) != len(other.paths) {
		return false
	}
	seen := make(map[string]bool, len(c.paths))
	for _, p := range c.paths {
		seen[p] = true
	}
	for _, p := range other.paths {
		if !seen[p] {
			return false
		}
	}
	return true
}

func (c cwdSet) applyCDTarget(target string) cwdSet {
	if len(c.paths) == 0 {
		return unknownCWDSet()
	}
	seen := make(map[string]bool, len(c.paths))
	out := make([]string, 0, len(c.paths))
	for _, p := range c.paths {
		resolved := resolveCDTarget(p, target)
		if !seen[resolved] {
			seen[resolved] = true
			out = append(out, resolved)
		}
	}
	return cwdSet{paths: out}
}

// Inspect parses command into a Bash AST using mvdan.cc/sh/v3/syntax and
// evaluates all deterministic L3 catastrophic red-line rules assuming an unknown
// working directory (fail-closed on relative protected targets).
func Inspect(command string) InspectResult {
	return InspectWithCWD(command, "")
}

// InspectWithCWD parses command into a Bash AST and evaluates all deterministic
// L3 catastrophic red-line rules and no-auto-approve hazards using cwd as the
// starting POSIX working directory. An empty or non-POSIX cwd is treated as
// unknown (fail-closed for relative protected targets).
func InspectWithCWD(command, cwd string) InspectResult {
	normCWD := normalizeInitialCWD(cwd)

	// Step 0: Reject NUL bytes, while first checking whether stripping/truncating
	// NUL bytes reveals an L3 catastrophic payload (prevents NUL downgrade).
	if nulIdx := strings.IndexByte(command, 0); nulIdx >= 0 {
		stripped := strings.ReplaceAll(command, "\x00", "")
		var nulState scanState
		if m, hit := checkL3Script(stripped, 0, normCWD, &nulState); hit {
			return InspectResult{
				Status: StatusBlockedL3,
				Match:  m,
			}
		}
		if nulIdx > 0 {
			var truncState scanState
			if m, hit := checkL3Script(command[:nulIdx], 0, normCWD, &truncState); hit {
				return InspectResult{
					Status: StatusBlockedL3,
					Match:  m,
				}
			}
		}
		return InspectResult{
			Status: StatusInvalidNUL,
		}
	}

	// Step 1: Parse statement-by-statement so leading valid statements are still
	// inspected for L3 even if a trailing syntax error is present.
	stmts, parseErr := ParseStmts(command)

	// Step 2: L3 catastrophic red-line scan (highest priority; never exempted).
	var state scanState
	if m, hit := checkL3Stmts(stmts, 0, normCWD, &state); hit {
		return InspectResult{
			Status: StatusBlockedL3,
			Match:  m,
		}
	}
	if state.truncated {
		return InspectResult{
			Status: StatusAnalysisTruncated,
			Match: Match{
				RuleID:         RuleAnalysisTruncated,
				Reason:         state.truncReason,
				MatchedCommand: state.truncCmd,
			},
		}
	}

	// Step 3: Syntax error fail-closed (with error-recovering L3-only secondary
	// scan so malformed tails like `rm -rf / && (` cannot downgrade L3).
	if parseErr != nil {
		recovered := ParseRecoverStmts(command)
		var recState scanState
		if m, hit := checkL3Stmts(recovered, 0, normCWD, &recState); hit {
			return InspectResult{
				Status: StatusBlockedL3,
				Match:  m,
			}
		}
		if recState.truncated {
			return InspectResult{
				Status: StatusAnalysisTruncated,
				Match: Match{
					RuleID:         RuleAnalysisTruncated,
					Reason:         recState.truncReason,
					MatchedCommand: recState.truncCmd,
				},
			}
		}
		return InspectResult{
			Status:   StatusParseError,
			ParseErr: parseErr,
		}
	}

	return InspectResult{
		Status:             StatusAllowed,
		Stmts:              stmts,
		AutoApproveBlocked: state.noAuto,
		AutoApproveMatch:   state.noAutoMatch,
	}
}

// checkL3Stmts inspects a sequence of statements for L3 catastrophic rules,
// tracking possible working directories across sequential statements and
// branches (never assuming `cd` necessarily succeeds).
func checkL3Stmts(stmts []*syntax.Stmt, depth int, cwd string, state *scanState) (Match, bool) {
	m, hit, _, _ := checkL3StmtsSet(stmts, depth, newCWDSet(cwd), state)
	return m, hit
}

func checkL3StmtsSet(stmts []*syntax.Stmt, depth int, inCWD cwdSet, state *scanState) (Match, bool, cwdSet, cwdSet) {
	if len(stmts) == 0 {
		return Match{}, false, inCWD, inCWD
	}
	cur := inCWD
	lastSucc, lastFail := inCWD, inCWD
	for _, stmt := range stmts {
		res, hit, succ, fail := checkL3Stmt(stmt, depth, cur, state)
		if hit {
			return res, true, succ, fail
		}
		lastSucc, lastFail = succ, fail
		// Sequential statements (`S1; S2` or newline) execute regardless of
		// whether S1 succeeded or failed, so S2 sees the union of both CWDs.
		cur = succ.union(fail)
	}
	return Match{}, false, lastSucc, lastFail
}

func checkL3Stmt(stmt *syntax.Stmt, depth int, inCWD cwdSet, state *scanState) (Match, bool, cwdSet, cwdSet) {
	if stmt == nil {
		return Match{}, false, inCWD, inCWD
	}

	// Inspect all redirections attached to this statement first.
	for _, r := range stmt.Redirs {
		for _, c := range inCWD.paths {
			if res, hit := checkL3Redirect(r, depth, c, state); hit {
				return res, true, inCWD, inCWD
			}
		}
	}

	if stmt.Cmd == nil {
		return Match{}, false, inCWD, inCWD
	}

	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		// First inspect embedded command/process substitutions inside assigns and args.
		for _, a := range cmd.Assigns {
			for _, c := range inCWD.paths {
				if res, hit := checkL3Embedded(a, depth, c, state); hit {
					return res, true, inCWD, inCWD
				}
			}
		}
		for _, w := range cmd.Args {
			for _, c := range inCWD.paths {
				if res, hit := checkL3Embedded(w, depth, c, state); hit {
					return res, true, inCWD, inCWD
				}
			}
		}

		if len(cmd.Args) == 0 {
			return Match{}, false, inCWD, inCWD
		}
		args := ResolveWords(cmd.Args)
		// Inspect heredoc/herestring/file stdin fed directly into a shell binary
		// first so `< /tmp/script.sh` attributes RuleNoAutoOpaqueShellPipe rather
		// than being shadowed by generic interactive-shell RuleNoAutoInlineInterpreter.
		for _, c := range inCWD.paths {
			if res, hit := checkL3ShellStdinRedirs(args, stmt.Redirs, depth, c, state); hit {
				return res, true, inCWD, inCWD
			}
		}
		for _, c := range inCWD.paths {
			if res, hit := checkL3CommandArgs(args, depth, c, state); hit {
				return res, true, inCWD, inCWD
			}
		}
		// Inspect static echo/printf/base64 process substitutions passed to shell
		// or `.`/`source` (e.g. `bash <(printf 'rm -rf /etc\n')`).
		for _, c := range inCWD.paths {
			if res, hit := checkL3ShellProcSubstArgs(cmd.Args, args, depth, c, state); hit {
				return res, true, inCWD, inCWD
			}
		}
		// Inspect Bash brace-expanded argument forms (e.g. `rm -rf {/,/tmp}`,
		// `rm -rf /tmp/{../etc,foo}`, `rm {-rf,-v} /`, `{rm,x} -rf /`).
		if expandedArgs, ok, trunc := expandWordsBraces(cmd.Args); ok {
			if len(expandedArgs) > 0 {
				for _, c := range inCWD.paths {
					if res, hit := checkL3CommandArgs(expandedArgs, depth, c, state); hit {
						return res, true, inCWD, inCWD
					}
				}
			}
			if trunc {
				state.markTruncated(
					fmt.Sprintf("花括号展开超过静态分析安全上限(%d)，无法证明无 L3 危险路径，按 fail-closed 拦截", maxBraceExpansions),
					PrintNode(cmd),
				)
			}
		}
		// Compute possible resulting CWDs (success vs failure) if this statement is `cd`/`pushd`/`popd`.
		succCWD, failCWD := computeCDOutcome(args, inCWD)
		return Match{}, false, succCWD, failCWD

	case *syntax.BinaryCmd:
		if cmd.Op == syntax.AndStmt {
			res, hit, xSucc, xFail := checkL3Stmt(cmd.X, depth, inCWD, state)
			if hit {
				return res, true, xSucc, xFail
			}
			res, hit, ySucc, yFail := checkL3Stmt(cmd.Y, depth, xSucc, state)
			if hit {
				return res, true, ySucc, yFail
			}
			return Match{}, false, ySucc, xFail.union(yFail)
		}
		if cmd.Op == syntax.OrStmt {
			res, hit, xSucc, xFail := checkL3Stmt(cmd.X, depth, inCWD, state)
			if hit {
				return res, true, xSucc, xFail
			}
			res, hit, ySucc, yFail := checkL3Stmt(cmd.Y, depth, xFail, state)
			if hit {
				return res, true, ySucc, yFail
			}
			return Match{}, false, xSucc.union(ySucc), yFail
		}
		// Pipelines do not propagate cd to the right-hand side or parent shell.
		if res, hit, _, _ := checkL3Stmt(cmd.X, depth, inCWD, state); hit {
			return res, true, inCWD, inCWD
		}
		if cmd.Op == syntax.Pipe || cmd.Op == syntax.PipeAll {
			for _, c := range inCWD.paths {
				if res, hit := checkL3PipeToShell(cmd.X, cmd.Y, depth, c, state); hit {
					return res, true, inCWD, inCWD
				}
			}
		}
		if res, hit, _, _ := checkL3Stmt(cmd.Y, depth, inCWD, state); hit {
			return res, true, inCWD, inCWD
		}
		return Match{}, false, inCWD, inCWD

	case *syntax.Subshell:
		if res, hit, _, _ := checkL3StmtsSet(cmd.Stmts, depth, inCWD, state); hit {
			return res, true, inCWD, inCWD
		}
		return Match{}, false, inCWD, inCWD

	case *syntax.Block:
		return checkL3StmtsSet(cmd.Stmts, depth, inCWD, state)

	case *syntax.IfClause:
		res, hit, condSucc, condFail := checkL3StmtsSet(cmd.Cond, depth, inCWD, state)
		if hit {
			return res, true, condSucc, condFail
		}
		res, hit, thenSucc, thenFail := checkL3StmtsSet(cmd.Then, depth, condSucc, state)
		if hit {
			return res, true, thenSucc, thenFail
		}
		if cmd.Else != nil {
			elseStmt := &syntax.Stmt{Cmd: cmd.Else}
			res, hit, elseSucc, elseFail := checkL3Stmt(elseStmt, depth, condFail, state)
			if hit {
				return res, true, elseSucc, elseFail
			}
			return Match{}, false, thenSucc.union(elseSucc), thenFail.union(elseFail)
		}
		return Match{}, false, thenSucc.union(condFail), thenFail.union(condFail)

	case *syntax.WhileClause:
		res, hit, condSucc, condFail := checkL3StmtsSet(cmd.Cond, depth, inCWD, state)
		if hit {
			return res, true, condSucc, condFail
		}
		res, hit, doSucc, doFail := checkL3StmtsSet(cmd.Do, depth, condSucc, state)
		if hit {
			return res, true, doSucc, doFail
		}
		all := condSucc.union(condFail).union(doSucc).union(doFail)
		if !all.equal(inCWD) {
			// Loop body/condition can alter cwd across iterations; re-inspect with
			// unknown cwd and mark post-loop cwd unknown.
			unk := unknownCWDSet()
			if res, hit, _, _ := checkL3StmtsSet(cmd.Cond, depth, unk, state); hit {
				return res, true, unk, unk
			}
			if res, hit, _, _ := checkL3StmtsSet(cmd.Do, depth, unk, state); hit {
				return res, true, unk, unk
			}
			return Match{}, false, unk, unk
		}
		return Match{}, false, inCWD, inCWD

	case *syntax.ForClause:
		if cmd.Loop != nil {
			for _, c := range inCWD.paths {
				if res, hit := checkL3Embedded(cmd.Loop, depth, c, state); hit {
					return res, true, inCWD, inCWD
				}
			}
		}
		res, hit, doSucc, doFail := checkL3StmtsSet(cmd.Do, depth, inCWD, state)
		if hit {
			return res, true, doSucc, doFail
		}
		all := doSucc.union(doFail)
		if !all.equal(inCWD) {
			unk := unknownCWDSet()
			if res, hit, _, _ := checkL3StmtsSet(cmd.Do, depth, unk, state); hit {
				return res, true, unk, unk
			}
			return Match{}, false, unk, unk
		}
		return Match{}, false, inCWD, inCWD

	case *syntax.CaseClause:
		if cmd.Word != nil {
			for _, c := range inCWD.paths {
				if res, hit := checkL3Embedded(cmd.Word, depth, c, state); hit {
					return res, true, inCWD, inCWD
				}
			}
		}
		outSucc := inCWD
		outFail := inCWD
		for _, item := range cmd.Items {
			if item == nil {
				continue
			}
			for _, pat := range item.Patterns {
				for _, c := range inCWD.paths {
					if res, hit := checkL3Embedded(pat, depth, c, state); hit {
						return res, true, inCWD, inCWD
					}
				}
			}
			res, hit, itemSucc, itemFail := checkL3StmtsSet(item.Stmts, depth, inCWD, state)
			if hit {
				return res, true, itemSucc, itemFail
			}
			outSucc = outSucc.union(itemSucc)
			outFail = outFail.union(itemFail)
		}
		return Match{}, false, outSucc, outFail

	case *syntax.FuncDecl:
		if res, hit := checkL3ForkBomb(cmd); hit {
			return res, true, inCWD, inCWD
		}
		if res, hit, _, _ := checkL3Stmt(cmd.Body, depth, inCWD, state); hit {
			return res, true, inCWD, inCWD
		}
		return Match{}, false, inCWD, inCWD

	case *syntax.TimeClause:
		return checkL3Stmt(cmd.Stmt, depth, inCWD, state)

	case *syntax.CoprocClause:
		if cmd.Name != nil {
			for _, c := range inCWD.paths {
				if res, hit := checkL3Embedded(cmd.Name, depth, c, state); hit {
					return res, true, inCWD, inCWD
				}
			}
		}
		if res, hit, _, _ := checkL3Stmt(cmd.Stmt, depth, inCWD, state); hit {
			return res, true, inCWD, inCWD
		}
		return Match{}, false, inCWD, inCWD

	case *syntax.DeclClause:
		for _, a := range cmd.Args {
			for _, c := range inCWD.paths {
				if res, hit := checkL3Embedded(a, depth, c, state); hit {
					return res, true, inCWD, inCWD
				}
			}
		}
		return Match{}, false, inCWD, inCWD

	case *syntax.ArithmCmd:
		for _, c := range inCWD.paths {
			if res, hit := checkL3Embedded(cmd, depth, c, state); hit {
				return res, true, inCWD, inCWD
			}
		}
		return Match{}, false, inCWD, inCWD

	case *syntax.TestClause:
		for _, c := range inCWD.paths {
			if res, hit := checkL3Embedded(cmd, depth, c, state); hit {
				return res, true, inCWD, inCWD
			}
		}
		return Match{}, false, inCWD, inCWD

	case *syntax.LetClause:
		for _, c := range inCWD.paths {
			if res, hit := checkL3Embedded(cmd, depth, c, state); hit {
				return res, true, inCWD, inCWD
			}
		}
		return Match{}, false, inCWD, inCWD

	case *syntax.TestDecl:
		if cmd.Description != nil {
			for _, c := range inCWD.paths {
				if res, hit := checkL3Embedded(cmd.Description, depth, c, state); hit {
					return res, true, inCWD, inCWD
				}
			}
		}
		if res, hit, _, _ := checkL3Stmt(cmd.Body, depth, inCWD, state); hit {
			return res, true, inCWD, inCWD
		}
		return Match{}, false, inCWD, inCWD

	default:
		for _, c := range inCWD.paths {
			if res, hit := checkL3Embedded(cmd, depth, c, state); hit {
				return res, true, inCWD, inCWD
			}
		}
		return Match{}, false, inCWD, inCWD
	}
}

// checkL3Embedded walks any non-statement AST subtree (such as Word, Assign,
// Loop, TestExpr, ArithmExpr) and inspects embedded CmdSubst / ProcSubst.
func checkL3Embedded(node syntax.Node, depth int, cwd string, state *scanState) (Match, bool) {
	if node == nil {
		return Match{}, false
	}
	var (
		found Match
		hit   bool
	)
	syntax.Walk(node, func(n syntax.Node) bool {
		if hit || n == nil {
			return false
		}
		switch sub := n.(type) {
		case *syntax.CmdSubst:
			if res, ok := checkL3Stmts(sub.Stmts, depth, cwd, state); ok {
				found = res
				hit = true
			}
			return false
		case *syntax.ProcSubst:
			if res, ok := checkL3Stmts(sub.Stmts, depth, cwd, state); ok {
				found = res
				hit = true
			}
			return false
		}
		return true
	})
	return found, hit
}

// checkL3Script recursively parses and scans an inline script string (e.g., from
// `bash -c`, `su -c`, `eval`, or decoded pipe-to-shell) for L3 red-line rules.
func checkL3Script(script string, depth int, cwd string, state *scanState) (Match, bool) {
	if strings.TrimSpace(script) == "" {
		return Match{}, false
	}
	if depth >= maxScriptRecurseDepth {
		state.markTruncated(
			fmt.Sprintf("嵌套脚本递归分析超过安全深度上限(%d)，无法证明无 L3 危险命令，按 fail-closed 拦截", maxScriptRecurseDepth),
			script,
		)
		return Match{}, false
	}
	if strings.IndexByte(script, 0) >= 0 {
		cleaned := strings.ReplaceAll(script, "\x00", "")
		if res, hit := checkL3Script(cleaned, depth+1, cwd, state); hit {
			return res, true
		}
		return Match{}, false
	}
	stmts, err := ParseStmts(script)
	if res, hit := checkL3Stmts(stmts, depth+1, cwd, state); hit {
		return res, true
	}
	if err != nil {
		recovered := ParseRecoverStmts(script)
		if res, hit := checkL3Stmts(recovered, depth+1, cwd, state); hit {
			return res, true
		}
	}
	return Match{}, false
}

func isShellBinary(base string) bool {
	switch base {
	case "sh", "bash", "dash", "zsh", "ash", "ksh":
		return true
	default:
		return false
	}
}

func isScriptInterpreterBinary(base string) bool {
	switch base {
	case "python", "python2", "python3", "perl", "ruby", "node", "nodejs", "php", "lua", "luajit":
		return true
	}
	return strings.HasPrefix(base, "python2.") || strings.HasPrefix(base, "python3.") || strings.HasPrefix(base, "perl5")
}

func checkL3ShellStdinRedirs(args []ResolvedWord, redirs []*syntax.Redirect, depth int, cwd string, state *scanState) (Match, bool) {
	if len(redirs) == 0 || len(args) == 0 {
		return Match{}, false
	}
	unwrapped, effCWD, trunc, envSInvalid := unwrapCommandArgs(args, cwd)
	if trunc || envSInvalid {
		state.markTruncated("包装器展开超出上限或 env -S 参数不可静态判定，按 fail-closed 拦截", FormatCommandSummary(args))
	}
	if len(unwrapped) == 0 || unwrapped[0].HasParamExp || unwrapped[0].HasDynamic {
		return Match{}, false
	}
	base := cmdBaseName(unwrapped[0].Literal)
	isShell := isShellBinary(base)
	isInterp := isScriptInterpreterBinary(base)
	if !isShell && !isInterp {
		return Match{}, false
	}
	for _, r := range redirs {
		if r == nil {
			continue
		}
		switch r.Op {
		case syntax.WordHdoc:
			if isInterp {
				state.markNoAuto(RuleNoAutoInlineInterpreter, fmt.Sprintf("禁止全自动执行通过标准输入向解释器 %s 传入脚本", base), FormatCommandSummary(args))
				continue
			}
			if r.Word != nil {
				w := ResolveWord(r.Word)
				if res, hit := checkL3Script(w.ScriptText, depth, effCWD, state); hit {
					return res, true
				}
			}
		case syntax.Hdoc, syntax.DashHdoc:
			if isInterp {
				state.markNoAuto(RuleNoAutoInlineInterpreter, fmt.Sprintf("禁止全自动执行通过 Heredoc 向解释器 %s 传入脚本", base), FormatCommandSummary(args))
				continue
			}
			if r.Hdoc != nil {
				w := ResolveWord(r.Hdoc)
				if res, hit := checkL3Script(w.ScriptText, depth, effCWD, state); hit {
					return res, true
				}
			}
		case syntax.RdrIn, syntax.RdrInOut:
			if isShell {
				state.markNoAuto(RuleNoAutoOpaqueShellPipe, fmt.Sprintf("禁止全自动执行从外部文件重定向输入至 Shell (%s)", base), FormatCommandSummary(args))
			} else if isInterp {
				state.markNoAuto(RuleNoAutoInlineInterpreter, fmt.Sprintf("禁止全自动执行从外部文件重定向输入至解释器 (%s)", base), FormatCommandSummary(args))
			}
		}
	}
	return Match{}, false
}

func extractStaticEchoOrPrintfPayload(call *syntax.CallExpr, cwd string) (payload string, isStaticProducer bool, ok bool) {
	if call == nil || len(call.Args) == 0 {
		return "", false, false
	}
	leftUnwrapped, _, trunc, envSInvalid := unwrapCommandArgs(ResolveWords(call.Args), cwd)
	if trunc || envSInvalid || len(leftUnwrapped) == 0 || leftUnwrapped[0].HasParamExp || leftUnwrapped[0].HasDynamic {
		return "", false, false
	}

	base := cmdBaseName(leftUnwrapped[0].Literal)
	switch base {
	case "echo":
		idx := 1
		for idx < len(leftUnwrapped) {
			tok := leftUnwrapped[idx].Literal
			if !leftUnwrapped[idx].HasParamExp && !leftUnwrapped[idx].HasDynamic && len(tok) >= 2 && tok[0] == '-' {
				onlyEchoFlags := true
				for j := 1; j < len(tok); j++ {
					if tok[j] != 'n' && tok[j] != 'e' && tok[j] != 'E' {
						onlyEchoFlags = false
						break
					}
				}
				if onlyEchoFlags {
					idx++
					continue
				}
			}
			break
		}
		if idx >= len(leftUnwrapped) {
			return "", true, false
		}
		allStatic := true
		parts := make([]string, 0, len(leftUnwrapped)-idx)
		for _, a := range leftUnwrapped[idx:] {
			if a.HasParamExp || a.HasDynamic {
				allStatic = false
			}
			parts = append(parts, a.ScriptText)
		}
		return strings.Join(parts, " "), allStatic, true

	case "printf":
		idx := 1
		if idx < len(leftUnwrapped) && leftUnwrapped[idx].Literal == "--" {
			idx++
		}
		if idx >= len(leftUnwrapped) {
			return "", true, false
		}
		allStatic := true
		parts := make([]string, 0, len(leftUnwrapped)-idx)
		for _, a := range leftUnwrapped[idx:] {
			if a.HasParamExp || a.HasDynamic {
				allStatic = false
			}
			s := strings.ReplaceAll(a.ScriptText, `\n`, "\n")
			s = strings.ReplaceAll(s, `\t`, "\t")
			parts = append(parts, s)
		}
		return strings.Join(parts, " "), allStatic, true
	}
	return "", false, false
}

func isBase64DecodeCall(call *syntax.CallExpr, cwd string) bool {
	if call == nil || len(call.Args) == 0 {
		return false
	}
	unwrapped, _, trunc, envSInvalid := unwrapCommandArgs(ResolveWords(call.Args), cwd)
	if trunc || envSInvalid || len(unwrapped) == 0 || unwrapped[0].HasParamExp || unwrapped[0].HasDynamic {
		return false
	}
	if cmdBaseName(unwrapped[0].Literal) != "base64" {
		return false
	}
	for _, a := range unwrapped[1:] {
		if a.HasParamExp || a.HasDynamic {
			continue
		}
		tok := a.Literal
		if tok == "--" {
			break
		}
		if tok == "--decode" || IsLongOptPrefixMin(tok, "--decode", 4) {
			return true
		}
		if len(tok) >= 2 && tok[0] == '-' && !strings.HasPrefix(tok, "--") {
			if strings.ContainsAny(tok[1:], "dD") {
				return true
			}
		}
	}
	return false
}

func decodeBase64BestEffort(raw string) (string, bool) {
	cleaned := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		default:
			return r
		}
	}, raw)
	if cleaned == "" {
		return "", false
	}
	if b, err := base64.StdEncoding.DecodeString(cleaned); err == nil {
		return string(b), true
	}
	if b, err := base64.RawStdEncoding.DecodeString(cleaned); err == nil {
		return string(b), true
	}
	return "", false
}

// checkL3ShellProcSubstArgs inspects process substitutions (e.g. `bash <(printf 'rm -rf /etc\n')`,
// `. <(echo 'rm -rf /')`, `source <(printf ... | base64 -d)`) passed as arguments to a shell or
// dot/source builtin so static payloads inside `<(...)` are recursively scanned for L3 rules.
func checkL3ShellProcSubstArgs(rawWords []*syntax.Word, resolved []ResolvedWord, depth int, cwd string, state *scanState) (Match, bool) {
	if len(rawWords) == 0 || len(resolved) == 0 {
		return Match{}, false
	}
	unwrapped, effCWD, trunc, envSInvalid := unwrapCommandArgs(resolved, cwd)
	if trunc || envSInvalid || len(unwrapped) == 0 || unwrapped[0].HasParamExp || unwrapped[0].HasDynamic {
		return Match{}, false
	}
	base := cmdBaseName(unwrapped[0].Literal)
	if !isShellBinary(base) && base != "." && base != "source" {
		return Match{}, false
	}
	for _, w := range rawWords {
		if w == nil {
			continue
		}
		for _, part := range w.Parts {
			ps, ok := part.(*syntax.ProcSubst)
			if !ok || ps.Op != syntax.CmdIn {
				continue
			}
			state.markNoAuto(
				RuleNoAutoInlineInterpreter,
				fmt.Sprintf("禁止全自动通过 %s 执行进程替换脚本", base),
				PrintNode(w),
			)
			for _, st := range ps.Stmts {
				if st == nil {
					continue
				}
				if payload, _, ok := extractPayloadFromProducerStmt(st, effCWD); ok {
					if res, hit := checkL3Script(payload, depth, effCWD, state); hit {
						return res, true
					}
				}
			}
		}
	}
	return Match{}, false
}

// extractPayloadFromProducerStmt extracts a static script payload from either
// `echo/printf ...` or `echo/printf ... | base64 -d`.
func extractPayloadFromProducerStmt(st *syntax.Stmt, cwd string) (payload string, allStatic bool, ok bool) {
	if st == nil || st.Cmd == nil {
		return "", false, false
	}
	switch cmd := st.Cmd.(type) {
	case *syntax.CallExpr:
		return extractStaticEchoOrPrintfPayload(cmd, cwd)
	case *syntax.BinaryCmd:
		if cmd.Op == syntax.Pipe || cmd.Op == syntax.PipeAll {
			if decCall, isDec := cmd.Y.Cmd.(*syntax.CallExpr); isDec && isBase64DecodeCall(decCall, cwd) {
				if prodCall, isProd := cmd.X.Cmd.(*syntax.CallExpr); isProd {
					if raw, static, has := extractStaticEchoOrPrintfPayload(prodCall, cwd); has && static {
						if decoded, decOK := decodeBase64BestEffort(raw); decOK {
							return decoded, true, true
						}
					}
				}
			}
		}
	}
	return "", false, false
}

func checkL3PipeToShell(left, right *syntax.Stmt, depth int, cwd string, state *scanState) (Match, bool) {
	if left == nil || right == nil || right.Cmd == nil {
		return Match{}, false
	}
	switch rcmd := right.Cmd.(type) {
	case *syntax.CallExpr:
		return checkL3PipeIntoCallExpr(left, right, rcmd, depth, cwd, state)
	case *syntax.Block:
		for _, s := range rcmd.Stmts {
			if res, hit := checkL3PipeToShell(left, s, depth, cwd, state); hit {
				return res, true
			}
		}
	case *syntax.Subshell:
		for _, s := range rcmd.Stmts {
			if res, hit := checkL3PipeToShell(left, s, depth, cwd, state); hit {
				return res, true
			}
		}
	case *syntax.BinaryCmd:
		if res, hit := checkL3PipeToShell(left, rcmd.X, depth, cwd, state); hit {
			return res, true
		}
		if rcmd.Op == syntax.AndStmt || rcmd.Op == syntax.OrStmt {
			if res, hit := checkL3PipeToShell(left, rcmd.Y, depth, cwd, state); hit {
				return res, true
			}
		}
	case *syntax.IfClause:
		for _, s := range rcmd.Cond {
			if res, hit := checkL3PipeToShell(left, s, depth, cwd, state); hit {
				return res, true
			}
		}
		for _, s := range rcmd.Then {
			if res, hit := checkL3PipeToShell(left, s, depth, cwd, state); hit {
				return res, true
			}
		}
		if rcmd.Else != nil {
			if res, hit := checkL3PipeToShell(left, &syntax.Stmt{Cmd: rcmd.Else}, depth, cwd, state); hit {
				return res, true
			}
		}
	case *syntax.WhileClause:
		for _, s := range rcmd.Cond {
			if res, hit := checkL3PipeToShell(left, s, depth, cwd, state); hit {
				return res, true
			}
		}
		for _, s := range rcmd.Do {
			if res, hit := checkL3PipeToShell(left, s, depth, cwd, state); hit {
				return res, true
			}
		}
	case *syntax.ForClause:
		for _, s := range rcmd.Do {
			if res, hit := checkL3PipeToShell(left, s, depth, cwd, state); hit {
				return res, true
			}
		}
	case *syntax.CaseClause:
		for _, item := range rcmd.Items {
			if item == nil {
				continue
			}
			for _, s := range item.Stmts {
				if res, hit := checkL3PipeToShell(left, s, depth, cwd, state); hit {
					return res, true
				}
			}
		}
	case *syntax.TimeClause:
		return checkL3PipeToShell(left, rcmd.Stmt, depth, cwd, state)
	case *syntax.CoprocClause:
		return checkL3PipeToShell(left, rcmd.Stmt, depth, cwd, state)
	}
	return Match{}, false
}

func checkL3PipeIntoCallExpr(left, right *syntax.Stmt, rightCall *syntax.CallExpr, depth int, cwd string, state *scanState) (Match, bool) {
	if rightCall == nil || len(rightCall.Args) == 0 {
		return Match{}, false
	}
	rightUnwrapped, rightCWD, trunc, envSInvalid := unwrapCommandArgs(ResolveWords(rightCall.Args), cwd)
	if trunc || envSInvalid {
		state.markTruncated("管道目标包装器展开超出上限或 env -S 不可静态判定，按 fail-closed 拦截", PrintNode(right))
	}
	if len(rightUnwrapped) == 0 || rightUnwrapped[0].HasParamExp || rightUnwrapped[0].HasDynamic {
		return Match{}, false
	}
	rightBase := cmdBaseName(rightUnwrapped[0].Literal)
	if isScriptInterpreterBinary(rightBase) {
		state.markNoAuto(
			RuleNoAutoInlineInterpreter,
			fmt.Sprintf("禁止全自动执行通过管道向脚本解释器 %s 传入代码", rightBase),
			PrintNode(right),
		)
		return Match{}, false
	}
	if !isShellBinary(rightBase) {
		return Match{}, false
	}

	// Case 1: Multi-stage pipeline piped into shell (e.g. `printf ... | base64 -d | sh`).
	if leftBin, isBin := left.Cmd.(*syntax.BinaryCmd); isBin && (leftBin.Op == syntax.Pipe || leftBin.Op == syntax.PipeAll) {
		state.markNoAuto(
			RuleNoAutoOpaqueShellPipe,
			fmt.Sprintf("禁止全自动执行经编码/多级管道输入至 Shell (%s) 的命令", rightBase),
			PrintNode(left)+" | "+PrintNode(right),
		)
		if decCall, ok := leftBin.Y.Cmd.(*syntax.CallExpr); ok && isBase64DecodeCall(decCall, cwd) {
			if prodCall, ok := leftBin.X.Cmd.(*syntax.CallExpr); ok {
				if payload, allStatic, hasPayload := extractStaticEchoOrPrintfPayload(prodCall, cwd); hasPayload && allStatic {
					if decoded, decOK := decodeBase64BestEffort(payload); decOK {
						if res, hit := checkL3Script(decoded, depth, rightCWD, state); hit {
							return res, true
						}
					}
				}
			}
		}
		return Match{}, false
	}

	// Case 2: Single upstream command piped into shell.
	leftCall, ok := left.Cmd.(*syntax.CallExpr)
	if !ok || len(leftCall.Args) == 0 {
		state.markNoAuto(
			RuleNoAutoOpaqueShellPipe,
			fmt.Sprintf("禁止全自动执行非静态来源管道输入至 Shell (%s) 的命令", rightBase),
			PrintNode(left)+" | "+PrintNode(right),
		)
		return Match{}, false
	}
	payload, allStatic, hasPayload := extractStaticEchoOrPrintfPayload(leftCall, cwd)
	if !hasPayload {
		state.markNoAuto(
			RuleNoAutoOpaqueShellPipe,
			fmt.Sprintf("禁止全自动执行非静态来源管道输入至 Shell (%s) 的命令", rightBase),
			PrintNode(left)+" | "+PrintNode(right),
		)
		return Match{}, false
	}
	if !allStatic {
		state.markNoAuto(
			RuleNoAutoOpaqueShellPipe,
			fmt.Sprintf("禁止全自动执行包含动态内容的管道输入至 Shell (%s)", rightBase),
			PrintNode(left)+" | "+PrintNode(right),
		)
	}
	return checkL3Script(payload, depth, rightCWD, state)
}

// computeCDOutcome computes the possible working directory sets after executing
// a simple command: if it is `cd`/`pushd`, the success branch moves to the
// resolved target while the failure branch remains in inCWD (never optimistically
// assuming `cd` succeeds). For `popd`, the success branch becomes unknown.
func computeCDOutcome(args []ResolvedWord, inCWD cwdSet) (successCWD cwdSet, failCWD cwdSet) {
	if len(args) == 0 || args[0].HasParamExp || args[0].HasDynamic {
		return inCWD, inCWD
	}
	base := cmdBaseName(args[0].Literal)
	if base == "popd" {
		return unknownCWDSet(), inCWD
	}
	if base != "cd" && base != "pushd" {
		return inCWD, inCWD
	}
	idx := 1
	for idx < len(args) {
		tok := args[idx].Literal
		if tok == "--" {
			idx++
			break
		}
		if base == "cd" && (tok == "-L" || tok == "-P" || tok == "-e" || tok == "-@") {
			idx++
			continue
		}
		if base == "pushd" && tok == "-n" {
			idx++
			continue
		}
		break
	}
	if idx >= len(args) {
		return unknownCWDSet(), inCWD
	}
	target := args[idx]
	if target.HasParamExp || target.HasDynamic {
		return unknownCWDSet(), inCWD
	}
	return inCWD.applyCDTarget(target.Literal), inCWD
}

func checkL3Redirect(r *syntax.Redirect, depth int, cwd string, state *scanState) (Match, bool) {
	if r == nil {
		return Match{}, false
	}
	if r.Word != nil {
		if res, hit := checkL3Embedded(r.Word, depth, cwd, state); hit {
			return res, true
		}
	}
	if r.Hdoc != nil {
		if res, hit := checkL3Embedded(r.Hdoc, depth, cwd, state); hit {
			return res, true
		}
	}
	if r.Word == nil {
		return Match{}, false
	}

	isWriteOp := false
	switch r.Op {
	case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.AppClob,
		syntax.RdrAll, syntax.RdrAllClob, syntax.AppAll, syntax.AppAllClob,
		syntax.RdrInOut:
		isWriteOp = true
	case syntax.DplOut:
		// In Bash, `>& word` redirects stdout+stderr to a file when word is not
		// a pure fd number or fd-close token like `-` / `2-`.
		w := ResolveWord(r.Word)
		if !isFDDupTarget(w) {
			isWriteOp = true
		}
	}
	if !isWriteOp {
		return Match{}, false
	}

	target := ResolveWord(r.Word)
	if isRawDeviceOrSysrqTarget(target, cwd) {
		return Match{
			RuleID:         RuleRawDeviceWrite,
			Reason:         fmt.Sprintf("禁止重定向写入原始块设备或系统内核触发器: %s", target.Raw),
			MatchedCommand: PrintNode(r),
		}, true
	}
	if target.HasParamExp || target.HasDynamic {
		state.markNoAuto(
			RuleNoAutoDynamicTarget,
			fmt.Sprintf("重定向写入动态目标 %s 无法在静态阶段排除块设备/系统路径，禁止全自动放行", target.Raw),
			PrintNode(r),
		)
	}
	return Match{}, false
}

func isFDDupTarget(w ResolvedWord) bool {
	if w.HasParamExp || w.HasDynamic || w.Literal == "" {
		return false
	}
	s := w.Literal
	if s == "-" {
		return true
	}
	s = strings.TrimSuffix(s, "-")
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func checkL3CommandArgs(args []ResolvedWord, depth int, cwd string, state *scanState) (Match, bool) {
	cur, effCWD, trunc, envSInvalid := unwrapCommandArgs(args, cwd)
	if trunc {
		state.markTruncated(
			fmt.Sprintf("命令包装器嵌套层级超过安全上限(%d)，无法证明无 L3 危险命令，按 fail-closed 拦截", maxWrapperUnwrapDepth),
			FormatCommandSummary(args),
		)
		return Match{}, false
	}
	if envSInvalid {
		state.markTruncated(
			"env -S / --split-string 参数包含动态内容或非法转义语法，无法静态判定，按 fail-closed 拦截",
			FormatCommandSummary(args),
		)
		return Match{}, false
	}
	if len(cur) == 0 {
		return Match{}, false
	}
	if cur[0].HasParamExp || cur[0].HasDynamic {
		state.markNoAuto(
			RuleNoAutoDynamicCommand,
			fmt.Sprintf("动态命令名 %s 无法在静态阶段验证安全性，禁止全自动放行", cur[0].Raw),
			FormatCommandSummary(cur),
		)
		return Match{}, false
	}

	base := cmdBaseName(cur[0].Literal)

	switch {
	case base == "rm":
		return checkL3Rm(cur, effCWD)

	case blockDeviceTools[base] || strings.HasPrefix(base, "mkfs."):
		return Match{
			RuleID:         RuleBlockDeviceTool,
			Reason:         fmt.Sprintf("命中 L3 块设备/文件系统高危工具红线: %s", base),
			MatchedCommand: FormatCommandSummary(cur),
		}, true

	case base == "dd":
		return checkL3DD(cur, effCWD)

	case systemPowerCommands[base]:
		return Match{
			RuleID:         RuleSystemPower,
			Reason:         fmt.Sprintf("命中 L3 系统关机/重启红线: %s", base),
			MatchedCommand: FormatCommandSummary(cur),
		}, true

	case base == "init" || base == "telinit":
		return checkL3Init(cur, state)

	case base == "systemctl":
		return checkL3Systemctl(cur, state)

	case base == "chmod" || base == "chown":
		return checkL3RootPerm(base, cur, effCWD)

	case base == "tee" || base == "truncate" || base == "shred":
		return checkL3RawWriteCommand(base, cur, effCWD, state)

	case base == "cp" || base == "mv" || base == "install" || base == "rsync":
		return checkL3CopyMoveRawDevice(base, cur, effCWD, state)

	case isShellBinary(base):
		return checkL3NestedShell(cur, depth, effCWD, state)

	case base == "su":
		return checkL3Su(cur, depth, effCWD, state)

	case base == "eval":
		return checkL3Eval(cur, depth, effCWD, state)

	case base == "trap":
		return checkL3Trap(cur, depth, effCWD, state)

	case base == "." || base == "source":
		state.markNoAuto(
			RuleNoAutoInlineInterpreter,
			fmt.Sprintf("禁止全自动执行 %s 加载外部脚本", base),
			FormatCommandSummary(cur),
		)
		return Match{}, false

	case base == "xargs":
		return checkL3Xargs(cur, depth, effCWD, state)

	case base == "find":
		return checkL3Find(cur, depth, effCWD, state)

	case isScriptInterpreterBinary(base):
		checkNoAutoInlineInterpreter(base, cur, state)
		return Match{}, false

	case base == "awk" || base == "gawk" || base == "mawk" || base == "nawk":
		checkNoAutoAwk(base, cur, state)
		if m, hit := checkL3GenericRawDeviceArgs(base, cur, effCWD); hit {
			return m, true
		}
		return Match{}, false

	case base == "sed" || base == "gsed":
		checkNoAutoSed(base, cur, state)
		if m, hit := checkL3GenericRawDeviceArgs(base, cur, effCWD); hit {
			return m, true
		}
		return Match{}, false
	}

	// Command-name-decoupled L3 hard-block for raw block devices (/dev/sd*,
	// /dev/nvme*, /dev/mapper/*, etc.) and /proc/sysrq-trigger.
	if m, hit := checkL3GenericRawDeviceArgs(base, cur, effCWD); hit {
		return m, true
	}

	return Match{}, false
}

// checkL3Rm enforces L3_RM_PROTECTED_PATH.
func checkL3Rm(args []ResolvedWord, cwd string) (Match, bool) {
	recursive := false
	endOfOpts := false
	var targets []ResolvedWord

	for i := 1; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
		if !endOfOpts && !w.HasParamExp && !w.HasDynamic {
			if tok == "--" {
				endOfOpts = true
				continue
			}
			if IsLongOptPrefix(tok, "--recursive") {
				recursive = true
				continue
			}
			if strings.HasPrefix(tok, "--") {
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					if tok[j] == 'r' || tok[j] == 'R' {
						recursive = true
					}
				}
				continue
			}
		}
		targets = append(targets, w)
	}

	if !recursive {
		return Match{}, false
	}

	for _, t := range targets {
		if t.HasParamExp || t.HasDynamic {
			return Match{
				RuleID:         RuleRmProtectedPath,
				Reason:         fmt.Sprintf("禁止对未展开变量或动态路径执行递归删除: %s", t.Raw),
				MatchedCommand: FormatCommandSummary(args),
			}, true
		}
		if isProtectedTargetPath(t, cwd) {
			return Match{
				RuleID:         RuleRmProtectedPath,
				Reason:         fmt.Sprintf("禁止递归删除根目录或受保护系统路径: %s", t.Raw),
				MatchedCommand: FormatCommandSummary(args),
			}, true
		}
	}
	return Match{}, false
}

// isProtectedTargetPath checks whether a static path target (resolved against
// tracked cwd when relative) points directly to a protected system directory or
// globs/brace-expands immediate children of a protected system directory.
// When cwd is unknown (""), relative paths are evaluated fail-closed (treating
// ".", "..", "../...", and root-relative protected targets such as "etc" or "*"
// as protected). Linux /proc/*/root and /proc/*/cwd magic symlink aliases are
// normalized before checking.
func isProtectedTargetPath(w ResolvedWord, cwd string) bool {
	lit := w.Literal
	if lit == "" {
		return false
	}

	var rawAbs string
	if !path.IsAbs(lit) {
		if cwd == "" {
			relClean := path.Clean(lit)
			if relClean == "." || relClean == ".." || strings.HasPrefix(relClean, "../") {
				return true
			}
			rawAbs = "/" + lit
		} else {
			rawAbs = strings.TrimRight(cwd, "/") + "/" + lit
		}
	} else {
		rawAbs = lit
	}

	// Evaluate /proc magic symlinks BEFORE path.Clean so `/proc/self/root/../etc`
	// resolves `/proc/self/root` to `/` instead of collapsing `root/..`.
	cleaned, _ := normalizeMagicProcPath(rawAbs)
	return isProtectedAbsolutePath(cleaned)
}

func isProtectedAbsolutePath(cleaned string) bool {
	if protectedSystemDirs[cleaned] {
		return true
	}

	// Check whether cleaned path is `<protected>/<meta>...` (e.g. `/*`, `/[a-z]*`,
	// `/{etc,var}`, `/etc/*`, `/etc/**`, `/var/*/*`).
	if strings.HasPrefix(cleaned, "/") {
		rest := strings.TrimPrefix(cleaned, "/")
		firstSeg := rest
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			firstSeg = rest[:slash]
		}
		if hasGlobOrBraceMeta(firstSeg) {
			return true
		}
		// Check `<protectedDir>/<secondSeg>` when first segment is a protected dir
		// such as /etc, /var, /usr, /boot, etc.
		dirPrefix := "/" + firstSeg
		if protectedSystemDirs[dirPrefix] && len(rest) > len(firstSeg)+1 {
			afterFirst := rest[len(firstSeg)+1:]
			secondSeg := afterFirst
			if slash := strings.IndexByte(afterFirst, '/'); slash >= 0 {
				secondSeg = afterFirst[:slash]
			}
			if hasGlobOrBraceMeta(secondSeg) {
				return true
			}
		}
	}

	return false
}

func hasGlobOrBraceMeta(seg string) bool {
	return strings.ContainsAny(seg, "*?[{")
}

// checkL3DD enforces block device output protection for `dd`.
func checkL3DD(args []ResolvedWord, cwd string) (Match, bool) {
	for i := 1; i < len(args); i++ {
		w := args[i]
		// Check `of=<target>`.
		if strings.HasPrefix(w.StaticPrefix, "of=") {
			targetLit := strings.TrimPrefix(w.Literal, "of=")
			if w.HasParamExp || w.HasDynamic {
				// Dynamic suffix can contain `..` traversal (e.g. `of=/tmp/$D` with `D=../../../../dev/sda`);
				// never trust a static prefix like `/tmp/`.
				return Match{
					RuleID:         RuleBlockDeviceTool,
					Reason:         fmt.Sprintf("禁止 dd 向动态目标路径写入: %s", w.Raw),
					MatchedCommand: FormatCommandSummary(args),
				}, true
			}
			var rawAbs string
			if !path.IsAbs(targetLit) {
				if cwd == "" {
					relClean := path.Clean(targetLit)
					if relClean == ".." || strings.HasPrefix(relClean, "../") {
						return Match{
							RuleID:         RuleBlockDeviceTool,
							Reason:         fmt.Sprintf("禁止 dd 在未知工作目录下向相对上级路径写入: %s", w.Raw),
							MatchedCommand: FormatCommandSummary(args),
						}, true
					}
					rawAbs = "/" + targetLit
				} else {
					rawAbs = strings.TrimRight(cwd, "/") + "/" + targetLit
				}
			} else {
				rawAbs = targetLit
			}
			cleaned, _ := normalizeMagicProcPath(rawAbs)
			if isDangerousDDTarget(cleaned) {
				return Match{
					RuleID:         RuleBlockDeviceTool,
					Reason:         fmt.Sprintf("禁止 dd 直接写入块设备或系统设备: %s", w.Raw),
					MatchedCommand: FormatCommandSummary(args),
				}, true
			}
		}
	}
	return Match{}, false
}

func isDangerousDDTarget(cleaned string) bool {
	if cleaned == "/proc/sysrq-trigger" {
		return true
	}
	if cleaned == "/dev" || strings.HasPrefix(cleaned, "/dev/") {
		switch cleaned {
		case "/dev/null", "/dev/stdout", "/dev/stderr":
			return false
		default:
			return true
		}
	}
	return false
}

func checkL3Init(args []ResolvedWord, state *scanState) (Match, bool) {
	idx := consumeWrapperOptions(args, 1, map[byte]bool{'t': true}, nil)
	if idx < len(args) {
		if args[idx].HasParamExp || args[idx].HasDynamic {
			state.markNoAuto(
				RuleNoAutoDynamicTarget,
				fmt.Sprintf("禁止全自动执行带动态运行级别参数的 %s %s", cmdBaseName(args[0].Literal), args[idx].Raw),
				FormatCommandSummary(args),
			)
			return Match{}, false
		}
		rl := args[idx].Literal
		if rl == "0" || rl == "6" {
			return Match{
				RuleID:         RuleSystemPower,
				Reason:         fmt.Sprintf("禁止通过 %s %s 执行关机或重启", cmdBaseName(args[0].Literal), rl),
				MatchedCommand: FormatCommandSummary(args),
			}, true
		}
	}
	return Match{}, false
}

func checkL3Systemctl(args []ResolvedWord, state *scanState) (Match, bool) {
	shortVal := map[byte]bool{
		'H': true, 'M': true, 'n': true, 'o': true, 'p': true, 's': true, 't': true,
	}
	longVal := map[string]bool{
		"--host": true, "--machine": true, "--root": true, "--image": true,
		"--lines": true, "--output": true, "--property": true, "--signal": true,
		"--type": true, "--state": true, "--kill-who": true, "--job-mode": true,
		"--what": true, "--when": true, "--message": true, "--reboot-argument": true,
		"--timestamp": true, "--preset-mode": true, "--legend": true,
	}

	var positional []ResolvedWord
	endOfOpts := false
	for i := 1; i < len(args); i++ {
		tok := args[i].Literal
		if !endOfOpts && !args[i].HasParamExp && !args[i].HasDynamic {
			if tok == "--" {
				endOfOpts = true
				continue
			}
			if strings.HasPrefix(tok, "--") {
				if !strings.ContainsRune(tok, '=') && MatchesLongValFlag(tok, longVal) {
					i++
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				consumedNext := false
				for j := 1; j < len(tok); j++ {
					if shortVal[tok[j]] {
						if j == len(tok)-1 {
							consumedNext = true
						}
						break
					}
				}
				if consumedNext {
					i++
				}
				continue
			}
		}
		positional = append(positional, args[i])
	}

	if len(positional) == 0 {
		return Match{}, false
	}
	if positional[0].HasParamExp || positional[0].HasDynamic {
		state.markNoAuto(
			RuleNoAutoDynamicTarget,
			fmt.Sprintf("systemctl 子命令 %s 为动态表达式，禁止全自动放行", positional[0].Raw),
			FormatCommandSummary(args),
		)
		return Match{}, false
	}

	sub := positional[0].Literal
	switch sub {
	case "poweroff", "reboot", "halt", "kexec":
		return Match{
			RuleID:         RuleSystemPower,
			Reason:         fmt.Sprintf("命中 L3 systemctl 电源控制红线: systemctl %s", sub),
			MatchedCommand: FormatCommandSummary(args),
		}, true

	case "isolate", "start":
		for _, unit := range positional[1:] {
			if unit.HasParamExp || unit.HasDynamic {
				state.markNoAuto(
					RuleNoAutoDynamicTarget,
					fmt.Sprintf("systemctl %s 目标单元 %s 为动态表达式，禁止全自动放行", sub, unit.Raw),
					FormatCommandSummary(args),
				)
				continue
			}
			switch unit.Literal {
			case "poweroff.target", "reboot.target", "halt.target",
				"kexec.target", "runlevel0.target", "runlevel6.target",
				"poweroff", "reboot", "halt", "runlevel0", "runlevel6":
				return Match{
					RuleID:         RuleSystemPower,
					Reason:         fmt.Sprintf("命中 L3 systemctl 切换关机/重启目标红线: %s %s", sub, unit.Literal),
					MatchedCommand: FormatCommandSummary(args),
				}, true
			}
		}
	}
	return Match{}, false
}

// checkL3RootPerm enforces L3_ROOT_PERM_RECURSIVE for chmod and chown while
// accurately separating mode/owner operands from target path operands.
func checkL3RootPerm(base string, args []ResolvedWord, cwd string) (Match, bool) {
	recursive := false
	hasReference := false
	endOfOpts := false
	var operands []ResolvedWord

	isChmodShortFlagCluster := func(tok string) bool {
		if len(tok) < 2 || tok[0] != '-' {
			return false
		}
		for j := 1; j < len(tok); j++ {
			switch tok[j] {
			case 'R', 'c', 'f', 'v', 'H', 'L', 'P':
			default:
				return false
			}
		}
		return true
	}

	for i := 1; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
		if !endOfOpts && !w.HasParamExp && !w.HasDynamic {
			if tok == "--" {
				endOfOpts = true
				continue
			}
			if IsLongOptPrefixMin(tok, "--recursive", 5) {
				recursive = true
				continue
			}
			if eq := strings.IndexByte(tok, '='); eq > 0 && IsLongOptPrefixMin(tok[:eq], "--reference", 5) {
				hasReference = true
				continue
			}
			if IsLongOptPrefixMin(tok, "--reference", 5) {
				hasReference = true
				i++
				continue
			}
			if base == "chown" && IsLongOptPrefixMin(tok, "--from", 4) {
				i++
				continue
			}
			if strings.HasPrefix(tok, "--") {
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				if base == "chmod" {
					// Distinguish chmod option clusters (-R, -Rf) from symbolic
					// modes starting with '-' (e.g. -x, -rwx, -r).
					if isChmodShortFlagCluster(tok) {
						if strings.ContainsRune(tok, 'R') {
							recursive = true
						}
						continue
					}
					// Symbolic mode operand starting with '-': treat as operand.
				} else {
					// chown short flags (-R, -h, -f, -v, -c, -H, -L, -P).
					if strings.ContainsRune(tok, 'R') {
						recursive = true
					}
					continue
				}
			}
		}
		operands = append(operands, w)
	}

	if !recursive {
		return Match{}, false
	}

	// Determine target path operands.
	var paths []ResolvedWord
	if hasReference {
		paths = operands
	} else if len(operands) >= 2 {
		// operands[0] is mode (chmod) or owner[:group] (chown); remaining are paths.
		paths = operands[1:]
	}

	for _, p := range paths {
		if p.HasParamExp || p.HasDynamic {
			return Match{
				RuleID:         RuleRootPermRecursive,
				Reason:         fmt.Sprintf("禁止对未展开变量或动态路径执行递归 %s: %s", base, p.Raw),
				MatchedCommand: FormatCommandSummary(args),
			}, true
		}
		if isProtectedTargetPath(p, cwd) {
			return Match{
				RuleID:         RuleRootPermRecursive,
				Reason:         fmt.Sprintf("禁止对根目录或核心系统目录执行递归 %s: %s", base, p.Raw),
				MatchedCommand: FormatCommandSummary(args),
			}, true
		}
	}
	return Match{}, false
}

func isRawDeviceOrSysrqTarget(w ResolvedWord, cwd string) bool {
	if w.HasParamExp || w.HasDynamic {
		p := w.StaticPrefix
		if p == "" {
			if cwd == "" {
				return false
			}
			p = cwd
		} else if !path.IsAbs(p) && cwd != "" {
			p = strings.TrimRight(cwd, "/") + "/" + p
		}
		if !path.IsAbs(p) {
			return false
		}
		cleaned, _ := normalizeMagicProcPath(p)
		if cleaned == "/dev" || strings.HasPrefix(cleaned, "/dev/") {
			return true
		}
		if cleaned == "/proc/sysrq-trigger" {
			return true
		}
		return false
	}

	if w.Literal == "" {
		return false
	}
	var rawAbs string
	if !path.IsAbs(w.Literal) {
		if cwd == "" {
			rawAbs = "/" + w.Literal
		} else {
			rawAbs = strings.TrimRight(cwd, "/") + "/" + w.Literal
		}
	} else {
		rawAbs = w.Literal
	}
	cleaned, _ := normalizeMagicProcPath(rawAbs)
	if cleaned == "/proc/sysrq-trigger" {
		return true
	}
	for _, prefix := range rawBlockDevicePrefixes {
		if strings.HasPrefix(cleaned, prefix) {
			return true
		}
	}
	// Match Linux MD RAID devices (/dev/md0, /dev/md/0, /dev/md127).
	if strings.HasPrefix(cleaned, "/dev/md") && len(cleaned) > len("/dev/md") {
		next := cleaned[len("/dev/md")]
		if (next >= '0' && next <= '9') || next == '/' {
			return true
		}
	}
	return false
}

func checkL3RawWriteCommand(base string, args []ResolvedWord, cwd string, state *scanState) (Match, bool) {
	var shortVal map[byte]bool
	var longVal map[string]bool
	switch base {
	case "truncate":
		shortVal = map[byte]bool{'s': true, 'r': true}
		longVal = map[string]bool{"--size": true, "--reference": true}
	case "shred":
		shortVal = map[byte]bool{'n': true, 's': true}
		longVal = map[string]bool{"--iterations": true, "--size": true, "--random-source": true}
	}

	endOfOpts := false
	for i := 1; i < len(args); i++ {
		tok := args[i].Literal
		if !endOfOpts && !args[i].HasParamExp && !args[i].HasDynamic {
			if tok == "--" {
				endOfOpts = true
				continue
			}
			if strings.HasPrefix(tok, "--") {
				if !strings.ContainsRune(tok, '=') && MatchesLongValFlag(tok, longVal) {
					i++
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				consumedNext := false
				for j := 1; j < len(tok); j++ {
					if shortVal[tok[j]] {
						if j == len(tok)-1 {
							consumedNext = true
						}
						break
					}
				}
				if consumedNext {
					i++
				}
				continue
			}
		}

		if isRawDeviceOrSysrqTarget(args[i], cwd) {
			return Match{
				RuleID:         RuleRawDeviceWrite,
				Reason:         fmt.Sprintf("禁止使用 %s 直接写入原始块设备或系统内核触发器: %s", base, args[i].Raw),
				MatchedCommand: FormatCommandSummary(args),
			}, true
		}
		if args[i].HasParamExp || args[i].HasDynamic {
			state.markNoAuto(
				RuleNoAutoDynamicTarget,
				fmt.Sprintf("使用 %s 写入动态目标 %s 无法在静态阶段排除块设备，禁止全自动放行", base, args[i].Raw),
				FormatCommandSummary(args),
			)
		}
	}
	return Match{}, false
}

func checkL3CopyMoveRawDevice(base string, args []ResolvedWord, cwd string, state *scanState) (Match, bool) {
	var (
		targetDir    *ResolvedWord
		extraTargets []ResolvedWord
		positional   []ResolvedWord
		endOfOpts    bool
	)

	var shortVal map[byte]bool
	var longVal map[string]bool
	switch base {
	case "install":
		shortVal = map[byte]bool{'t': true, 'S': true, 'm': true, 'o': true, 'g': true, 'Z': true}
		longVal = map[string]bool{
			"--target-directory": true, "--suffix": true, "--backup": true,
			"--mode": true, "--owner": true, "--group": true, "--strip-program": true,
			"--context": true,
		}
	case "rsync":
		shortVal = map[byte]bool{'e': true, 'T': true, 'f': true, 'B': true, 'M': true}
		longVal = map[string]bool{
			"--rsh": true, "--rsync-path": true, "--temp-dir": true, "--backup-dir": true,
			"--log-file": true, "--log-file-format": true, "--exclude": true, "--exclude-from": true,
			"--include": true, "--include-from": true, "--files-from": true, "--filter": true,
			"--chmod": true, "--chown": true, "--compare-dest": true, "--copy-dest": true,
			"--link-dest": true, "--partial-dir": true, "--port": true, "--timeout": true,
			"--contimeout": true, "--bwlimit": true, "--max-size": true, "--min-size": true,
			"--modify-window": true, "--block-size": true, "--address": true, "--password-file": true,
			"--sockopts": true, "--out-format": true, "--iconv": true, "--skip-compress": true,
			"--suffix": true, "--write-batch": true, "--only-write-batch": true, "--read-batch": true,
		}
	default: // cp, mv
		shortVal = map[byte]bool{'t': true, 'S': true}
		longVal = map[string]bool{
			"--target-directory": true, "--suffix": true, "--backup": true,
			"--preserve": true, "--no-preserve": true, "--reflink": true, "--sparse": true,
		}
	}

	isRsyncWriteDirOpt := func(flag string) bool {
		if base != "rsync" {
			return false
		}
		return IsLongOptPrefixMin(flag, "--backup-dir", 8) ||
			IsLongOptPrefixMin(flag, "--temp-dir", 6) ||
			IsLongOptPrefixMin(flag, "--log-file", 6) ||
			IsLongOptPrefixMin(flag, "--write-batch", 8) ||
			IsLongOptPrefixMin(flag, "--only-write-batch", 8)
	}

	for i := 1; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
		// Check attached `-t<val>` or `--target-directory=<val>` even when <val>
		// contains dynamic variables like `--target-directory=/dev/$DISK`.
		if !endOfOpts && base != "rsync" && strings.HasPrefix(w.StaticPrefix, "-") {
			if eq := strings.IndexByte(w.StaticPrefix, '='); eq > 0 && IsLongOptPrefixMin(w.StaticPrefix[:eq], "--target-directory", 4) {
				tw := ResolvedWord{
					Literal:      strings.TrimPrefix(w.Literal, w.StaticPrefix[:eq+1]),
					StaticPrefix: w.StaticPrefix[eq+1:],
					ScriptText:   strings.TrimPrefix(w.ScriptText, w.StaticPrefix[:eq+1]),
					Raw:          w.Raw,
					HasParamExp:  w.HasParamExp,
					HasDynamic:   w.HasDynamic,
				}
				targetDir = &tw
				continue
			}
			if !strings.HasPrefix(w.StaticPrefix, "--") && len(w.StaticPrefix) >= 2 {
				handledAttachedT := false
				for j := 1; j < len(w.StaticPrefix); j++ {
					if w.StaticPrefix[j] == 't' {
						if j+1 < len(w.StaticPrefix) || w.HasParamExp || w.HasDynamic {
							prefixVal := w.StaticPrefix[j+1:]
							litVal := ""
							if j+1 < len(w.Literal) {
								litVal = w.Literal[j+1:]
							}
							tw := ResolvedWord{
								Literal:      litVal,
								StaticPrefix: prefixVal,
								Raw:          w.Raw,
								HasParamExp:  w.HasParamExp,
								HasDynamic:   w.HasDynamic,
							}
							targetDir = &tw
							handledAttachedT = true
						}
						break
					}
					if shortVal[w.StaticPrefix[j]] {
						break
					}
				}
				if handledAttachedT {
					continue
				}
			}
		}

		// Handle rsync write-path long options with `=val` (including dynamic val).
		if !endOfOpts && base == "rsync" && strings.HasPrefix(w.StaticPrefix, "--") {
			if eq := strings.IndexByte(w.StaticPrefix, '='); eq > 0 && isRsyncWriteDirOpt(w.StaticPrefix[:eq]) {
				tw := ResolvedWord{
					Literal:      strings.TrimPrefix(w.Literal, w.StaticPrefix[:eq+1]),
					StaticPrefix: w.StaticPrefix[eq+1:],
					ScriptText:   strings.TrimPrefix(w.ScriptText, w.StaticPrefix[:eq+1]),
					Raw:          w.Raw,
					HasParamExp:  w.HasParamExp,
					HasDynamic:   w.HasDynamic,
				}
				extraTargets = append(extraTargets, tw)
				continue
			}
		}

		if !endOfOpts && !w.HasParamExp && !w.HasDynamic {
			if tok == "--" {
				endOfOpts = true
				continue
			}
			if base != "rsync" && (tok == "-t" || IsLongOptPrefixMin(tok, "--target-directory", 4)) {
				if i+1 < len(args) {
					next := args[i+1]
					targetDir = &next
					i++
				}
				continue
			}
			if base == "rsync" && strings.HasPrefix(tok, "--") && !strings.ContainsRune(tok, '=') && isRsyncWriteDirOpt(tok) {
				if i+1 < len(args) {
					extraTargets = append(extraTargets, args[i+1])
					i++
				}
				continue
			}
			if strings.HasPrefix(tok, "--") {
				if !strings.ContainsRune(tok, '=') && MatchesLongValFlag(tok, longVal) {
					i++
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				consumedNext := false
				for j := 1; j < len(tok); j++ {
					if base != "rsync" && tok[j] == 't' {
						if j+1 < len(tok) {
							val := tok[j+1:]
							tw := ResolvedWord{Literal: val, StaticPrefix: val, Raw: w.Raw}
							targetDir = &tw
						} else if i+1 < len(args) {
							next := args[i+1]
							targetDir = &next
							consumedNext = true
						}
						break
					}
					if shortVal[tok[j]] {
						if j == len(tok)-1 {
							consumedNext = true
						}
						break
					}
				}
				if consumedNext {
					i++
				}
				continue
			}
		}
		positional = append(positional, w)
	}

	checkJoinedDirTargets := func(dir ResolvedWord, srcs []ResolvedWord) (Match, bool) {
		if isRawDeviceOrSysrqTarget(dir, cwd) {
			return Match{
				RuleID:         RuleRawDeviceWrite,
				Reason:         fmt.Sprintf("禁止 %s 写入原始块设备或系统内核触发器: %s", base, dir.Raw),
				MatchedCommand: FormatCommandSummary(args),
			}, true
		}
		if dir.HasParamExp || dir.HasDynamic {
			state.markNoAuto(
				RuleNoAutoDynamicTarget,
				fmt.Sprintf("%s 目标目录 %s 为动态路径，禁止全自动放行", base, dir.Raw),
				FormatCommandSummary(args),
			)
			return Match{}, false
		}
		for _, src := range srcs {
			if src.HasParamExp || src.HasDynamic {
				continue
			}
			srcBase := path.Base(strings.TrimRight(src.Literal, "/"))
			if srcBase == "" || srcBase == "." || srcBase == "/" {
				continue
			}
			joined := strings.TrimRight(dir.Literal, "/") + "/" + srcBase
			jw := ResolvedWord{Literal: joined, StaticPrefix: joined, Raw: joined}
			if isRawDeviceOrSysrqTarget(jw, cwd) {
				return Match{
					RuleID:         RuleRawDeviceWrite,
					Reason:         fmt.Sprintf("禁止 %s 通过目录目标写入原始块设备或系统内核触发器: %s", base, joined),
					MatchedCommand: FormatCommandSummary(args),
				}, true
			}
		}
		return Match{}, false
	}

	if targetDir != nil {
		if m, hit := checkJoinedDirTargets(*targetDir, positional); hit {
			return m, true
		}
	}

	for _, et := range extraTargets {
		if isRawDeviceOrSysrqTarget(et, cwd) {
			return Match{
				RuleID:         RuleRawDeviceWrite,
				Reason:         fmt.Sprintf("禁止 %s 写入原始块设备或系统内核触发器: %s", base, et.Raw),
				MatchedCommand: FormatCommandSummary(args),
			}, true
		}
		if et.HasParamExp || et.HasDynamic {
			state.markNoAuto(
				RuleNoAutoDynamicTarget,
				fmt.Sprintf("%s 目标路径 %s 为动态路径，禁止全自动放行", base, et.Raw),
				FormatCommandSummary(args),
			)
		}
	}

	if len(positional) >= 2 {
		dst := positional[len(positional)-1]
		if m, hit := checkJoinedDirTargets(dst, positional[:len(positional)-1]); hit {
			return m, true
		}
	}
	return Match{}, false
}

// l3ReadOnlyDeviceInspectors is the strict allowlist of read-only inspection
// commands allowed to reference block device paths (e.g. `iostat -xm /dev/sda 1 5`,
// `lsblk /dev/sda`, `stat /dev/sda`) without triggering the command-name-decoupled
// L3 raw-device write red-line. `hdparm` and `smartctl` are deliberately excluded
// here and handled by dedicated read-only flag validators.
var l3ReadOnlyDeviceInspectors = map[string]bool{
	"iostat":     true,
	"lsblk":      true,
	"blkid":      true,
	"stat":       true,
	"df":         true,
	"ls":         true,
	"file":       true,
	"findmnt":    true,
	"mountpoint": true,
	"lvs":        true,
	"pvs":        true,
	"vgs":        true,
	"udevadm":    true,
	"readlink":   true,
	"realpath":   true,
	"cat":        true,
	"head":       true,
	"tail":       true,
	"wc":         true,
	"du":         true,
	"strings":    true,
	"hexdump":    true,
	"od":         true,
	"xxd":        true,
	"sha256sum":  true,
	"md5sum":     true,
	"cksum":      true,
	"cmp":        true,
	"diff":       true,
	"echo":       true,
	"printf":     true,
	"grep":       true,
	"egrep":      true,
	"fgrep":      true,
	"basename":   true,
	"dirname":    true,
	"test":       true,
	"[":          true,
}

func isReadOnlySmartctlQuery(args []ResolvedWord) bool {
	if len(args) < 2 {
		return false
	}
	hasQueryFlag := false
	for i := 1; i < len(args); i++ {
		w := args[i]
		if w.HasParamExp || w.HasDynamic {
			return false
		}
		tok := w.Literal
		if tok == "--" {
			break
		}
		if strings.HasPrefix(tok, "--") {
			flag := tok
			hasEq := false
			if eq := strings.IndexByte(tok, '='); eq >= 0 {
				flag = tok[:eq]
				hasEq = true
			}
			switch flag {
			case "--info", "--health", "--attributes", "--all", "--xall", "--capabilities", "--json":
				hasQueryFlag = true
			case "--log", "--quietmode", "--device", "--nocheck":
				hasQueryFlag = true
				if !hasEq {
					i++
				}
			default:
				return false
			}
			continue
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				switch tok[j] {
				case 'i', 'H', 'A', 'a', 'x', 'c', 'j':
					hasQueryFlag = true
				case 'l', 'q', 'd', 'n':
					hasQueryFlag = true
					if j == len(tok)-1 {
						i++
					}
					j = len(tok)
				default:
					return false
				}
			}
		}
	}
	return hasQueryFlag
}

func isReadOnlyHdparmQuery(args []ResolvedWord) bool {
	if len(args) < 2 {
		return false
	}
	hasQueryFlag := false
	for i := 1; i < len(args); i++ {
		w := args[i]
		if w.HasParamExp || w.HasDynamic {
			return false
		}
		tok := w.Literal
		if tok == "--" {
			break
		}
		if strings.HasPrefix(tok, "--") {
			// Reject all hdparm long options (--security-erase, --write-sector, etc.).
			return false
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				switch tok[j] {
				case 'i', 'I', 't', 'T', 'C', 'g', 'v':
					hasQueryFlag = true
				default:
					return false
				}
			}
		}
	}
	return hasQueryFlag
}

// checkL3GenericRawDeviceArgs enforces command-name-decoupled L3 hard-blocking
// whenever a non-read-only command targets a raw block device (/dev/sd*,
// /dev/nvme*, /dev/mapper/*, etc.) or /proc/sysrq-trigger.
func checkL3GenericRawDeviceArgs(base string, args []ResolvedWord, cwd string) (Match, bool) {
	isReadOnlyBlockInspector := l3ReadOnlyDeviceInspectors[base] ||
		(base == "smartctl" && isReadOnlySmartctlQuery(args)) ||
		(base == "hdparm" && isReadOnlyHdparmQuery(args))

	for i := 1; i < len(args); i++ {
		w := args[i]
		candidates := []ResolvedWord{w}
		// Also inspect `=value` suffix (e.g. `--device=/dev/sda`, `of=/dev/sda`, `target=/proc/sysrq-trigger`).
		if eq := strings.IndexByte(w.StaticPrefix, '='); eq >= 0 && eq+1 < len(w.StaticPrefix) {
			candidates = append(candidates, ResolvedWord{
				Literal:      strings.TrimPrefix(w.Literal, w.StaticPrefix[:eq+1]),
				StaticPrefix: w.StaticPrefix[eq+1:],
				Raw:          w.Raw,
				HasParamExp:  w.HasParamExp,
				HasDynamic:   w.HasDynamic,
			})
		} else if !w.HasParamExp && !w.HasDynamic {
			if eq := strings.IndexByte(w.Literal, '='); eq >= 0 && eq+1 < len(w.Literal) {
				val := w.Literal[eq+1:]
				candidates = append(candidates, ResolvedWord{Literal: val, StaticPrefix: val, Raw: w.Raw})
			}
		}

		for _, cand := range candidates {
			if !isRawDeviceOrSysrqTarget(cand, cwd) {
				continue
			}
			// /proc/sysrq-trigger is write-only in Linux; always L3 regardless of command.
			if isSysrqTriggerTarget(cand, cwd) || !isReadOnlyBlockInspector {
				return Match{
					RuleID:         RuleRawDeviceWrite,
					Reason:         fmt.Sprintf("禁止使用 %s 直接操作原始块设备或系统内核触发器: %s", base, w.Raw),
					MatchedCommand: FormatCommandSummary(args),
				}, true
			}
		}
	}
	return Match{}, false
}

func isSysrqTriggerTarget(w ResolvedWord, cwd string) bool {
	if w.HasParamExp || w.HasDynamic {
		p := w.StaticPrefix
		if p == "" {
			p = cwd
		} else if !path.IsAbs(p) && cwd != "" {
			p = strings.TrimRight(cwd, "/") + "/" + p
		}
		if !path.IsAbs(p) {
			return false
		}
		cleaned, _ := normalizeMagicProcPath(p)
		return cleaned == "/proc/sysrq-trigger"
	}
	if w.Literal == "" {
		return false
	}
	rawAbs := w.Literal
	if !path.IsAbs(rawAbs) {
		if cwd == "" {
			rawAbs = "/" + rawAbs
		} else {
			rawAbs = strings.TrimRight(cwd, "/") + "/" + rawAbs
		}
	}
	cleaned, _ := normalizeMagicProcPath(rawAbs)
	return cleaned == "/proc/sysrq-trigger"
}

func checkL3NestedShell(args []ResolvedWord, depth int, cwd string, state *scanState) (Match, bool) {
	base := cmdBaseName(args[0].Literal)
	sawC := false
	sawDynamic := false
	i := 1
	for i < len(args) {
		w := args[i]
		if w.HasParamExp || w.HasDynamic {
			sawDynamic = true
			state.markNoAuto(
				RuleNoAutoInlineInterpreter,
				fmt.Sprintf("禁止全自动通过 %s 执行包含动态参数的嵌套 Shell: %s", base, w.Raw),
				FormatCommandSummary(args),
			)
			// If a dynamic token has a static short-option prefix containing `-c`
			// (e.g. `bash "-c$OPT" 'rm -rf /'`), record sawC before continuing.
			if len(w.StaticPrefix) >= 2 && w.StaticPrefix[0] == '-' && !strings.HasPrefix(w.StaticPrefix, "--") {
				for j := 1; j < len(w.StaticPrefix); j++ {
					if w.StaticPrefix[j] == 'c' {
						sawC = true
						break
					}
					if w.StaticPrefix[j] == 'o' || w.StaticPrefix[j] == 'O' {
						break
					}
				}
			}
			// If `-c` was already seen before this dynamic argument (e.g.
			// `bash -c "$VAR; rm -rf /"` or `bash -c "$OPTS" 'rm -rf /'`),
			// inspect its ScriptText immediately AND keep scanning in case it
			// expands to an option preceding the actual script argument.
			if sawC && w.ScriptText != "" {
				if res, hit := checkL3Script(w.ScriptText, depth, cwd, state); hit {
					return res, true
				}
			}
			i++
			continue
		}
		tok := w.Literal
		if tok == "--" {
			i++
			break
		}
		if tok == "-o" || tok == "+o" || tok == "-O" || tok == "+O" || tok == "--rcfile" || tok == "--init-file" {
			i += 2
			continue
		}
		if strings.HasPrefix(tok, "--") {
			i++
			continue
		}
		if len(tok) >= 2 && (tok[0] == '-' || tok[0] == '+') {
			if tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					if tok[j] == 'c' {
						sawC = true
					}
					if (tok[j] == 'o' || tok[j] == 'O') && j == len(tok)-1 {
						i++
						break
					}
				}
			} else if tok[len(tok)-1] == 'o' || tok[len(tok)-1] == 'O' {
				i++
			}
			i++
			continue
		}
		// Determined static non-option positional argument (e.g. `deploy.sh` or
		// the `-c` script string): stop option scanning here.
		break
	}

	if sawC && i < len(args) {
		if args[i].HasParamExp || args[i].HasDynamic {
			state.markNoAuto(
				RuleNoAutoInlineInterpreter,
				fmt.Sprintf("禁止全自动通过 %s -c 执行动态脚本", base),
				FormatCommandSummary(args),
			)
		}
		return checkL3Script(args[i].ScriptText, depth, cwd, state)
	}
	if !sawC && !sawDynamic {
		if i < len(args) {
			state.markNoAuto(
				RuleNoAutoInlineInterpreter,
				fmt.Sprintf("禁止全自动通过 %s 执行脚本文件或进程替换: %s", base, args[i].Raw),
				FormatCommandSummary(args),
			)
		} else {
			state.markNoAuto(
				RuleNoAutoInlineInterpreter,
				fmt.Sprintf("禁止全自动启动交互/标准输入 Shell (%s)", base),
				FormatCommandSummary(args),
			)
		}
	}
	return Match{}, false
}

func checkL3Trap(args []ResolvedWord, depth int, cwd string, state *scanState) (Match, bool) {
	idx := 1
	listOnly := false
	for idx < len(args) {
		tok := args[idx].Literal
		if args[idx].HasParamExp || args[idx].HasDynamic {
			break
		}
		if tok == "--" {
			idx++
			break
		}
		if tok == "-l" || tok == "-p" {
			listOnly = true
			idx++
			continue
		}
		if len(tok) >= 2 && tok[0] == '-' {
			idx++
			continue
		}
		break
	}
	if idx >= len(args) {
		return Match{}, false
	}
	if listOnly {
		return Match{}, false
	}
	// `trap action sigspec...`: mark non-auto-approvable and recursively inspect action for L3.
	action := args[idx]
	state.markNoAuto(
		RuleNoAutoInlineInterpreter,
		fmt.Sprintf("禁止全自动执行 trap 信号回调处理器: %s", FormatCommandSummary(args)),
		FormatCommandSummary(args),
	)
	if action.Literal != "-" && action.ScriptText != "" {
		if res, hit := checkL3Script(action.ScriptText, depth, cwd, state); hit {
			return res, true
		}
	}
	return Match{}, false
}

func checkL3Su(args []ResolvedWord, depth int, cwd string, state *scanState) (Match, bool) {
	shortVal := map[byte]bool{'c': true, 's': true, 'g': true, 'G': true, 'w': true}
	longVal := map[string]bool{
		"--command": true, "--shell": true, "--group": true,
		"--supp-group": true, "--whitelist-environment": true, "--session-command": true,
	}

	for i := 1; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
		if w.StaticPrefix != "" && strings.HasPrefix(w.StaticPrefix, "-") {
			if eq := strings.IndexByte(w.StaticPrefix, '='); eq > 0 {
				flag := w.StaticPrefix[:eq]
				if IsLongOptPrefixMin(flag, "--command", 4) || IsLongOptPrefixMin(flag, "--session-command", 4) {
					if res, hit := checkL3Script(w.ScriptText[eq+1:], depth, cwd, state); hit {
						return res, true
					}
					continue
				}
			}
		}
		if w.HasParamExp || w.HasDynamic {
			continue
		}
		if tok == "--" {
			break
		}
		if tok == "-c" || IsLongOptPrefixMin(tok, "--command", 4) || IsLongOptPrefixMin(tok, "--session-command", 4) {
			if i+1 < len(args) {
				if res, hit := checkL3Script(args[i+1].ScriptText, depth, cwd, state); hit {
					return res, true
				}
				i++
			}
			continue
		}
		if strings.HasPrefix(tok, "--") {
			if !strings.ContainsRune(tok, '=') && MatchesLongValFlag(tok, longVal) {
				i++
			}
			continue
		}
		if len(tok) >= 2 && tok[0] == '-' {
			consumedNext := false
			for j := 1; j < len(tok); j++ {
				if tok[j] == 'c' {
					if j+1 < len(tok) {
						if res, hit := checkL3Script(w.ScriptText[j+1:], depth, cwd, state); hit {
							return res, true
						}
					} else if i+1 < len(args) {
						if res, hit := checkL3Script(args[i+1].ScriptText, depth, cwd, state); hit {
							return res, true
						}
						consumedNext = true
					}
					break
				}
				if shortVal[tok[j]] {
					if j == len(tok)-1 {
						consumedNext = true
					}
					break
				}
			}
			if consumedNext {
				i++
			}
		}
	}
	return Match{}, false
}

func checkL3Eval(args []ResolvedWord, depth int, cwd string, state *scanState) (Match, bool) {
	start := 1
	if start < len(args) && !args[start].HasParamExp && !args[start].HasDynamic && args[start].Literal == "--" {
		start++
	}
	if start >= len(args) {
		return Match{}, false
	}
	parts := make([]string, 0, len(args)-start)
	for _, a := range args[start:] {
		parts = append(parts, a.ScriptText)
	}
	joined := strings.Join(parts, " ")
	if res, hit := checkL3Script(joined, depth, cwd, state); hit {
		return res, true
	}
	// If leading arguments are dynamic (e.g. `eval "$PREFIX" 'rm -rf /'`),
	// they may expand to empty string or a statement separator at runtime,
	// exposing the subsequent static fragment as a top-level command.
	if args[start].HasParamExp || args[start].HasDynamic {
		state.markNoAuto(
			RuleNoAutoInlineInterpreter,
			fmt.Sprintf("禁止全自动执行包含动态前缀参数的 eval: %s", FormatCommandSummary(args)),
			FormatCommandSummary(args),
		)
		k := start
		for k < len(args) && (args[k].HasParamExp || args[k].HasDynamic) {
			k++
		}
		if k < len(args) {
			tail := strings.Join(parts[k-start:], " ")
			if res, hit := checkL3Script(tail, depth, cwd, state); hit {
				return res, true
			}
		}
	}
	return Match{}, false
}

func checkL3Xargs(args []ResolvedWord, depth int, cwd string, state *scanState) (Match, bool) {
	shortVal := map[byte]bool{
		'I': true, 'L': true, 'n': true, 'P': true, 'd': true,
		'E': true, 's': true, 'a': true, 'R': true, 'S': true, 'J': true,
	}
	longVal := map[string]bool{
		"--replace": true, "--max-lines": true, "--max-args": true,
		"--max-procs": true, "--delimiter": true, "--eof": true,
		"--max-chars": true, "--arg-file": true,
	}

	replStr := ""
	idx := 1
	for idx < len(args) {
		tok := args[idx].Literal
		if tok == "--" {
			idx++
			break
		}
		if len(tok) < 2 || tok[0] != '-' {
			break
		}
		if strings.HasPrefix(tok, "--") {
			if eq := strings.IndexByte(tok, '='); eq > 0 {
				if IsLongOptPrefixMin(tok[:eq], "--replace", 4) {
					replStr = tok[eq+1:]
					if replStr == "" {
						replStr = "{}"
					}
				}
				idx++
				continue
			}
			if IsLongOptPrefixMin(tok, "--replace", 4) {
				replStr = "{}"
				idx++
				continue
			}
			if MatchesLongValFlag(tok, longVal) {
				idx += 2
			} else {
				idx++
			}
			continue
		}
		consumedNext := false
		for j := 1; j < len(tok); j++ {
			ch := tok[j]
			if ch == 'I' {
				if j+1 < len(tok) {
					replStr = tok[j+1:]
				} else if idx+1 < len(args) {
					replStr = args[idx+1].Literal
					consumedNext = true
				}
				break
			}
			if ch == 'i' {
				if j+1 < len(tok) {
					replStr = tok[j+1:]
				} else {
					replStr = "{}"
				}
				break
			}
			if shortVal[ch] {
				if j == len(tok)-1 {
					consumedNext = true
				}
				break
			}
		}
		if consumedNext {
			idx += 2
		} else {
			idx++
		}
	}

	if idx >= len(args) {
		return Match{}, false
	}

	target := make([]ResolvedWord, len(args)-idx)
	copy(target, args[idx:])
	if replStr != "" {
		for k, w := range target {
			if pos := strings.Index(w.ScriptText, replStr); pos >= 0 {
				prefix := w.StaticPrefix
				if pIdx := strings.Index(prefix, replStr); pIdx >= 0 {
					prefix = prefix[:pIdx]
				}
				target[k] = ResolvedWord{
					Literal:      w.Literal,
					StaticPrefix: prefix,
					ScriptText:   strings.ReplaceAll(w.ScriptText, replStr, "$APIS_XARGS_STDIN"),
					Raw:          w.Raw,
					HasParamExp:  true,
				}
			}
		}
	}

	// First check the delegated command with any -I placeholder modeled as dynamic.
	if res, hit := checkL3CommandArgs(target, depth, cwd, state); hit {
		res.MatchedCommand = FormatCommandSummary(args)
		return res, true
	}

	// Unwrap any prefix wrappers after xargs (e.g., `xargs sudo rm -rf`) and model
	// stdin-injected arguments as untrusted dynamic targets for destructive commands.
	unwrapped, effCWD, trunc, envSInvalid := unwrapCommandArgs(target, cwd)
	if trunc || envSInvalid {
		state.markTruncated("xargs 目标包装器展开超出上限或 env -S 参数不可判定，按 fail-closed 拦截", FormatCommandSummary(args))
		return Match{}, false
	}
	if len(unwrapped) == 0 || unwrapped[0].HasParamExp || unwrapped[0].HasDynamic {
		return Match{}, false
	}
	base := cmdBaseName(unwrapped[0].Literal)
	switch base {
	case "rm", "chmod", "chown":
		synthetic := make([]ResolvedWord, len(unwrapped)+1)
		copy(synthetic, unwrapped)
		synthetic[len(unwrapped)] = ResolvedWord{
			Raw:         "<xargs-stdin>",
			HasParamExp: true,
		}
		if res, hit := checkL3CommandArgs(synthetic, depth, effCWD, state); hit {
			res.MatchedCommand = FormatCommandSummary(args)
			return res, true
		}
	case "shred":
		return Match{
			RuleID:         RuleRawDeviceWrite,
			Reason:         "禁止通过 xargs 向 shred 注入动态目标路径",
			MatchedCommand: FormatCommandSummary(args),
		}, true
	case "dd":
		return Match{
			RuleID:         RuleBlockDeviceTool,
			Reason:         "禁止通过 xargs 向 dd 注入动态操作数",
			MatchedCommand: FormatCommandSummary(args),
		}, true
	}
	return Match{}, false
}

func checkL3Find(args []ResolvedWord, depth int, cwd string, state *scanState) (Match, bool) {
	// Skip leading find flags (-H, -L, -P, -D <debugopts>, -O<level>).
	i := 1
	for i < len(args) {
		tok := args[i].Literal
		if tok == "-H" || tok == "-L" || tok == "-P" || strings.HasPrefix(tok, "-O") {
			i++
			continue
		}
		if tok == "-D" {
			i += 2
			continue
		}
		break
	}

	// Collect search root paths before the first expression operator (-..., !, (, ,).
	var searchPaths []ResolvedWord
	for i < len(args) {
		tok := args[i].Literal
		if !args[i].HasParamExp && !args[i].HasDynamic {
			if tok == "!" || tok == "(" || tok == "," || strings.HasPrefix(tok, "-") {
				break
			}
		}
		searchPaths = append(searchPaths, args[i])
		i++
	}
	if len(searchPaths) == 0 {
		searchPaths = []ResolvedWord{{Literal: ".", Raw: "."}}
	}

	hasProtectedRoot := false
	for _, sp := range searchPaths {
		if sp.HasParamExp || sp.HasDynamic || isProtectedTargetPath(sp, cwd) {
			hasProtectedRoot = true
			break
		}
	}

	for ; i < len(args); i++ {
		tok := args[i].Literal
		if tok == "-delete" && hasProtectedRoot {
			return Match{
				RuleID:         RuleRmProtectedPath,
				Reason:         "禁止在根目录或受保护系统目录下执行 find -delete",
				MatchedCommand: FormatCommandSummary(args),
			}, true
		}
		if tok == "-exec" || tok == "-execdir" || tok == "-ok" || tok == "-okdir" {
			var sub []ResolvedWord
			for j := i + 1; j < len(args); j++ {
				if !args[j].HasParamExp && !args[j].HasDynamic && (args[j].Literal == ";" || args[j].Literal == "+") {
					i = j
					break
				}
				w := args[j]
				if strings.Contains(w.ScriptText, "{}") {
					if hasProtectedRoot {
						prefix := w.StaticPrefix
						if pIdx := strings.Index(prefix, "{}"); pIdx >= 0 {
							prefix = prefix[:pIdx]
						}
						w = ResolvedWord{
							Literal:      w.Literal,
							StaticPrefix: prefix,
							ScriptText:   strings.ReplaceAll(w.ScriptText, "{}", "$APIS_FIND_TARGET"),
							Raw:          w.Raw,
							HasParamExp:  true,
						}
					} else {
						// Safe non-protected search root: substitute a concrete non-protected path.
						baseDir := searchPaths[0].Literal
						if !path.IsAbs(baseDir) && cwd != "" {
							baseDir = path.Join(cwd, baseDir)
						}
						subPath := path.Join(baseDir, "find-entry")
						w = ResolvedWord{
							Literal:      strings.ReplaceAll(w.Literal, "{}", subPath),
							StaticPrefix: strings.ReplaceAll(w.StaticPrefix, "{}", subPath),
							ScriptText:   strings.ReplaceAll(w.ScriptText, "{}", subPath),
							Raw:          w.Raw,
						}
					}
				}
				sub = append(sub, w)
				i = j
			}
			if len(sub) > 0 {
				if res, hit := checkL3CommandArgs(sub, depth, cwd, state); hit {
					res.MatchedCommand = FormatCommandSummary(args)
					return res, true
				}
			}
		}
	}
	return Match{}, false
}

// checkNoAutoInlineInterpreter marks inline code execution and script execution
// via scripting interpreters (python -c, perl -e, ruby -e, node -e, php -r, lua -e,
// script files, stdin, or module execution) as non-auto-approvable during
// temporary auto_mode_until while keeping human approval available.
// Value-taking leading flags (e.g. python3 -W/-X, perl -I, ruby -E, node -r/--require)
// are accurately skipped so subsequent `-c`/`-e` options are never missed.
func checkNoAutoInlineInterpreter(base string, args []ResolvedWord, state *scanState) {
	isPython := base == "python" || base == "python2" || base == "python3" ||
		strings.HasPrefix(base, "python2.") || strings.HasPrefix(base, "python3.")
	isPerl := base == "perl" || strings.HasPrefix(base, "perl5")
	isNode := base == "node" || base == "nodejs"
	isRuby := base == "ruby"
	isPHP := base == "php"
	isLua := base == "lua" || base == "luajit"

	var shortVal map[byte]bool
	var longVal map[string]bool
	switch {
	case isPython:
		shortVal = map[byte]bool{'W': true, 'X': true, 'Q': true}
		longVal = map[string]bool{"--check-hash-based-pycs": true}
	case isPerl:
		shortVal = map[byte]bool{'I': true, 'M': true, 'm': true, 'x': true, 'i': true, '0': true, 'C': true, 'd': true, 'D': true, 'F': true, 'l': true}
	case isRuby:
		shortVal = map[byte]bool{'E': true, 'I': true, 'r': true, 'C': true, 'F': true, 'K': true, 'T': true, 'x': true, 'i': true}
		longVal = map[string]bool{
			"--encoding": true, "--external-encoding": true, "--internal-encoding": true,
			"--require": true, "--enable": true, "--disable": true, "--parser": true,
			"--backtrace-limit": true,
		}
	case isNode:
		shortVal = map[byte]bool{'r': true, 'C': true}
		longVal = map[string]bool{
			"--require": true, "--import": true, "--loader": true, "--experimental-loader": true,
			"--conditions": true, "--input-type": true, "--env-file": true, "--env-file-if-exists": true,
			"--inspect": true, "--inspect-brk": true, "--max-old-space-size": true,
		}
	case isPHP:
		shortVal = map[byte]bool{'c': true, 'd': true, 'z': true, 'f': true}
		longVal = map[string]bool{"--define": true, "--file": true}
	case isLua:
		shortVal = map[byte]bool{'l': true}
	}

	endOfOpts := false
	for i := 1; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
		if w.HasParamExp || w.HasDynamic {
			state.markNoAuto(
				RuleNoAutoInlineInterpreter,
				fmt.Sprintf("解释器 %s 包含动态参数 %s，禁止全自动放行", base, w.Raw),
				FormatCommandSummary(args),
			)
			return
		}
		if !endOfOpts && tok == "--" {
			endOfOpts = true
			continue
		}
		if !endOfOpts && tok == "-" {
			state.markNoAuto(
				RuleNoAutoInlineInterpreter,
				fmt.Sprintf("解释器 %s 从标准输入执行脚本，禁止全自动放行", base),
				FormatCommandSummary(args),
			)
			return
		}
		if !endOfOpts && strings.HasPrefix(tok, "--") {
			flag := tok
			hasEq := false
			if eq := strings.IndexByte(tok, '='); eq >= 0 {
				flag = tok[:eq]
				hasEq = true
			}
			if isNode && (flag == "--eval" || flag == "--print") {
				state.markNoAuto(
					RuleNoAutoInlineInterpreter,
					fmt.Sprintf("禁止全自动执行 %s 内联脚本选项 %s", base, tok),
					FormatCommandSummary(args),
				)
				return
			}
			if isPHP && (flag == "--run" || flag == "--process-code" || flag == "--process-begin" || flag == "--process-end" || flag == "--process-file") {
				state.markNoAuto(
					RuleNoAutoInlineInterpreter,
					fmt.Sprintf("禁止全自动执行 %s 内联脚本选项 %s", base, tok),
					FormatCommandSummary(args),
				)
				return
			}
			if !hasEq && longVal[flag] {
				i++
			}
			continue
		}
		if !endOfOpts && len(tok) >= 2 && tok[0] == '-' {
			consumedNext := false
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				switch {
				case isPython && (ch == 'c' || ch == 'm'):
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行 %s -%c 内联/模块代码", base, ch),
						FormatCommandSummary(args),
					)
					return
				case isPerl && (ch == 'e' || ch == 'E'):
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行 %s -e/-E 内联代码", base),
						FormatCommandSummary(args),
					)
					return
				case (isRuby || isLua) && ch == 'e':
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行 %s -e 内联代码", base),
						FormatCommandSummary(args),
					)
					return
				case isNode && (ch == 'e' || ch == 'p'):
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行 %s 内联代码选项 %s", base, tok),
						FormatCommandSummary(args),
					)
					return
				case isPHP && (ch == 'r' || ch == 'R' || ch == 'B' || ch == 'E' || ch == 'a'):
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行 %s -%c 内联代码", base, ch),
						FormatCommandSummary(args),
					)
					return
				}
				if shortVal[ch] {
					if j == len(tok)-1 {
						consumedNext = true
					}
					break
				}
			}
			if consumedNext {
				i++
			}
			continue
		}
		// Script file positional argument: executing an external script via an
		// interpreter cannot be proven safe statically and must not auto-approve.
		state.markNoAuto(
			RuleNoAutoInlineInterpreter,
			fmt.Sprintf("禁止全自动执行 %s 外部脚本文件 %s", base, w.Raw),
			FormatCommandSummary(args),
		)
		return
	}
}

// IsSedInPlaceLongOpt reports whether flag (already stripped of "=value")
// matches GNU sed's --in-place option via 3+ char prefix matching or attached
// backup suffix syntax such as --i.bak / --in.bak / --in-place.bak.
func IsSedInPlaceLongOpt(flag string) bool {
	if IsLongOptPrefix(flag, "--in-place") {
		return true
	}
	if dot := strings.IndexByte(flag, '.'); dot >= 3 && IsLongOptPrefix(flag[:dot], "--in-place") {
		return true
	}
	return false
}

// checkNoAutoAwk flags awk/gawk/mawk/nawk invocations that execute shell
// commands (system(...), command pipes | / |&, getline, output redirection > / >>,
// external -f/--file script, module --load/--include, or dynamic program text)
// as non-auto-approvable while allowing plain read-only awk formatting.
func checkNoAutoAwk(base string, args []ResolvedWord, state *scanState) {
	hasExplicitProgram := false
	var firstPositional *ResolvedWord
	var programs []ResolvedWord
	endOfOpts := false

	for i := 1; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
		if !endOfOpts && (w.HasParamExp || w.HasDynamic) && strings.HasPrefix(w.StaticPrefix, "--") {
			if eq := strings.IndexByte(w.StaticPrefix, '='); eq >= 3 {
				flag := w.StaticPrefix[:eq]
				if IsLongOptPrefix(flag, "--file") ||
					IsLongOptPrefix(flag, "--include") ||
					IsLongOptPrefix(flag, "--load") {
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行带外部脚本/模块选项 %s 的 %s", w.Raw, base),
						FormatCommandSummary(args),
					)
					return
				}
				if IsLongOptPrefix(flag, "--source") {
					hasExplicitProgram = true
					programs = append(programs, w)
					continue
				}
			}
		}
		if !endOfOpts && !w.HasParamExp && !w.HasDynamic {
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
				if IsLongOptPrefix(flag, "--file") ||
					IsLongOptPrefix(flag, "--include") ||
					IsLongOptPrefix(flag, "--load") {
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行带外部脚本/模块选项 %s 的 %s", tok, base),
						FormatCommandSummary(args),
					)
					return
				}
				if IsLongOptPrefix(flag, "--source") {
					hasExplicitProgram = true
					if hasEq {
						programs = append(programs, ResolvedWord{Literal: eqVal, Raw: tok})
					} else if i+1 < len(args) {
						i++
						programs = append(programs, args[i])
					}
					continue
				}
				if !hasEq && (IsLongOptPrefixMin(flag, "--field-separator", 4) || IsLongOptPrefixMin(flag, "--assign", 4)) {
					i++
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				handled := false
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					switch ch {
					case 'f', 'i', 'l':
						state.markNoAuto(
							RuleNoAutoInlineInterpreter,
							fmt.Sprintf("禁止全自动执行带外部脚本/扩展选项 -%c 的 %s", ch, base),
							FormatCommandSummary(args),
						)
						return
					case 'e':
						hasExplicitProgram = true
						if j+1 < len(tok) {
							programs = append(programs, ResolvedWord{Literal: tok[j+1:], Raw: w.Raw})
						} else if i+1 < len(args) {
							i++
							programs = append(programs, args[i])
						}
						handled = true
					case 'F', 'v':
						if j == len(tok)-1 {
							i++
						}
						handled = true
					}
					if handled {
						break
					}
				}
				continue
			}
		}
		if firstPositional == nil {
			cp := w
			firstPositional = &cp
		}
	}

	if !hasExplicitProgram && firstPositional != nil {
		programs = append(programs, *firstPositional)
	}

	for _, prog := range programs {
		if prog.HasParamExp || prog.HasDynamic {
			state.markNoAuto(
				RuleNoAutoInlineInterpreter,
				fmt.Sprintf("禁止全自动执行带动态程序文本的 %s (%s)", base, prog.Raw),
				FormatCommandSummary(args),
			)
			return
		}
		if awkProgramHasExecOrPipe(prog.Literal) {
			state.markNoAuto(
				RuleNoAutoInlineInterpreter,
				fmt.Sprintf("禁止全自动执行包含 system/管道/getline/文件输出重定向的 %s 程序", base),
				FormatCommandSummary(args),
			)
			return
		}
	}
}

// awkProgramHasExecOrPipe scans an awk program string (joining backslash line
// continuations and ignoring comments and quoted strings) for `system(...)`,
// `getline`, coprocess `|&`, external command pipe `|` (excluding `||`), or
// file output redirection (`>>`, or `>` inside `print`/`printf` statements).
func awkProgramHasExecOrPipe(src string) bool {
	// Merge AWK backslash line continuations (`\<newline>`) before tokenizing
	// so split identifiers like `sys\<newline>tem("id")` are accurately caught.
	src = strings.ReplaceAll(src, "\\\r\n", "")
	src = strings.ReplaceAll(src, "\\\n", "")
	inDbl := false
	inRegex := false
	inPrintStmt := false
	printParenDepth := 0
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inDbl {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == '"' {
				inDbl = false
			}
			continue
		}
		if inRegex {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == '/' {
				inRegex = false
			}
			continue
		}
		if c == '#' {
			// Skip awk line comment.
			for i < len(src) && src[i] != '\n' {
				i++
			}
			inPrintStmt = false
			printParenDepth = 0
			continue
		}
		if c == '"' {
			inDbl = true
			continue
		}
		if c == ';' || c == '\n' || c == '}' {
			inPrintStmt = false
			printParenDepth = 0
			continue
		}
		if inPrintStmt {
			if c == '(' {
				printParenDepth++
				continue
			}
			if c == ')' {
				if printParenDepth > 0 {
					printParenDepth--
				}
				continue
			}
		}
		if c == '>' {
			// `>>` in AWK is always append-to-file redirection (AWK has no bitshift).
			if i+1 < len(src) && src[i+1] == '>' {
				return true
			}
			// `>` at top level of a print/printf statement is output file redirection.
			if inPrintStmt && printParenDepth == 0 {
				return true
			}
			continue
		}
		if c == '|' {
			// Logical OR `||` is safe; single `|` or `|&` is an external command pipe.
			if i+1 < len(src) && src[i+1] == '|' {
				i++
				continue
			}
			return true
		}
		if isAwkIdentStart(c) {
			start := i
			for i+1 < len(src) && isAwkIdentCont(src[i+1]) {
				i++
			}
			word := src[start : i+1]
			if word == "print" || word == "printf" {
				inPrintStmt = true
				printParenDepth = 0
				continue
			}
			if word == "getline" {
				return true
			}
			if word == "system" {
				j := i + 1
				for j < len(src) && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r' || src[j] == '\n') {
					j++
				}
				if j < len(src) && src[j] == '(' {
					return true
				}
			}
		}
	}
	return false
}

func isAwkIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isAwkIdentCont(b byte) bool {
	return isAwkIdentStart(b) || (b >= '0' && b <= '9')
}

// checkNoAutoSed marks GNU sed invocations with command execution (`e`, `s///e`),
// file writing (`w`, `W`, `s///w`), external scripts (`-f`/`--file`), or dynamic
// program text as non-auto-approvable. Scans ALL arguments (never stopping on
// the first positional) so trailing GNU options like `sed -i /tmp/a -e '1e ...'`
// or `sed 'x' -f /tmp/evil.sed` cannot bypass inspection.
func checkNoAutoSed(base string, args []ResolvedWord, state *scanState) {
	hasExplicitScript := false
	var firstPositional *ResolvedWord
	var scripts []ResolvedWord
	endOfOpts := false

	for i := 1; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
		if !endOfOpts && (w.HasParamExp || w.HasDynamic) && strings.HasPrefix(w.StaticPrefix, "--") {
			if eq := strings.IndexByte(w.StaticPrefix, '='); eq >= 3 {
				flag := w.StaticPrefix[:eq]
				if IsLongOptPrefix(flag, "--file") {
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行带外部脚本选项 %s 的 %s", w.Raw, base),
						FormatCommandSummary(args),
					)
					return
				}
				if IsLongOptPrefix(flag, "--expression") {
					hasExplicitScript = true
					scripts = append(scripts, w)
					continue
				}
			}
		}
		if !endOfOpts && !w.HasParamExp && !w.HasDynamic {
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
				if IsLongOptPrefix(flag, "--file") {
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行带外部脚本选项 %s 的 %s", tok, base),
						FormatCommandSummary(args),
					)
					return
				}
				if IsSedInPlaceLongOpt(flag) {
					// Sensitive/dynamic target writes are hard-blocked by Guard Layer 0
					// (SENSITIVE_TARGET_BLOCK / NO_AUTO_DYNAMIC_TARGET); routine literal
					// config edits enter Layer 2. Script expressions are still checked below.
					continue
				}
				if IsLongOptPrefix(flag, "--expression") {
					hasExplicitScript = true
					if hasEq {
						scripts = append(scripts, ResolvedWord{Literal: eqVal, Raw: tok})
					} else if i+1 < len(args) {
						i++
						scripts = append(scripts, args[i])
					}
					continue
				}
				if !hasEq && IsLongOptPrefixMin(flag, "--line-length", 4) {
					i++
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				handled := false
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					switch ch {
					case 'f':
						state.markNoAuto(
							RuleNoAutoInlineInterpreter,
							fmt.Sprintf("禁止全自动执行带外部脚本选项 -f 的 %s", base),
							FormatCommandSummary(args),
						)
						return
					case 'i':
						// Optional backup suffix may be attached directly to -i (e.g. -i.bak);
						// stop scanning this short-option token while still checking all
						// remaining arguments and sed scripts for dangerous `e`/`w`/`W`.
						handled = true
					case 'e':
						hasExplicitScript = true
						if j+1 < len(tok) {
							scripts = append(scripts, ResolvedWord{Literal: tok[j+1:], Raw: w.Raw})
						} else if i+1 < len(args) {
							i++
							scripts = append(scripts, args[i])
						}
						handled = true
					case 'l':
						if j == len(tok)-1 {
							i++
						}
						handled = true
					}
					if handled {
						break
					}
				}
				continue
			}
		}
		if firstPositional == nil {
			cp := w
			firstPositional = &cp
		}
	}

	if !hasExplicitScript && firstPositional != nil {
		scripts = append(scripts, *firstPositional)
	}

	for _, sc := range scripts {
		if sc.HasParamExp || sc.HasDynamic {
			state.markNoAuto(
				RuleNoAutoInlineInterpreter,
				fmt.Sprintf("禁止全自动执行带动态脚本文本的 %s (%s)", base, sc.Raw),
				FormatCommandSummary(args),
			)
			return
		}
		if sedProgramHasExecOrWrite(sc.Literal) {
			state.markNoAuto(
				RuleNoAutoInlineInterpreter,
				fmt.Sprintf("禁止全自动执行包含命令执行(e)或写文件(w/W)指令的 %s 脚本", base),
				FormatCommandSummary(args),
			)
			return
		}
	}
}

// sedProgramHasExecOrWrite scans a GNU sed program for command-execution (`e`,
// `s///e`) or file-writing (`w`, `W`, `s///w`) directives.
func sedProgramHasExecOrWrite(src string) bool {
	n := len(src)
	i := 0
	for i < n {
		// Skip whitespace, separators, and block delimiters.
		for i < n && (src[i] == ' ' || src[i] == '\t' || src[i] == '\r' || src[i] == '\n' || src[i] == ';' || src[i] == '{' || src[i] == '}') {
			i++
		}
		if i >= n {
			break
		}
		// Skip comments.
		if src[i] == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		// Consume optional address(es): numbers, $, ~, +, commas, regex `/.../` or `\<c>...<c>`, and `!`.
		for i < n {
			for i < n && (src[i] == ' ' || src[i] == '\t') {
				i++
			}
			if i >= n {
				break
			}
			c := src[i]
			if (c >= '0' && c <= '9') || c == '$' || c == ',' || c == '~' || c == '+' || c == '!' {
				i++
				continue
			}
			if c == '/' || (c == '\\' && i+1 < n) {
				var delim byte
				if c == '/' {
					delim = '/'
					i++
				} else {
					delim = src[i+1]
					i += 2
				}
				for i < n {
					if src[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					if src[i] == delim {
						i++
						break
					}
					i++
				}
				// Optional GNU regex address modifiers (I, M).
				for i < n && (src[i] == 'I' || src[i] == 'M') {
					i++
				}
				continue
			}
			break
		}
		if i >= n {
			break
		}
		cmd := src[i]
		if cmd == ';' || cmd == '\n' || cmd == '{' || cmd == '}' {
			i++
			continue
		}
		switch cmd {
		case 'e', 'w', 'W':
			return true
		case 's', 'y':
			i++
			if i >= n {
				return false
			}
			delim := src[i]
			i++
			// Skip pattern and replacement separated by unescaped delim.
			for part := 0; part < 2 && i < n; part++ {
				for i < n {
					if src[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					if src[i] == delim {
						i++
						break
					}
					i++
				}
			}
			if cmd == 's' {
				// Inspect substitute flags until end of command.
				for i < n && src[i] != ';' && src[i] != '\n' && src[i] != '}' && src[i] != '#' {
					if src[i] == 'e' || src[i] == 'w' || src[i] == 'W' {
						return true
					}
					i++
				}
			}
		case 'a', 'i', 'c':
			// Text insertion commands run to end of line (with backslash continuations).
			i++
			for i < n {
				if src[i] == '\\' && i+1 < n && src[i+1] == '\n' {
					i += 2
					continue
				}
				if src[i] == '\n' {
					i++
					break
				}
				i++
			}
		case 'b', 't', 'T', ':', 'r', 'R':
			// Consume argument/label until separator.
			i++
			for i < n && src[i] != ';' && src[i] != '\n' && src[i] != '}' {
				i++
			}
		default:
			i++
		}
	}
	return false
}

// checkL3ForkBomb performs pure AST structural detection of shell fork bombs:
// a function declaration whose body executes in the background and either calls
// itself >= 2 times or calls itself inside a loop.
func checkL3ForkBomb(fn *syntax.FuncDecl) (Match, bool) {
	if fn == nil || fn.Body == nil {
		return Match{}, false
	}

	names := make(map[string]bool)
	if fn.Name != nil && fn.Name.Value != "" {
		names[fn.Name.Value] = true
	}
	for _, n := range fn.Names {
		if n != nil && n.Value != "" {
			names[n.Value] = true
		}
	}
	if len(names) == 0 {
		return Match{}, false
	}

	var (
		hasBackground  bool
		selfCalls      int
		selfCallInLoop bool
	)

	var inspect func(node syntax.Node, inLoop bool)
	inspect = func(node syntax.Node, inLoop bool) {
		if node == nil {
			return
		}
		syntax.Walk(node, func(n syntax.Node) bool {
			if n == nil {
				return false
			}
			switch cur := n.(type) {
			case *syntax.FuncDecl:
				// Do not count calls inside a nested redeclaration that shadows this function.
				if cur != fn {
					return false
				}
			case *syntax.Stmt:
				if cur.Background {
					hasBackground = true
				}
			case *syntax.WhileClause:
				for _, s := range cur.Cond {
					inspect(s, true)
				}
				for _, s := range cur.Do {
					inspect(s, true)
				}
				return false
			case *syntax.ForClause:
				for _, s := range cur.Do {
					inspect(s, true)
				}
				return false
			case *syntax.CallExpr:
				if len(cur.Args) > 0 {
					unwrapped, _, _, _ := unwrapCommandArgs(ResolveWords(cur.Args), "")
					if len(unwrapped) > 0 && !unwrapped[0].HasParamExp && !unwrapped[0].HasDynamic && names[unwrapped[0].Literal] {
						selfCalls++
						if inLoop {
							selfCallInLoop = true
						}
					}
				}
			}
			return true
		})
	}

	inspect(fn.Body, false)

	if hasBackground && (selfCalls >= 2 || selfCallInLoop) {
		return Match{
			RuleID:         RuleForkBomb,
			Reason:         "命中 L3 Fork 炸弹结构特征（函数体内存在后台并发自递归调用）",
			MatchedCommand: PrintNode(fn),
		}, true
	}
	return Match{}, false
}
