package l3

import (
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
	"fdisk":      true,
	"sfdisk":     true,
	"cfdisk":     true,
	"gdisk":      true,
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
			Command:     "redirect/tee/truncate/shred/cp/mv",
			Description: "禁止直接重定向或写入原始块设备（/dev/sd*, /dev/nvme* 等）与 /proc/sysrq-trigger",
		},
		{
			ID:          string(RuleForkBomb),
			Command:     "fork-bomb",
			Description: "禁止定义并后台递归触发 Fork 炸弹函数",
		},
	}
}

// Inspect parses command into a Bash AST using mvdan.cc/sh/v3/syntax and
// evaluates all deterministic L3 catastrophic red-line rules.
//
// Evaluation order:
//  1. Reject NUL bytes, first scanning stripped/truncated payloads for L3 so
//     an attacker cannot downgrade an L3 command by appending \x00.
//  2. Parse statement-by-statement and scan all valid leading statements for L3.
//  3. If strict parsing failed, perform error-recovering L3-only scan so
//     malformed tails (e.g. `rm -rf / && (`) remain StatusBlockedL3 rather than
//     downgrading to StatusParseError; otherwise return StatusParseError.
//  4. Otherwise return StatusAllowed along with the parsed statements so the
//     server's L1 allowlist engine can reuse them without re-parsing.
func Inspect(command string) InspectResult {
	// Step 0: Reject NUL bytes, while first checking whether stripping/truncating
	// NUL bytes reveals an L3 catastrophic payload (prevents NUL downgrade).
	if nulIdx := strings.IndexByte(command, 0); nulIdx >= 0 {
		stripped := strings.ReplaceAll(command, "\x00", "")
		if m, hit := checkL3Script(stripped, 0, ""); hit {
			return InspectResult{
				Status: StatusBlockedL3,
				Match:  m,
			}
		}
		if nulIdx > 0 {
			if m, hit := checkL3Script(command[:nulIdx], 0, ""); hit {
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
	if m, hit := checkL3Stmts(stmts, 0, ""); hit {
		return InspectResult{
			Status: StatusBlockedL3,
			Match:  m,
		}
	}

	// Step 3: Syntax error fail-closed (with error-recovering L3-only secondary
	// scan so malformed tails like `rm -rf / && (` cannot downgrade L3).
	if parseErr != nil {
		recovered := ParseRecoverStmts(command)
		if m, hit := checkL3Stmts(recovered, 0, ""); hit {
			return InspectResult{
				Status: StatusBlockedL3,
				Match:  m,
			}
		}
		return InspectResult{
			Status:   StatusParseError,
			ParseErr: parseErr,
		}
	}

	return InspectResult{
		Status: StatusAllowed,
		Stmts:  stmts,
	}
}

// checkL3Stmts inspects a sequence of statements for L3 catastrophic rules,
// tracking scope-local `cd` working directories across sequential statements.
func checkL3Stmts(stmts []*syntax.Stmt, depth int, cwd string) (Match, bool) {
	curCWD := cwd
	for _, stmt := range stmts {
		if res, hit := checkL3Stmt(stmt, depth, &curCWD); hit {
			return res, true
		}
	}
	return Match{}, false
}

func checkL3Stmt(stmt *syntax.Stmt, depth int, cwd *string) (Match, bool) {
	if stmt == nil {
		return Match{}, false
	}

	// Inspect all redirections attached to this statement first.
	for _, r := range stmt.Redirs {
		if res, hit := checkL3Redirect(r, depth, *cwd); hit {
			return res, true
		}
	}

	if stmt.Cmd == nil {
		return Match{}, false
	}

	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		// First inspect embedded command/process substitutions inside assigns and args.
		for _, a := range cmd.Assigns {
			if res, hit := checkL3Embedded(a, depth, *cwd); hit {
				return res, true
			}
		}
		for _, w := range cmd.Args {
			if res, hit := checkL3Embedded(w, depth, *cwd); hit {
				return res, true
			}
		}

		if len(cmd.Args) == 0 {
			return Match{}, false
		}
		args := ResolveWords(cmd.Args)
		if res, hit := checkL3CommandArgs(args, depth, *cwd); hit {
			return res, true
		}
		// Inspect Bash brace-expanded argument forms (e.g. `rm -rf {/,/tmp}`,
		// `rm -rf /tmp/{../etc,foo}`, `rm {-rf,-v} /`, `{rm,x} -rf /`).
		if expandedArgs, ok := expandWordsBraces(cmd.Args); ok && len(expandedArgs) > 0 {
			if res, hit := checkL3CommandArgs(expandedArgs, depth, *cwd); hit {
				return res, true
			}
		}
		// Inspect heredoc/herestring stdin fed directly into a shell binary
		// (e.g. `bash <<< 'rm -rf /'` or `bash <<EOF\nrm -rf /\nEOF`).
		if res, hit := checkL3ShellStdinRedirs(args, stmt.Redirs, depth, *cwd); hit {
			return res, true
		}
		// Update tracked working directory if this statement is a simple `cd`/`pushd`.
		updateTrackedCWD(args, cwd)
		return Match{}, false

	case *syntax.BinaryCmd:
		if cmd.Op == syntax.AndStmt {
			if res, hit := checkL3Stmt(cmd.X, depth, cwd); hit {
				return res, true
			}
			return checkL3Stmt(cmd.Y, depth, cwd)
		}
		if cmd.Op == syntax.OrStmt {
			// In `cd / || exit 1; rm -rf *`, `cd /` runs in the current shell:
			// `cmd.Y` only executes if `cmd.X` fails (so Y sees origCWD), while
			// subsequent statements inherit `leftCWD` if `cmd.X` changed directory.
			origCWD := *cwd
			leftCWD := origCWD
			if res, hit := checkL3Stmt(cmd.X, depth, &leftCWD); hit {
				return res, true
			}
			rightCWD := origCWD
			if res, hit := checkL3Stmt(cmd.Y, depth, &rightCWD); hit {
				return res, true
			}
			if leftCWD != origCWD {
				*cwd = leftCWD
			}
			return Match{}, false
		}
		// Pipelines do not propagate cd to the right-hand side or parent shell.
		leftCWD := *cwd
		if res, hit := checkL3Stmt(cmd.X, depth, &leftCWD); hit {
			return res, true
		}
		rightCWD := *cwd
		if res, hit := checkL3Stmt(cmd.Y, depth, &rightCWD); hit {
			return res, true
		}
		if cmd.Op == syntax.Pipe || cmd.Op == syntax.PipeAll {
			if res, hit := checkL3PipeToShell(cmd.X, cmd.Y, depth, *cwd); hit {
				return res, true
			}
		}
		return Match{}, false

	case *syntax.Subshell:
		return checkL3Stmts(cmd.Stmts, depth, *cwd)

	case *syntax.Block:
		for _, s := range cmd.Stmts {
			if res, hit := checkL3Stmt(s, depth, cwd); hit {
				return res, true
			}
		}
		return Match{}, false

	case *syntax.IfClause:
		condCWD := *cwd
		for _, s := range cmd.Cond {
			if res, hit := checkL3Stmt(s, depth, &condCWD); hit {
				return res, true
			}
		}
		if res, hit := checkL3Stmts(cmd.Then, depth, condCWD); hit {
			return res, true
		}
		if cmd.Else != nil {
			elseStmt := &syntax.Stmt{Cmd: cmd.Else}
			elseCWD := *cwd
			return checkL3Stmt(elseStmt, depth, &elseCWD)
		}
		return Match{}, false

	case *syntax.WhileClause:
		if res, hit := checkL3Stmts(cmd.Cond, depth, *cwd); hit {
			return res, true
		}
		return checkL3Stmts(cmd.Do, depth, *cwd)

	case *syntax.ForClause:
		if cmd.Loop != nil {
			if res, hit := checkL3Embedded(cmd.Loop, depth, *cwd); hit {
				return res, true
			}
		}
		return checkL3Stmts(cmd.Do, depth, *cwd)

	case *syntax.CaseClause:
		if cmd.Word != nil {
			if res, hit := checkL3Embedded(cmd.Word, depth, *cwd); hit {
				return res, true
			}
		}
		for _, item := range cmd.Items {
			if item == nil {
				continue
			}
			for _, pat := range item.Patterns {
				if res, hit := checkL3Embedded(pat, depth, *cwd); hit {
					return res, true
				}
			}
			if res, hit := checkL3Stmts(item.Stmts, depth, *cwd); hit {
				return res, true
			}
		}
		return Match{}, false

	case *syntax.FuncDecl:
		if res, hit := checkL3ForkBomb(cmd); hit {
			return res, true
		}
		bodyCWD := *cwd
		return checkL3Stmt(cmd.Body, depth, &bodyCWD)

	case *syntax.TimeClause:
		return checkL3Stmt(cmd.Stmt, depth, cwd)

	case *syntax.CoprocClause:
		if cmd.Name != nil {
			if res, hit := checkL3Embedded(cmd.Name, depth, *cwd); hit {
				return res, true
			}
		}
		childCWD := *cwd
		return checkL3Stmt(cmd.Stmt, depth, &childCWD)

	case *syntax.DeclClause:
		for _, a := range cmd.Args {
			if res, hit := checkL3Embedded(a, depth, *cwd); hit {
				return res, true
			}
		}
		return Match{}, false

	case *syntax.ArithmCmd:
		return checkL3Embedded(cmd, depth, *cwd)

	case *syntax.TestClause:
		return checkL3Embedded(cmd, depth, *cwd)

	case *syntax.LetClause:
		return checkL3Embedded(cmd, depth, *cwd)

	case *syntax.TestDecl:
		if cmd.Description != nil {
			if res, hit := checkL3Embedded(cmd.Description, depth, *cwd); hit {
				return res, true
			}
		}
		childCWD := *cwd
		return checkL3Stmt(cmd.Body, depth, &childCWD)

	default:
		return checkL3Embedded(cmd, depth, *cwd)
	}
}

// checkL3Embedded walks any non-statement AST subtree (such as Word, Assign,
// Loop, TestExpr, ArithmExpr) and inspects embedded CmdSubst / ProcSubst.
func checkL3Embedded(node syntax.Node, depth int, cwd string) (Match, bool) {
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
			if res, ok := checkL3Stmts(sub.Stmts, depth, cwd); ok {
				found = res
				hit = true
			}
			return false
		case *syntax.ProcSubst:
			if res, ok := checkL3Stmts(sub.Stmts, depth, cwd); ok {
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
// `bash -c`, `su -c`, `eval`, or `env -S`) for L3 red-line rules.
func checkL3Script(script string, depth int, cwd string) (Match, bool) {
	if depth >= maxScriptRecurseDepth || strings.TrimSpace(script) == "" {
		return Match{}, false
	}
	if strings.IndexByte(script, 0) >= 0 {
		cleaned := strings.ReplaceAll(script, "\x00", "")
		if res, hit := checkL3Script(cleaned, depth+1, cwd); hit {
			return res, true
		}
		return Match{}, false
	}
	stmts, err := ParseStmts(script)
	if res, hit := checkL3Stmts(stmts, depth+1, cwd); hit {
		return res, true
	}
	if err != nil {
		recovered := ParseRecoverStmts(script)
		if res, hit := checkL3Stmts(recovered, depth+1, cwd); hit {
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

func checkL3ShellStdinRedirs(args []ResolvedWord, redirs []*syntax.Redirect, depth int, cwd string) (Match, bool) {
	if len(redirs) == 0 || len(args) == 0 {
		return Match{}, false
	}
	unwrapped, _, effCWD := unwrapCommandArgs(args, cwd)
	if len(unwrapped) == 0 || unwrapped[0].HasParamExp || unwrapped[0].HasDynamic {
		return Match{}, false
	}
	if !isShellBinary(cmdBaseName(unwrapped[0].Literal)) {
		return Match{}, false
	}
	for _, r := range redirs {
		if r == nil {
			continue
		}
		switch r.Op {
		case syntax.WordHdoc:
			if r.Word != nil {
				w := ResolveWord(r.Word)
				if res, hit := checkL3Script(w.ScriptText, depth, effCWD); hit {
					return res, true
				}
			}
		case syntax.Hdoc, syntax.DashHdoc:
			if r.Hdoc != nil {
				w := ResolveWord(r.Hdoc)
				if res, hit := checkL3Script(w.ScriptText, depth, effCWD); hit {
					return res, true
				}
			}
		}
	}
	return Match{}, false
}

func checkL3PipeToShell(left, right *syntax.Stmt, depth int, cwd string) (Match, bool) {
	if left == nil || right == nil {
		return Match{}, false
	}
	rightCall, ok := right.Cmd.(*syntax.CallExpr)
	if !ok || len(rightCall.Args) == 0 {
		return Match{}, false
	}
	rightUnwrapped, _, rightCWD := unwrapCommandArgs(ResolveWords(rightCall.Args), cwd)
	if len(rightUnwrapped) == 0 || rightUnwrapped[0].HasParamExp || rightUnwrapped[0].HasDynamic {
		return Match{}, false
	}
	if !isShellBinary(cmdBaseName(rightUnwrapped[0].Literal)) {
		return Match{}, false
	}

	leftCall, ok := left.Cmd.(*syntax.CallExpr)
	if !ok || len(leftCall.Args) == 0 {
		return Match{}, false
	}
	leftUnwrapped, _, _ := unwrapCommandArgs(ResolveWords(leftCall.Args), cwd)
	if len(leftUnwrapped) == 0 || leftUnwrapped[0].HasParamExp || leftUnwrapped[0].HasDynamic {
		return Match{}, false
	}

	base := cmdBaseName(leftUnwrapped[0].Literal)
	switch base {
	case "echo":
		idx := 1
		for idx < len(leftUnwrapped) {
			tok := leftUnwrapped[idx].Literal
			if len(tok) >= 2 && tok[0] == '-' {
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
			return Match{}, false
		}
		parts := make([]string, 0, len(leftUnwrapped)-idx)
		for _, a := range leftUnwrapped[idx:] {
			parts = append(parts, a.ScriptText)
		}
		return checkL3Script(strings.Join(parts, " "), depth, rightCWD)

	case "printf":
		idx := 1
		if idx < len(leftUnwrapped) && leftUnwrapped[idx].Literal == "--" {
			idx++
		}
		if idx >= len(leftUnwrapped) {
			return Match{}, false
		}
		parts := make([]string, 0, len(leftUnwrapped)-idx)
		for _, a := range leftUnwrapped[idx:] {
			s := strings.ReplaceAll(a.ScriptText, `\n`, "\n")
			s = strings.ReplaceAll(s, `\t`, "\t")
			parts = append(parts, s)
		}
		return checkL3Script(strings.Join(parts, " "), depth, rightCWD)
	}
	return Match{}, false
}

func updateTrackedCWD(args []ResolvedWord, cwd *string) {
	if len(args) == 0 || args[0].HasParamExp || args[0].HasDynamic {
		return
	}
	base := cmdBaseName(args[0].Literal)
	if base != "cd" && base != "pushd" {
		return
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
		*cwd = ""
		return
	}
	target := args[idx]
	if target.HasParamExp || target.HasDynamic {
		*cwd = ""
		return
	}
	*cwd = resolveCDTarget(*cwd, target.Literal)
}

func checkL3Redirect(r *syntax.Redirect, depth int, cwd string) (Match, bool) {
	if r == nil {
		return Match{}, false
	}
	if r.Word != nil {
		if res, hit := checkL3Embedded(r.Word, depth, cwd); hit {
			return res, true
		}
	}
	if r.Hdoc != nil {
		if res, hit := checkL3Embedded(r.Hdoc, depth, cwd); hit {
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

func checkL3CommandArgs(args []ResolvedWord, depth int, cwd string) (Match, bool) {
	cur, extraScripts, effCWD := unwrapCommandArgs(args, cwd)
	for _, script := range extraScripts {
		if res, hit := checkL3Script(script, depth, effCWD); hit {
			return res, true
		}
	}
	if len(cur) == 0 || cur[0].HasParamExp || cur[0].HasDynamic {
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
		return checkL3Init(cur)

	case base == "systemctl":
		return checkL3Systemctl(cur)

	case base == "chmod" || base == "chown":
		return checkL3RootPerm(base, cur, effCWD)

	case base == "tee" || base == "truncate" || base == "shred":
		return checkL3RawWriteCommand(base, cur, effCWD)

	case base == "cp" || base == "mv":
		return checkL3CopyMoveRawDevice(base, cur, effCWD)

	case isShellBinary(base):
		return checkL3NestedShell(cur, depth, effCWD)

	case base == "su":
		return checkL3Su(cur, depth, effCWD)

	case base == "eval":
		return checkL3Eval(cur, depth, effCWD)

	case base == "xargs":
		return checkL3Xargs(cur, depth, effCWD)

	case base == "find":
		return checkL3Find(cur, depth, effCWD)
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
func isProtectedTargetPath(w ResolvedWord, cwd string) bool {
	lit := w.Literal
	if lit == "" {
		return false
	}

	effective := lit
	if !path.IsAbs(effective) {
		if cwd == "" {
			return false
		}
		effective = path.Join(cwd, effective)
	}

	cleaned := path.Clean(effective)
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
			targetPrefix := strings.TrimPrefix(w.StaticPrefix, "of=")
			targetLit := strings.TrimPrefix(w.Literal, "of=")
			if w.HasParamExp || w.HasDynamic {
				if !isSafeNonDevAbsolutePrefix(targetPrefix) {
					return Match{
						RuleID:         RuleBlockDeviceTool,
						Reason:         fmt.Sprintf("禁止 dd 向未限定安全路径的动态目标写入: %s", w.Raw),
						MatchedCommand: FormatCommandSummary(args),
					}, true
				}
				continue
			}
			effective := targetLit
			if !path.IsAbs(effective) && cwd != "" {
				effective = path.Join(cwd, effective)
			}
			cleaned := path.Clean(effective)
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

// isSafeNonDevAbsolutePrefix returns true only if prefix is an explicit absolute
// path with a non-empty directory outside /dev and /proc and without `..`.
func isSafeNonDevAbsolutePrefix(prefix string) bool {
	if !strings.HasPrefix(prefix, "/") {
		return false
	}
	if strings.Contains(prefix, "..") {
		return false
	}
	// Require at least `/<dir>/` so `/` or `/d` cannot expand into `/dev/...`.
	rest := strings.TrimPrefix(prefix, "/")
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return false
	}
	topDir := rest[:slash]
	if topDir == "dev" || topDir == "proc" || topDir == "sys" {
		return false
	}
	return true
}

func checkL3Init(args []ResolvedWord) (Match, bool) {
	idx := consumeWrapperOptions(args, 1, map[byte]bool{'t': true}, nil)
	if idx < len(args) && !args[idx].HasParamExp && !args[idx].HasDynamic {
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

func checkL3Systemctl(args []ResolvedWord) (Match, bool) {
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

	if len(positional) == 0 || positional[0].HasParamExp || positional[0].HasDynamic {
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
			p = path.Join(cwd, p)
		}
		if !path.IsAbs(p) {
			return false
		}
		cleaned := path.Clean(p)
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
	effective := w.Literal
	if !path.IsAbs(effective) && cwd != "" {
		effective = path.Join(cwd, effective)
	}
	cleaned := path.Clean(effective)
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

func checkL3RawWriteCommand(base string, args []ResolvedWord, cwd string) (Match, bool) {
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
	}
	return Match{}, false
}

func checkL3CopyMoveRawDevice(base string, args []ResolvedWord, cwd string) (Match, bool) {
	var (
		targetDir  *ResolvedWord
		positional []ResolvedWord
		endOfOpts  bool
	)

	shortVal := map[byte]bool{'t': true, 'S': true}
	longVal := map[string]bool{
		"--target-directory": true, "--suffix": true, "--backup": true,
		"--preserve": true, "--no-preserve": true, "--reflink": true, "--sparse": true,
	}

	for i := 1; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
		// Check attached `-t<val>` or `--target-directory=<val>` even when <val>
		// contains dynamic variables like `--target-directory=/dev/$DISK`.
		if !endOfOpts && strings.HasPrefix(w.StaticPrefix, "-") {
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

		if !endOfOpts && !w.HasParamExp && !w.HasDynamic {
			if tok == "--" {
				endOfOpts = true
				continue
			}
			if tok == "-t" || IsLongOptPrefixMin(tok, "--target-directory", 4) {
				if i+1 < len(args) {
					next := args[i+1]
					targetDir = &next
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
					if tok[j] == 't' {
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

	if targetDir != nil && isRawDeviceOrSysrqTarget(*targetDir, cwd) {
		return Match{
			RuleID:         RuleRawDeviceWrite,
			Reason:         fmt.Sprintf("禁止 %s 写入原始块设备目标: %s", base, targetDir.Raw),
			MatchedCommand: FormatCommandSummary(args),
		}, true
	}

	if len(positional) >= 2 {
		dst := positional[len(positional)-1]
		if isRawDeviceOrSysrqTarget(dst, cwd) {
			return Match{
				RuleID:         RuleRawDeviceWrite,
				Reason:         fmt.Sprintf("禁止 %s 覆写原始块设备或系统内核触发器: %s", base, dst.Raw),
				MatchedCommand: FormatCommandSummary(args),
			}, true
		}
	}
	return Match{}, false
}

func checkL3NestedShell(args []ResolvedWord, depth int, cwd string) (Match, bool) {
	sawC := false
	i := 1
	for i < len(args) {
		tok := args[i].Literal
		if args[i].HasParamExp || args[i].HasDynamic {
			break
		}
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
		break
	}

	if sawC && i < len(args) {
		return checkL3Script(args[i].ScriptText, depth, cwd)
	}
	return Match{}, false
}

func checkL3Su(args []ResolvedWord, depth int, cwd string) (Match, bool) {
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
					if res, hit := checkL3Script(w.ScriptText[eq+1:], depth, cwd); hit {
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
				if res, hit := checkL3Script(args[i+1].ScriptText, depth, cwd); hit {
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
						if res, hit := checkL3Script(w.ScriptText[j+1:], depth, cwd); hit {
							return res, true
						}
					} else if i+1 < len(args) {
						if res, hit := checkL3Script(args[i+1].ScriptText, depth, cwd); hit {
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

func checkL3Eval(args []ResolvedWord, depth int, cwd string) (Match, bool) {
	start := 1
	if start < len(args) && args[start].Literal == "--" {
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
	return checkL3Script(joined, depth, cwd)
}

func checkL3Xargs(args []ResolvedWord, depth int, cwd string) (Match, bool) {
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
	if res, hit := checkL3CommandArgs(target, depth, cwd); hit {
		res.MatchedCommand = FormatCommandSummary(args)
		return res, true
	}

	// Unwrap any prefix wrappers after xargs (e.g., `xargs sudo rm -rf`) and model
	// stdin-injected arguments as untrusted dynamic targets for destructive commands.
	unwrapped, _, effCWD := unwrapCommandArgs(target, cwd)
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
		if res, hit := checkL3CommandArgs(synthetic, depth, effCWD); hit {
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

func checkL3Find(args []ResolvedWord, depth int, cwd string) (Match, bool) {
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
				if res, hit := checkL3CommandArgs(sub, depth, cwd); hit {
					res.MatchedCommand = FormatCommandSummary(args)
					return res, true
				}
			}
		}
	}
	return Match{}, false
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
					unwrapped, _, _ := unwrapCommandArgs(ResolveWords(cur.Args), "")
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
