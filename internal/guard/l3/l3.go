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
	cleaned := path.Clean(trimmed)
	norm, unknownBase := normalizeMagicProcPath(cleaned)
	if unknownBase {
		return ""
	}
	return norm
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
// tracking scope-local `cd` working directories across sequential statements.
func checkL3Stmts(stmts []*syntax.Stmt, depth int, cwd string, state *scanState) (Match, bool) {
	curCWD := cwd
	return checkL3StmtsMut(stmts, depth, &curCWD, state)
}

func checkL3StmtsMut(stmts []*syntax.Stmt, depth int, cwd *string, state *scanState) (Match, bool) {
	for _, stmt := range stmts {
		if res, hit := checkL3Stmt(stmt, depth, cwd, state); hit {
			return res, true
		}
	}
	return Match{}, false
}

func checkL3Stmt(stmt *syntax.Stmt, depth int, cwd *string, state *scanState) (Match, bool) {
	if stmt == nil {
		return Match{}, false
	}

	// Inspect all redirections attached to this statement first.
	for _, r := range stmt.Redirs {
		if res, hit := checkL3Redirect(r, depth, *cwd, state); hit {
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
			if res, hit := checkL3Embedded(a, depth, *cwd, state); hit {
				return res, true
			}
		}
		for _, w := range cmd.Args {
			if res, hit := checkL3Embedded(w, depth, *cwd, state); hit {
				return res, true
			}
		}

		if len(cmd.Args) == 0 {
			return Match{}, false
		}
		args := ResolveWords(cmd.Args)
		if res, hit := checkL3CommandArgs(args, depth, *cwd, state); hit {
			return res, true
		}
		// Inspect Bash brace-expanded argument forms (e.g. `rm -rf {/,/tmp}`,
		// `rm -rf /tmp/{../etc,foo}`, `rm {-rf,-v} /`, `{rm,x} -rf /`).
		if expandedArgs, ok, trunc := expandWordsBraces(cmd.Args); ok {
			if len(expandedArgs) > 0 {
				if res, hit := checkL3CommandArgs(expandedArgs, depth, *cwd, state); hit {
					return res, true
				}
			}
			if trunc {
				state.markTruncated(
					fmt.Sprintf("花括号展开超过静态分析安全上限(%d)，无法证明无 L3 危险路径，按 fail-closed 拦截", maxBraceExpansions),
					PrintNode(cmd),
				)
			}
		}
		// Inspect heredoc/herestring/file stdin fed directly into a shell binary
		// (e.g. `bash <<< 'rm -rf /'` or `bash <<EOF\nrm -rf /\nEOF`).
		if res, hit := checkL3ShellStdinRedirs(args, stmt.Redirs, depth, *cwd, state); hit {
			return res, true
		}
		// Update tracked working directory if this statement is a simple `cd`/`pushd`.
		updateTrackedCWD(args, cwd)
		return Match{}, false

	case *syntax.BinaryCmd:
		if cmd.Op == syntax.AndStmt {
			xCWD := *cwd
			if res, hit := checkL3Stmt(cmd.X, depth, &xCWD, state); hit {
				return res, true
			}
			yCWD := xCWD
			if res, hit := checkL3Stmt(cmd.Y, depth, &yCWD, state); hit {
				return res, true
			}
			if xCWD == yCWD {
				*cwd = yCWD
			} else {
				*cwd = ""
			}
			return Match{}, false
		}
		if cmd.Op == syntax.OrStmt {
			// In `X || Y`, either X succeeds (leaving leftCWD) or X fails and Y runs
			// (leaving rightCWD). If branches disagree on resulting cwd, join to unknown "".
			origCWD := *cwd
			leftCWD := origCWD
			if res, hit := checkL3Stmt(cmd.X, depth, &leftCWD, state); hit {
				return res, true
			}
			rightCWD := origCWD
			if leftCWD != origCWD {
				rightCWD = ""
			}
			if res, hit := checkL3Stmt(cmd.Y, depth, &rightCWD, state); hit {
				return res, true
			}
			if leftCWD == rightCWD {
				*cwd = leftCWD
			} else {
				*cwd = ""
			}
			return Match{}, false
		}
		// Pipelines do not propagate cd to the right-hand side or parent shell.
		leftCWD := *cwd
		if res, hit := checkL3Stmt(cmd.X, depth, &leftCWD, state); hit {
			return res, true
		}
		rightCWD := *cwd
		if res, hit := checkL3Stmt(cmd.Y, depth, &rightCWD, state); hit {
			return res, true
		}
		if cmd.Op == syntax.Pipe || cmd.Op == syntax.PipeAll {
			if res, hit := checkL3PipeToShell(cmd.X, cmd.Y, depth, *cwd, state); hit {
				return res, true
			}
		}
		return Match{}, false

	case *syntax.Subshell:
		return checkL3Stmts(cmd.Stmts, depth, *cwd, state)

	case *syntax.Block:
		return checkL3StmtsMut(cmd.Stmts, depth, cwd, state)

	case *syntax.IfClause:
		condCWD := *cwd
		if res, hit := checkL3StmtsMut(cmd.Cond, depth, &condCWD, state); hit {
			return res, true
		}
		thenCWD := condCWD
		if res, hit := checkL3StmtsMut(cmd.Then, depth, &thenCWD, state); hit {
			return res, true
		}
		if cmd.Else != nil {
			elseStmt := &syntax.Stmt{Cmd: cmd.Else}
			elseCWD := condCWD
			if res, hit := checkL3Stmt(elseStmt, depth, &elseCWD, state); hit {
				return res, true
			}
			if thenCWD == elseCWD {
				*cwd = thenCWD
			} else {
				*cwd = ""
			}
		} else {
			if thenCWD == condCWD {
				*cwd = condCWD
			} else {
				*cwd = ""
			}
		}
		return Match{}, false

	case *syntax.WhileClause:
		origCWD := *cwd
		condCWD := origCWD
		if res, hit := checkL3StmtsMut(cmd.Cond, depth, &condCWD, state); hit {
			return res, true
		}
		doCWD := condCWD
		if res, hit := checkL3StmtsMut(cmd.Do, depth, &doCWD, state); hit {
			return res, true
		}
		if condCWD != origCWD || doCWD != origCWD {
			// Loop body/condition can alter cwd across iterations; re-inspect with
			// unknown cwd and mark post-loop cwd unknown.
			if res, hit := checkL3Stmts(cmd.Cond, depth, "", state); hit {
				return res, true
			}
			if res, hit := checkL3Stmts(cmd.Do, depth, "", state); hit {
				return res, true
			}
			*cwd = ""
		}
		return Match{}, false

	case *syntax.ForClause:
		if cmd.Loop != nil {
			if res, hit := checkL3Embedded(cmd.Loop, depth, *cwd, state); hit {
				return res, true
			}
		}
		origCWD := *cwd
		doCWD := origCWD
		if res, hit := checkL3StmtsMut(cmd.Do, depth, &doCWD, state); hit {
			return res, true
		}
		if doCWD != origCWD {
			if res, hit := checkL3Stmts(cmd.Do, depth, "", state); hit {
				return res, true
			}
			*cwd = ""
		}
		return Match{}, false

	case *syntax.CaseClause:
		if cmd.Word != nil {
			if res, hit := checkL3Embedded(cmd.Word, depth, *cwd, state); hit {
				return res, true
			}
		}
		origCWD := *cwd
		anyChanged := false
		for _, item := range cmd.Items {
			if item == nil {
				continue
			}
			for _, pat := range item.Patterns {
				if res, hit := checkL3Embedded(pat, depth, origCWD, state); hit {
					return res, true
				}
			}
			itemCWD := origCWD
			if res, hit := checkL3StmtsMut(item.Stmts, depth, &itemCWD, state); hit {
				return res, true
			}
			if itemCWD != origCWD {
				anyChanged = true
			}
		}
		if anyChanged {
			*cwd = ""
		}
		return Match{}, false

	case *syntax.FuncDecl:
		if res, hit := checkL3ForkBomb(cmd); hit {
			return res, true
		}
		bodyCWD := *cwd
		return checkL3Stmt(cmd.Body, depth, &bodyCWD, state)

	case *syntax.TimeClause:
		return checkL3Stmt(cmd.Stmt, depth, cwd, state)

	case *syntax.CoprocClause:
		if cmd.Name != nil {
			if res, hit := checkL3Embedded(cmd.Name, depth, *cwd, state); hit {
				return res, true
			}
		}
		childCWD := *cwd
		return checkL3Stmt(cmd.Stmt, depth, &childCWD, state)

	case *syntax.DeclClause:
		for _, a := range cmd.Args {
			if res, hit := checkL3Embedded(a, depth, *cwd, state); hit {
				return res, true
			}
		}
		return Match{}, false

	case *syntax.ArithmCmd:
		return checkL3Embedded(cmd, depth, *cwd, state)

	case *syntax.TestClause:
		return checkL3Embedded(cmd, depth, *cwd, state)

	case *syntax.LetClause:
		return checkL3Embedded(cmd, depth, *cwd, state)

	case *syntax.TestDecl:
		if cmd.Description != nil {
			if res, hit := checkL3Embedded(cmd.Description, depth, *cwd, state); hit {
				return res, true
			}
		}
		childCWD := *cwd
		return checkL3Stmt(cmd.Body, depth, &childCWD, state)

	default:
		return checkL3Embedded(cmd, depth, *cwd, state)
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

func checkL3PipeToShell(left, right *syntax.Stmt, depth int, cwd string, state *scanState) (Match, bool) {
	if left == nil || right == nil {
		return Match{}, false
	}
	rightCall, ok := right.Cmd.(*syntax.CallExpr)
	if !ok || len(rightCall.Args) == 0 {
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
	if (target.HasParamExp || target.HasDynamic) && !isSafeNonDevAbsolutePrefix(target.StaticPrefix) {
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

	case base == "cp" || base == "mv":
		return checkL3CopyMoveRawDevice(base, cur, effCWD, state)

	case isShellBinary(base):
		return checkL3NestedShell(cur, depth, effCWD, state)

	case base == "su":
		return checkL3Su(cur, depth, effCWD, state)

	case base == "eval":
		return checkL3Eval(cur, depth, effCWD, state)

	case base == "xargs":
		return checkL3Xargs(cur, depth, effCWD, state)

	case base == "find":
		return checkL3Find(cur, depth, effCWD, state)

	case isScriptInterpreterBinary(base):
		checkNoAutoInlineInterpreter(base, cur, state)
		return Match{}, false

	case base == "awk" || base == "gawk" || base == "mawk" || base == "nawk":
		checkNoAutoAwk(base, cur, state)
		return Match{}, false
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

	effective := lit
	if !path.IsAbs(effective) {
		if cwd == "" {
			relClean := path.Clean(effective)
			if relClean == "." || relClean == ".." || strings.HasPrefix(relClean, "../") {
				return true
			}
			effective = path.Join("/", effective)
		} else {
			effective = path.Join(cwd, effective)
		}
	}

	cleaned := path.Clean(effective)
	cleaned, _ = normalizeMagicProcPath(cleaned)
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
			if !path.IsAbs(effective) {
				if cwd == "" {
					relClean := path.Clean(effective)
					if relClean == ".." || strings.HasPrefix(relClean, "../") {
						return Match{
							RuleID:         RuleBlockDeviceTool,
							Reason:         fmt.Sprintf("禁止 dd 在未知工作目录下向相对上级路径写入: %s", w.Raw),
							MatchedCommand: FormatCommandSummary(args),
						}, true
					}
					effective = path.Join("/", effective)
				} else {
					effective = path.Join(cwd, effective)
				}
			}
			cleaned := path.Clean(effective)
			cleaned, _ = normalizeMagicProcPath(cleaned)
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
			p = path.Join(cwd, p)
		}
		if !path.IsAbs(p) {
			return false
		}
		cleaned := path.Clean(p)
		cleaned, _ = normalizeMagicProcPath(cleaned)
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
	if !path.IsAbs(effective) {
		if cwd == "" {
			effective = path.Join("/", effective)
		} else {
			effective = path.Join(cwd, effective)
		}
	}
	cleaned := path.Clean(effective)
	cleaned, _ = normalizeMagicProcPath(cleaned)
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
		if (args[i].HasParamExp || args[i].HasDynamic) && !isSafeNonDevAbsolutePrefix(args[i].StaticPrefix) {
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

	if targetDir != nil {
		if isRawDeviceOrSysrqTarget(*targetDir, cwd) {
			return Match{
				RuleID:         RuleRawDeviceWrite,
				Reason:         fmt.Sprintf("禁止 %s 写入原始块设备目标: %s", base, targetDir.Raw),
				MatchedCommand: FormatCommandSummary(args),
			}, true
		}
		if (targetDir.HasParamExp || targetDir.HasDynamic) && !isSafeNonDevAbsolutePrefix(targetDir.StaticPrefix) {
			state.markNoAuto(
				RuleNoAutoDynamicTarget,
				fmt.Sprintf("%s 目标目录 %s 为动态路径，禁止全自动放行", base, targetDir.Raw),
				FormatCommandSummary(args),
			)
		}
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
		if (dst.HasParamExp || dst.HasDynamic) && !isSafeNonDevAbsolutePrefix(dst.StaticPrefix) {
			state.markNoAuto(
				RuleNoAutoDynamicTarget,
				fmt.Sprintf("%s 目标路径 %s 为动态路径，禁止全自动放行", base, dst.Raw),
				FormatCommandSummary(args),
			)
		}
	}
	return Match{}, false
}

func checkL3NestedShell(args []ResolvedWord, depth int, cwd string, state *scanState) (Match, bool) {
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
		return checkL3Script(args[i].ScriptText, depth, cwd, state)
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
	return checkL3Script(joined, depth, cwd, state)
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

// checkNoAutoInlineInterpreter marks inline code execution via scripting
// interpreters (python -c, perl -e, ruby -e, node -e, php -r, lua -e, etc.) as
// non-auto-approvable during temporary auto_mode_until while keeping human
// approval available.
func checkNoAutoInlineInterpreter(base string, args []ResolvedWord, state *scanState) {
	isPython := base == "python" || base == "python2" || base == "python3" ||
		strings.HasPrefix(base, "python2.") || strings.HasPrefix(base, "python3.")
	isPerl := base == "perl" || strings.HasPrefix(base, "perl5")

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
		if tok == "--" {
			return
		}
		if tok == "-" {
			state.markNoAuto(
				RuleNoAutoInlineInterpreter,
				fmt.Sprintf("解释器 %s 从标准输入执行脚本，禁止全自动放行", base),
				FormatCommandSummary(args),
			)
			return
		}
		if strings.HasPrefix(tok, "--") {
			flag := tok
			if eq := strings.IndexByte(tok, '='); eq >= 0 {
				flag = tok[:eq]
			}
			if (base == "node" || base == "nodejs") && (flag == "--eval" || flag == "--print") {
				state.markNoAuto(
					RuleNoAutoInlineInterpreter,
					fmt.Sprintf("禁止全自动执行 %s 内联脚本选项 %s", base, tok),
					FormatCommandSummary(args),
				)
				return
			}
			continue
		}
		if len(tok) >= 2 && tok[0] == '-' {
			switch {
			case isPython:
				if strings.ContainsRune(tok[1:], 'c') {
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行 %s -c 内联代码", base),
						FormatCommandSummary(args),
					)
					return
				}
			case isPerl:
				if strings.ContainsAny(tok[1:], "eE") {
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行 %s -e/-E 内联代码", base),
						FormatCommandSummary(args),
					)
					return
				}
			case base == "ruby" || base == "lua" || base == "luajit":
				if strings.ContainsRune(tok[1:], 'e') {
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行 %s -e 内联代码", base),
						FormatCommandSummary(args),
					)
					return
				}
			case base == "node" || base == "nodejs":
				if strings.ContainsAny(tok[1:], "ep") {
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行 %s 内联代码选项 %s", base, tok),
						FormatCommandSummary(args),
					)
					return
				}
			case base == "php":
				if strings.ContainsRune(tok[1:], 'r') {
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行 %s -r 内联代码", base),
						FormatCommandSummary(args),
					)
					return
				}
			}
			continue
		}
		// Reached script file positional argument; stop scanning interpreter flags.
		return
	}
}

// checkNoAutoAwk flags awk/gawk/mawk/nawk invocations that execute shell
// commands (system(...), command pipes | / |&, getline, external -f script, or
// dynamic program text) as non-auto-approvable while allowing plain read-only
// awk formatting (e.g. `awk '{print $1}' /etc/hosts`) to stay normal L2.
func checkNoAutoAwk(base string, args []ResolvedWord, state *scanState) {
	hasExplicitProgram := false
	var programs []ResolvedWord
	endOfOpts := false

	for i := 1; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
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
				if IsLongOptPrefixMin(flag, "--file", 4) || flag == "--include" || flag == "--load" {
					state.markNoAuto(
						RuleNoAutoInlineInterpreter,
						fmt.Sprintf("禁止全自动执行带外部脚本/模块选项 %s 的 %s", tok, base),
						FormatCommandSummary(args),
					)
					return
				}
				if IsLongOptPrefixMin(flag, "--source", 4) {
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
		if !hasExplicitProgram {
			hasExplicitProgram = true
			programs = append(programs, w)
			break
		}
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
				fmt.Sprintf("禁止全自动执行包含 system/管道/getline 的 %s 程序", base),
				FormatCommandSummary(args),
			)
			return
		}
	}
}

// awkProgramHasExecOrPipe scans an awk program string (ignoring comments and
// quoted strings except for command-pipe detection) for `system(...)`,
// `getline`, coprocess `|&`, or external command pipe `|` (excluding `||`).
func awkProgramHasExecOrPipe(src string) bool {
	inDbl := false
	inRegex := false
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
			continue
		}
		if c == '"' {
			inDbl = true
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
