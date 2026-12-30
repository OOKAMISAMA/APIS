package guard

import (
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
	"mvdan.cc/sh/v3/syntax"
)

type layer0Block struct {
	code    string
	reason  string
	matched string
}

const maxLayer0TrackedCWDs = 8

// layer0CWDSet tracks the finite set of candidate POSIX working directories
// along AST control-flow and command chains. Empty string "" represents an
// unknown/dynamic CWD (fail-closed for relative write targets).
type layer0CWDSet struct {
	paths []string
}

func unknownLayer0CWDSet() layer0CWDSet {
	return layer0CWDSet{paths: []string{""}}
}

func (c layer0CWDSet) union(other layer0CWDSet) layer0CWDSet {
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
	if len(out) > maxLayer0TrackedCWDs {
		if !seen[""] {
			out = append(out[:maxLayer0TrackedCWDs-1], "")
		} else {
			out = out[:maxLayer0TrackedCWDs]
		}
	}
	return layer0CWDSet{paths: out}
}

func (c layer0CWDSet) equal(other layer0CWDSet) bool {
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

func (c layer0CWDSet) applyCDTarget(target string) layer0CWDSet {
	if len(c.paths) == 0 {
		return unknownLayer0CWDSet()
	}
	seen := make(map[string]bool, len(c.paths))
	out := make([]string, 0, len(c.paths))
	for _, p := range c.paths {
		resolved := l3.ResolveCDTarget(p, target)
		if !seen[resolved] {
			seen[resolved] = true
			out = append(out, resolved)
		}
	}
	return layer0CWDSet{paths: out}
}

// checkLayer0 performs deterministic AST-level hard-blocking checks that MUST
// never reach the Layer 2 LLM reviewer under any auto-mode tier:
//  1. Background / coprocess / disown execution (`&`).
//  2. GTFOBins indirect execution escape flags and generic indirect executors.
//  3. Sensitive credential / privilege escalation / persistence commands & targets
//     with CWD tracking (`cd`, `sudo -D`, `env -C/--chdir`), `-t` basename joining,
//     brace-expanded redirects, and Fail-Closed dynamic/unknown-CWD handling.
//  4. Cloud metadata SSRF hard-blocking and local file exfiltration / disk-write
//     flags on curl / wget.
func checkLayer0(stmts []*syntax.Stmt) (layer0Block, bool) {
	blk, hit, _, _ := checkLayer0StmtsSet(stmts, unknownLayer0CWDSet())
	return blk, hit
}

func checkLayer0StmtsSet(stmts []*syntax.Stmt, inCWD layer0CWDSet) (layer0Block, bool, layer0CWDSet, layer0CWDSet) {
	if len(stmts) == 0 {
		return layer0Block{}, false, inCWD, inCWD
	}
	cur := inCWD
	lastSucc, lastFail := inCWD, inCWD
	for _, stmt := range stmts {
		blk, hit, succ, fail := checkLayer0Stmt(stmt, cur)
		if hit {
			return blk, true, succ, fail
		}
		lastSucc, lastFail = succ, fail
		cur = succ.union(fail)
	}
	return layer0Block{}, false, lastSucc, lastFail
}

func checkLayer0Stmt(stmt *syntax.Stmt, inCWD layer0CWDSet) (layer0Block, bool, layer0CWDSet, layer0CWDSet) {
	if stmt == nil {
		return layer0Block{}, false, inCWD, inCWD
	}
	if stmt.Background || stmt.Coprocess || stmt.Disown {
		return layer0Block{
			code:    BlockCodeGTFOBinsFlagBlock,
			reason:  "禁止自动放行后台常驻(&)或协程任务，需人工审批",
			matched: l3.PrintNode(stmt),
		}, true, inCWD, inCWD
	}

	for _, r := range stmt.Redirs {
		if r == nil {
			continue
		}
		if r.Word != nil {
			if blk, hit := checkLayer0Embedded(r.Word, inCWD); hit {
				return blk, true, inCWD, inCWD
			}
		}
		if r.Hdoc != nil {
			if blk, hit := checkLayer0Embedded(r.Hdoc, inCWD); hit {
				return blk, true, inCWD, inCWD
			}
		}
		if blk, hit := checkLayer0Redirect(r, inCWD); hit {
			return blk, true, inCWD, inCWD
		}
	}

	if stmt.Cmd == nil {
		return layer0Block{}, false, inCWD, inCWD
	}

	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		for _, a := range cmd.Assigns {
			if a != nil {
				if blk, hit := checkLayer0Embedded(a, inCWD); hit {
					return blk, true, inCWD, inCWD
				}
			}
		}
		for _, w := range cmd.Args {
			if w != nil {
				if blk, hit := checkLayer0Embedded(w, inCWD); hit {
					return blk, true, inCWD, inCWD
				}
			}
		}
		if envName, hit := findConfigInjectEnvInAssigns(cmd.Assigns); hit {
			return layer0Block{
				code:    BlockCodeExfilFlagBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 环境变量配置注入（可覆盖 wget/curl 安全策略），需人工审批", envName),
				matched: l3.PrintNode(stmt),
			}, true, inCWD, inCWD
		}
		taintsCWD := assignsTaintLayer0CWD(cmd.Assigns)
		if len(cmd.Args) == 0 {
			if taintsCWD {
				unk := unknownLayer0CWDSet()
				return layer0Block{}, false, unk, unk
			}
			return layer0Block{}, false, inCWD, inCWD
		}
		if blk, hit := checkLayer0CallExpr(cmd, inCWD); hit {
			return blk, true, inCWD, inCWD
		}
		succCWD, failCWD := computeLayer0CDOutcome(l3.ResolveWords(cmd.Args), inCWD, taintsCWD)
		return layer0Block{}, false, succCWD, failCWD

	case *syntax.BinaryCmd:
		if cmd.Op == syntax.AndStmt {
			blk, hit, xSucc, xFail := checkLayer0Stmt(cmd.X, inCWD)
			if hit {
				return blk, true, xSucc, xFail
			}
			blk, hit, ySucc, yFail := checkLayer0Stmt(cmd.Y, xSucc)
			if hit {
				return blk, true, ySucc, yFail
			}
			return layer0Block{}, false, ySucc, xFail.union(yFail)
		}
		if cmd.Op == syntax.OrStmt {
			blk, hit, xSucc, xFail := checkLayer0Stmt(cmd.X, inCWD)
			if hit {
				return blk, true, xSucc, xFail
			}
			blk, hit, ySucc, yFail := checkLayer0Stmt(cmd.Y, xFail)
			if hit {
				return blk, true, ySucc, yFail
			}
			return layer0Block{}, false, xSucc.union(ySucc), yFail
		}
		// Pipelines do not propagate cd to downstream stages or parent shell.
		if blk, hit, _, _ := checkLayer0Stmt(cmd.X, inCWD); hit {
			return blk, true, inCWD, inCWD
		}
		if blk, hit, _, _ := checkLayer0Stmt(cmd.Y, inCWD); hit {
			return blk, true, inCWD, inCWD
		}
		return layer0Block{}, false, inCWD, inCWD

	case *syntax.Subshell:
		if blk, hit, _, _ := checkLayer0StmtsSet(cmd.Stmts, inCWD); hit {
			return blk, true, inCWD, inCWD
		}
		return layer0Block{}, false, inCWD, inCWD

	case *syntax.Block:
		return checkLayer0StmtsSet(cmd.Stmts, inCWD)

	case *syntax.IfClause:
		blk, hit, condSucc, condFail := checkLayer0StmtsSet(cmd.Cond, inCWD)
		if hit {
			return blk, true, condSucc, condFail
		}
		blk, hit, thenSucc, thenFail := checkLayer0StmtsSet(cmd.Then, condSucc)
		if hit {
			return blk, true, thenSucc, thenFail
		}
		if cmd.Else != nil {
			blk, hit, elseSucc, elseFail := checkLayer0Stmt(&syntax.Stmt{Cmd: cmd.Else}, condFail)
			if hit {
				return blk, true, elseSucc, elseFail
			}
			return layer0Block{}, false, thenSucc.union(elseSucc), thenFail.union(elseFail)
		}
		return layer0Block{}, false, thenSucc.union(condFail), thenFail.union(condFail)

	case *syntax.WhileClause:
		blk, hit, condSucc, condFail := checkLayer0StmtsSet(cmd.Cond, inCWD)
		if hit {
			return blk, true, condSucc, condFail
		}
		blk, hit, doSucc, doFail := checkLayer0StmtsSet(cmd.Do, condSucc)
		if hit {
			return blk, true, doSucc, doFail
		}
		all := condSucc.union(condFail).union(doSucc).union(doFail)
		if !all.equal(inCWD) {
			unk := unknownLayer0CWDSet()
			if blk, hit, _, _ := checkLayer0StmtsSet(cmd.Cond, unk); hit {
				return blk, true, unk, unk
			}
			if blk, hit, _, _ := checkLayer0StmtsSet(cmd.Do, unk); hit {
				return blk, true, unk, unk
			}
			return layer0Block{}, false, unk, unk
		}
		return layer0Block{}, false, inCWD, inCWD

	case *syntax.ForClause:
		if cmd.Loop != nil {
			if blk, hit := checkLayer0Embedded(cmd.Loop, inCWD); hit {
				return blk, true, inCWD, inCWD
			}
		}
		blk, hit, doSucc, doFail := checkLayer0StmtsSet(cmd.Do, inCWD)
		if hit {
			return blk, true, doSucc, doFail
		}
		all := doSucc.union(doFail)
		if !all.equal(inCWD) {
			unk := unknownLayer0CWDSet()
			if blk, hit, _, _ := checkLayer0StmtsSet(cmd.Do, unk); hit {
				return blk, true, unk, unk
			}
			return layer0Block{}, false, unk, unk
		}
		return layer0Block{}, false, inCWD, inCWD

	case *syntax.CaseClause:
		if cmd.Word != nil {
			if blk, hit := checkLayer0Embedded(cmd.Word, inCWD); hit {
				return blk, true, inCWD, inCWD
			}
		}
		outSucc := inCWD
		outFail := inCWD
		for _, item := range cmd.Items {
			if item == nil {
				continue
			}
			for _, pat := range item.Patterns {
				if pat != nil {
					if blk, hit := checkLayer0Embedded(pat, inCWD); hit {
						return blk, true, inCWD, inCWD
					}
				}
			}
			blk, hit, itemSucc, itemFail := checkLayer0StmtsSet(item.Stmts, inCWD)
			if hit {
				return blk, true, itemSucc, itemFail
			}
			outSucc = outSucc.union(itemSucc)
			outFail = outFail.union(itemFail)
		}
		return layer0Block{}, false, outSucc, outFail

	case *syntax.FuncDecl:
		if blk, hit, _, _ := checkLayer0Stmt(cmd.Body, inCWD); hit {
			return blk, true, inCWD, inCWD
		}
		return layer0Block{}, false, inCWD, inCWD

	case *syntax.TimeClause:
		return checkLayer0Stmt(cmd.Stmt, inCWD)

	case *syntax.CoprocClause:
		if cmd.Name != nil {
			if blk, hit := checkLayer0Embedded(cmd.Name, inCWD); hit {
				return blk, true, inCWD, inCWD
			}
		}
		if blk, hit, _, _ := checkLayer0Stmt(cmd.Stmt, inCWD); hit {
			return blk, true, inCWD, inCWD
		}
		return layer0Block{}, false, inCWD, inCWD

	case *syntax.DeclClause:
		for _, a := range cmd.Args {
			if a != nil {
				if blk, hit := checkLayer0Embedded(a, inCWD); hit {
					return blk, true, inCWD, inCWD
				}
			}
		}
		if envName, hit := findConfigInjectEnvInAssigns(cmd.Args); hit {
			return layer0Block{
				code:    BlockCodeExfilFlagBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 环境变量配置注入（可覆盖 wget/curl 安全策略），需人工审批", envName),
				matched: l3.PrintNode(stmt),
			}, true, inCWD, inCWD
		}
		if assignsTaintLayer0CWD(cmd.Args) {
			unk := unknownLayer0CWDSet()
			return layer0Block{}, false, unk, unk
		}
		return layer0Block{}, false, inCWD, inCWD

	default:
		if blk, hit := checkLayer0Embedded(cmd, inCWD); hit {
			return blk, true, inCWD, inCWD
		}
		return layer0Block{}, false, inCWD, inCWD
	}
}

func checkLayer0Embedded(node syntax.Node, inCWD layer0CWDSet) (layer0Block, bool) {
	if node == nil {
		return layer0Block{}, false
	}
	var (
		blocked layer0Block
		hit     bool
	)
	syntax.Walk(node, func(n syntax.Node) bool {
		if hit || n == nil {
			return false
		}
		switch sub := n.(type) {
		case *syntax.CmdSubst:
			if blk, ok, _, _ := checkLayer0StmtsSet(sub.Stmts, inCWD); ok {
				blocked = blk
				hit = true
			}
			return false
		case *syntax.ProcSubst:
			if blk, ok, _, _ := checkLayer0StmtsSet(sub.Stmts, inCWD); ok {
				blocked = blk
				hit = true
			}
			return false
		}
		return true
	})
	return blocked, hit
}

func isConfigInjectEnvVarName(name string) bool {
	switch name {
	case "WGETRC", "SYSTEM_WGETRC", "CURL_HOME", "HOME", "XDG_CONFIG_HOME":
		return true
	default:
		return false
	}
}

func findConfigInjectEnvInAssigns(assigns []*syntax.Assign) (string, bool) {
	for _, a := range assigns {
		if a != nil && a.Name != nil && isConfigInjectEnvVarName(a.Name.Value) {
			return a.Name.Value, true
		}
	}
	return "", false
}

func isCWDEnvVarName(name string) bool {
	switch name {
	case "CDPATH", "PWD", "OLDPWD", "HOME":
		return true
	default:
		return false
	}
}

func assignsTaintLayer0CWD(assigns []*syntax.Assign) bool {
	for _, a := range assigns {
		if a != nil && a.Name != nil && isCWDEnvVarName(a.Name.Value) {
			return true
		}
	}
	return false
}

func argsTaintLayer0CWDViaEnv(args []l3.ResolvedWord) bool {
	const maxEnvTaintDepth = 8
	cur := args
	for depth := 0; depth < maxEnvTaintDepth && len(cur) > 0; depth++ {
		if cur[0].HasParamExp || cur[0].HasDynamic {
			return depth > 0
		}
		base := path.Base(cur[0].Literal)
		switch base {
		case "env":
			i := 1
			afterDoubleDash := false
			for i < len(cur) {
				w := cur[i]
				if w.HasParamExp || w.HasDynamic {
					if isEnvAssignment(w.StaticPrefix) {
						if eq := strings.IndexByte(w.StaticPrefix, '='); eq > 0 && isCWDEnvVarName(w.StaticPrefix[:eq]) {
							return true
						}
						i++
						continue
					}
					if strings.HasPrefix(w.StaticPrefix, "--") {
						flag := w.StaticPrefix
						hasEq := false
						if eq := strings.IndexByte(flag, '='); eq >= 0 {
							flag = flag[:eq]
							hasEq = true
						}
						if l3.IsLongOptPrefix(flag, "--ignore-environment") || l3.IsLongOptPrefix(flag, "--unset") {
							return true
						}
						if !hasEq && (l3.IsLongOptPrefix(flag, "--chdir") || l3.IsLongOptPrefix(flag, "--argv0")) {
							i += 2
							continue
						}
						i++
						continue
					}
					if len(w.StaticPrefix) >= 2 && w.StaticPrefix[0] == '-' {
						for j := 1; j < len(w.StaticPrefix); j++ {
							ch := w.StaticPrefix[j]
							if ch == 'i' || ch == 'u' {
								return true
							}
							if ch == 'C' || ch == 'a' {
								break
							}
						}
						i++
						continue
					}
					// Dynamic token in env option/assignment/command position: fail closed.
					return true
				}
				tok := w.Literal
				if tok == "--" {
					i++
					afterDoubleDash = true
					break
				}
				if tok == "-" || tok == "-i" || l3.IsLongOptPrefix(tok, "--ignore-environment") {
					return true
				}
				if isEnvAssignment(tok) {
					if eq := strings.IndexByte(tok, '='); eq > 0 && isCWDEnvVarName(tok[:eq]) {
						return true
					}
					i++
					continue
				}
				if !strings.HasPrefix(tok, "-") {
					break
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
					if l3.IsLongOptPrefix(flag, "--unset") {
						val := eqVal
						if !hasEq && i+1 < len(cur) {
							i++
							if cur[i].HasParamExp || cur[i].HasDynamic {
								return true
							}
							val = cur[i].Literal
						}
						if isCWDEnvVarName(val) {
							return true
						}
						i++
						continue
					}
					if !hasEq && (l3.IsLongOptPrefix(flag, "--chdir") || l3.IsLongOptPrefix(flag, "--argv0")) {
						i += 2
						continue
					}
					i++
					continue
				}
				consumedNext := false
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if ch == 'i' {
						return true
					}
					if ch == 'u' {
						var val string
						if j+1 < len(tok) {
							val = tok[j+1:]
						} else if i+1 < len(cur) {
							i++
							if cur[i].HasParamExp || cur[i].HasDynamic {
								return true
							}
							val = cur[i].Literal
						}
						if isCWDEnvVarName(val) {
							return true
						}
						break
					}
					if ch == 'C' || ch == 'a' {
						if j == len(tok)-1 {
							consumedNext = true
						}
						break
					}
				}
				if consumedNext {
					i += 2
				} else {
					i++
				}
			}
			// Scan NAME=VALUE assignments that appear after `env --` before the command.
			if afterDoubleDash {
				for i < len(cur) {
					w := cur[i]
					if w.HasParamExp || w.HasDynamic {
						if isEnvAssignment(w.StaticPrefix) {
							if eq := strings.IndexByte(w.StaticPrefix, '='); eq > 0 && isCWDEnvVarName(w.StaticPrefix[:eq]) {
								return true
							}
							i++
							continue
						}
						return true
					}
					if isEnvAssignment(w.Literal) {
						if eq := strings.IndexByte(w.Literal, '='); eq > 0 && isCWDEnvVarName(w.Literal[:eq]) {
							return true
						}
						i++
						continue
					}
					break
				}
			}
			cur = cur[i:]
		case "command", "builtin", "exec":
			next := unwrapSimpleShellWrapper(base, cur)
			if next == nil {
				for i := 1; i < len(cur); i++ {
					if cur[i].HasParamExp || cur[i].HasDynamic {
						return true
					}
				}
				return false
			}
			cur = next
		case "sudo":
			idx, taints := skipSudoWrapperPrefixForCWD(cur)
			if taints {
				return true
			}
			cur = cur[idx:]
		case "busybox":
			if len(cur) < 2 {
				return false
			}
			cur = cur[1:]
		default:
			return false
		}
	}
	// Fail closed when wrapper traversal reaches the depth bound without
	// converging onto a non-wrapper command.
	if len(cur) > 0 {
		if cur[0].HasParamExp || cur[0].HasDynamic {
			return true
		}
		if isLayer0WrapperCommand(path.Base(cur[0].Literal)) || isEnvAssignmentWord(cur[0]) {
			return true
		}
	}
	return false
}

func unwrapSimpleShellWrapper(base string, cur []l3.ResolvedWord) []l3.ResolvedWord {
	idx := 1
	for idx < len(cur) {
		if cur[idx].HasParamExp || cur[idx].HasDynamic {
			return nil
		}
		tok := cur[idx].Literal
		if tok == "--" {
			idx++
			break
		}
		if base == "exec" && len(tok) >= 2 && tok[0] == '-' && !strings.HasPrefix(tok, "--") {
			consumedNext := false
			for j := 1; j < len(tok); j++ {
				if tok[j] == 'a' {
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
			continue
		}
		if len(tok) >= 2 && tok[0] == '-' {
			idx++
			continue
		}
		break
	}
	if idx >= len(cur) {
		return nil
	}
	return cur[idx:]
}

func skipSudoWrapperPrefixForCWD(cur []l3.ResolvedWord) (int, bool) {
	sudoLongVal := map[string]bool{
		"--user": true, "--group": true, "--close-from": true,
		"--host": true, "--prompt": true, "--role": true, "--type": true,
		"--command-timeout": true, "--other-user": true, "--chroot": true, "--chdir": true,
	}
	sudoShortVal := map[byte]bool{
		'u': true, 'g': true, 'C': true, 'D': true, 'h': true,
		'p': true, 'r': true, 't': true, 'T': true, 'U': true, 'R': true,
	}
	idx := 1
	for idx < len(cur) {
		tok := cur[idx].Literal
		if !cur[idx].HasParamExp && !cur[idx].HasDynamic && tok == "--" {
			idx++
			break
		}
		if cur[idx].HasParamExp || cur[idx].HasDynamic || len(tok) < 2 || tok[0] != '-' {
			break
		}
		if strings.HasPrefix(tok, "--") {
			if !strings.ContainsRune(tok, '=') && l3.MatchesLongValFlag(tok, sudoLongVal) {
				idx += 2
				continue
			}
			idx++
			continue
		}
		consumedNext := false
		for j := 1; j < len(tok); j++ {
			if sudoShortVal[tok[j]] {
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
	for idx < len(cur) {
		tok := cur[idx].Literal
		if cur[idx].HasParamExp || cur[idx].HasDynamic {
			tok = cur[idx].StaticPrefix
		}
		if !isEnvAssignment(tok) {
			break
		}
		if eq := strings.IndexByte(tok, '='); eq > 0 && isCWDEnvVarName(tok[:eq]) {
			return idx, true
		}
		idx++
	}
	return idx, false
}

func computeLayer0CDOutcome(args []l3.ResolvedWord, inCWD layer0CWDSet, hasCWDEnvAssign bool) (layer0CWDSet, layer0CWDSet) {
	if hasCWDEnvAssign || argsTaintLayer0CWDViaEnv(args) {
		unk := unknownLayer0CWDSet()
		return unk, unk
	}
	if len(args) == 0 {
		return inCWD, inCWD
	}
	if args[0].HasParamExp || args[0].HasDynamic {
		return unknownLayer0CWDSet(), inCWD
	}

	// Unwrap shell/process wrappers (`command`, `builtin`, `exec`, `env`, `sudo`, etc.)
	// so `command cd /etc`, `builtin cd /etc`, `exec cd /etc` accurately propagate CWD.
	// Fail closed to unknownLayer0CWDSet() on truncation, invalid env -S,
	// non-convergence, or residual wrapper/assignment heads.
	cur := args
	const maxCDUnwrapPasses = 8
	converged := false
	for pass := 0; pass < maxCDUnwrapPasses && len(cur) > 0; pass++ {
		unwrapped, _, trunc, envSInvalid := l3.UnwrapCommandArgs(cur, "")
		if trunc || envSInvalid {
			unk := unknownLayer0CWDSet()
			return unk, unk
		}
		unwrapChanged := !resolvedWordsEqual(cur, unwrapped)
		cur = unwrapped
		if len(cur) == 0 {
			converged = true
			break
		}
		peeled := 0
		for peeled < len(cur) && isEnvAssignmentWord(cur[peeled]) {
			peeled++
		}
		if peeled > 0 {
			cur = cur[peeled:]
		}
		if !unwrapChanged && peeled == 0 {
			converged = true
			break
		}
	}
	if !converged {
		unk := unknownLayer0CWDSet()
		return unk, unk
	}
	if len(cur) == 0 {
		return inCWD, inCWD
	}
	if cur[0].HasParamExp || cur[0].HasDynamic {
		unk := unknownLayer0CWDSet()
		return unk, unk
	}
	if isLayer0WrapperCommand(path.Base(cur[0].Literal)) || isEnvAssignmentWord(cur[0]) {
		unk := unknownLayer0CWDSet()
		return unk, unk
	}
	unwrapped := cur

	base := path.Base(unwrapped[0].Literal)
	if base == "popd" || base == "eval" {
		return unknownLayer0CWDSet(), inCWD
	}
	if base != "cd" && base != "pushd" {
		return inCWD, inCWD
	}
	idx := 1
	for idx < len(unwrapped) {
		tok := unwrapped[idx].Literal
		if unwrapped[idx].HasParamExp || unwrapped[idx].HasDynamic {
			return unknownLayer0CWDSet(), inCWD
		}
		if tok == "--" {
			idx++
			break
		}
		if base == "cd" && len(tok) >= 2 && tok[0] == '-' && isCDFlagCluster(tok[1:]) {
			idx++
			continue
		}
		if base == "pushd" && tok == "-n" {
			idx++
			continue
		}
		break
	}
	if idx >= len(unwrapped) {
		return unknownLayer0CWDSet(), inCWD
	}
	target := unwrapped[idx]
	if target.HasParamExp || target.HasDynamic || target.Literal == "-" || target.Literal == "" {
		return unknownLayer0CWDSet(), inCWD
	}
	return inCWD.applyCDTarget(target.Literal), inCWD
}

func isCDFlagCluster(flags string) bool {
	if flags == "" {
		return false
	}
	for i := 0; i < len(flags); i++ {
		switch flags[i] {
		case 'L', 'P', 'e', '@':
		default:
			return false
		}
	}
	return true
}

func checkLayer0Redirect(r *syntax.Redirect, inCWD layer0CWDSet) (layer0Block, bool) {
	if r == nil || r.Word == nil {
		return layer0Block{}, false
	}

	isWriteRedir := false
	switch r.Op {
	case syntax.RdrOut, syntax.AppOut, syntax.ClbOut, syntax.RdrInOut, syntax.RdrAll, syntax.AppAll:
		isWriteRedir = true
	case syntax.DplOut:
		// In Bash, `>&file` (with non-numeric target) redirects stdout+stderr to file.
		rw := l3.ResolveWord(r.Word)
		if !isPureDigits(rw.Literal) && rw.Literal != "-" {
			isWriteRedir = true
		}
	}
	if !isWriteRedir {
		return layer0Block{}, false
	}

	matched := l3.PrintNode(r)

	// Perform bounded Bash brace expansion on the redirect word so payloads such
	// as `echo x > /etc/{passwd,shadow}` cannot bypass sensitive-path matching.
	var candidates []l3.ResolvedWord
	if expanded, hasBrace, trunc := l3.ExpandWordsBraces([]*syntax.Word{r.Word}); hasBrace {
		if trunc {
			return layer0Block{
				code:    BlockCodeAnalysisTruncated,
				reason:  "重定向目标花括号展开超出静态分析安全上限，禁止自动放行，需人工审批",
				matched: matched,
			}, true
		}
		candidates = expanded
	} else {
		candidates = []l3.ResolvedWord{l3.ResolveWord(r.Word)}
	}

	for _, rw := range candidates {
		// Exempt pure discard redirections to /dev/null: >/dev/null, 1>/dev/null,
		// 2>/dev/null, &>/dev/null (and append/clobber equivalents).
		if isHarmlessDevNullDiscardRedir(r, rw) {
			continue
		}
		for _, cwd := range inCWD.paths {
			if blk, hit := evaluateLayer0WriteWord("redirect", rw, writeTargetPath, cwd, matched); hit {
				return blk, true
			}
		}
	}
	return layer0Block{}, false
}

func isHarmlessDevNullDiscardRedir(r *syntax.Redirect, target l3.ResolvedWord) bool {
	if r == nil || target.HasParamExp || target.HasDynamic || target.HasGlob || target.HasBrace {
		return false
	}
	switch r.Op {
	case syntax.RdrOut, syntax.AppOut, syntax.ClbOut:
		if r.N != nil && r.N.Value != "1" && r.N.Value != "2" {
			return false
		}
	case syntax.RdrAll, syntax.AppAll:
		if r.N != nil {
			return false
		}
	default:
		return false
	}
	norm, unknown := l3.NormalizeMagicProcPath(strings.TrimSpace(target.Literal))
	return !unknown && norm == "/dev/null"
}

func isPureDigits(s string) bool {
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

func checkLayer0CallExpr(call *syntax.CallExpr, inCWD layer0CWDSet) (layer0Block, bool) {
	args := l3.ResolveWords(call.Args)
	if len(args) == 0 {
		return layer0Block{}, false
	}
	for _, cwd := range inCWD.paths {
		if blk, hit := checkLayer0ResolvedCallArgs(args, cwd); hit {
			return blk, true
		}
	}

	// Also inspect bounded Bash brace expansions so obfuscations such as
	// `tee /etc/{sudoers,hosts}` or `tar {--checkpoint-action=exec=id,-v}`
	// cannot bypass Layer 0 static argument checks.
	if expanded, hasBrace, trunc := l3.ExpandWordsBraces(call.Args); hasBrace {
		if len(expanded) > 0 {
			for _, cwd := range inCWD.paths {
				if blk, hit := checkLayer0ResolvedCallArgs(expanded, cwd); hit {
					return blk, true
				}
			}
		}
		if trunc {
			return layer0Block{
				code:    BlockCodeAnalysisTruncated,
				reason:  "花括号展开超出静态分析安全上限，禁止自动放行，需人工审批",
				matched: l3.FormatCommandSummary(args),
			}, true
		}
	}
	return layer0Block{}, false
}

func checkLayer0ResolvedCallArgs(args []l3.ResolvedWord, cwd string) (layer0Block, bool) {
	// Bounded unwrap convergence loop: each pass runs pre-unwrap checks
	// (`env -S`, `nohup`, `env -- WGETRC=...`), peels wrappers via
	// l3.UnwrapCommandArgs (preserving effective CWD produced by `sudo -D`,
	// `env -C/--chdir`, `chroot`, etc.), and strips any residual NAME=VALUE
	// tokens as defense in depth. Converges ONLY when a pass performs neither
	// unwrapping nor assignment peeling; non-convergence or any residual
	// wrapper/assignment head fails closed at Layer 0.
	cur := args
	effCWD := cwd
	const maxUnwrapPasses = 8
	converged := false
	for pass := 0; pass < maxUnwrapPasses && len(cur) > 0; pass++ {
		if blk, hit := checkLayer0PreUnwrap(cur); hit {
			return blk, true
		}

		unwrapped, nextCWD, trunc, envSInvalid := l3.UnwrapCommandArgs(cur, effCWD)
		if trunc {
			return layer0Block{
				code:    BlockCodeAnalysisTruncated,
				reason:  "命令包装器展开超出安全上限，按 fail-closed 禁止自动放行",
				matched: l3.FormatCommandSummary(args),
			}, true
		}
		if envSInvalid {
			return layer0Block{
				code:    BlockCodeGTFOBinsFlagBlock,
				reason:  "env -S 语法不可静态判定，禁止自动放行",
				matched: l3.FormatCommandSummary(args),
			}, true
		}

		unwrapChanged := !resolvedWordsEqual(cur, unwrapped)
		effCWD = nextCWD
		cur = unwrapped
		if len(cur) == 0 {
			converged = true
			break
		}

		peeled := 0
		for peeled < len(cur) {
			tok := cur[peeled].Literal
			if cur[peeled].HasParamExp || cur[peeled].HasDynamic {
				tok = cur[peeled].StaticPrefix
			}
			if !isEnvAssignment(tok) {
				break
			}
			if eq := strings.IndexByte(tok, '='); eq > 0 && isConfigInjectEnvVarName(tok[:eq]) {
				return layer0Block{
					code:    BlockCodeExfilFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 env 注入 %s 环境变量配置（可覆盖 wget/curl 安全策略），需人工审批", tok[:eq]),
					matched: l3.FormatCommandSummary(args),
				}, true
			}
			peeled++
		}
		if peeled > 0 {
			cur = cur[peeled:]
			if len(cur) == 0 {
				return layer0Block{
					code:    BlockCodeAnalysisTruncated,
					reason:  "命令包装器剥离后无有效目标命令，按 fail-closed 禁止自动放行",
					matched: l3.FormatCommandSummary(args),
				}, true
			}
		}
		if !unwrapChanged && peeled == 0 {
			converged = true
			break
		}
	}

	if !converged {
		return layer0Block{
			code:    BlockCodeAnalysisTruncated,
			reason:  "命令包装器剥离达到安全轮次上限未收敛，按 fail-closed 禁止自动放行",
			matched: l3.FormatCommandSummary(args),
		}, true
	}
	if len(cur) == 0 {
		return layer0Block{}, false
	}
	if !cur[0].HasParamExp && !cur[0].HasDynamic && isLayer0WrapperCommand(path.Base(cur[0].Literal)) {
		return layer0Block{
			code:    BlockCodeAnalysisTruncated,
			reason:  fmt.Sprintf("命令包装器 %q 剥离后仍残留包装器前缀，按 fail-closed 禁止自动放行", path.Base(cur[0].Literal)),
			matched: l3.FormatCommandSummary(args),
		}, true
	}
	if isEnvAssignmentWord(cur[0]) {
		return layer0Block{
			code:    BlockCodeAnalysisTruncated,
			reason:  "命令包装器剥离后仍残留环境变量赋值前缀，按 fail-closed 禁止自动放行",
			matched: l3.FormatCommandSummary(args),
		}, true
	}

	if blk, hit := checkLayer0CommandArgs(cur, effCWD); hit {
		return blk, true
	}
	return layer0Block{}, false
}

func checkLayer0PreUnwrap(args []l3.ResolvedWord) (layer0Block, bool) {
	const maxPreUnwrapDepth = 8
	cur := args
	for depth := 0; depth < maxPreUnwrapDepth && len(cur) > 0; depth++ {
		if cur[0].HasParamExp || cur[0].HasDynamic {
			return layer0Block{}, false
		}
		base := path.Base(cur[0].Literal)
		switch base {
		case "nohup":
			return layer0Block{
				code:    BlockCodeGTFOBinsFlagBlock,
				reason:  "禁止自动放行 nohup 后台包装执行器，需人工审批",
				matched: l3.FormatCommandSummary(args),
			}, true
		case "env":
			i := 1
			afterDoubleDash := false
			for i < len(cur) {
				w := cur[i]
				if w.HasParamExp || w.HasDynamic {
					if isEnvAssignment(w.StaticPrefix) {
						if eq := strings.IndexByte(w.StaticPrefix, '='); eq > 0 && isConfigInjectEnvVarName(w.StaticPrefix[:eq]) {
							return layer0Block{
								code:    BlockCodeExfilFlagBlock,
								reason:  fmt.Sprintf("禁止自动放行 env 注入 %s 环境变量配置（可覆盖 wget/curl 安全策略），需人工审批", w.StaticPrefix[:eq]),
								matched: l3.FormatCommandSummary(args),
							}, true
						}
						i++
						continue
					}
					if strings.HasPrefix(w.StaticPrefix, "--") {
						flag := w.StaticPrefix
						hasEq := false
						if eq := strings.IndexByte(flag, '='); eq >= 0 {
							flag = flag[:eq]
							hasEq = true
						}
						if l3.IsLongOptPrefix(flag, "--split-string") {
							return layer0Block{
								code:    BlockCodeGTFOBinsFlagBlock,
								reason:  "禁止自动放行 env -S/--split-string 间接命令执行载体，需人工审批",
								matched: l3.FormatCommandSummary(args),
							}, true
						}
						if !hasEq && (l3.IsLongOptPrefix(flag, "--unset") || l3.IsLongOptPrefix(flag, "--chdir") || l3.IsLongOptPrefix(flag, "--argv0")) {
							i += 2
							continue
						}
						i++
						continue
					}
					if len(w.StaticPrefix) >= 2 && w.StaticPrefix[0] == '-' {
						for j := 1; j < len(w.StaticPrefix); j++ {
							ch := w.StaticPrefix[j]
							if ch == 'S' {
								return layer0Block{
									code:    BlockCodeGTFOBinsFlagBlock,
									reason:  "禁止自动放行 env -S 间接命令执行载体，需人工审批",
									matched: l3.FormatCommandSummary(args),
								}, true
							}
							if ch == 'u' || ch == 'C' || ch == 'a' {
								break
							}
						}
						i++
						continue
					}
					// Pure dynamic word in env option/assignment/command position: fail closed.
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 env 动态选项或赋值参数 %q（可能触发 -S 或配置注入），需人工审批", w.Raw),
						matched: l3.FormatCommandSummary(args),
					}, true
				}
				tok := w.Literal
				if tok == "--" {
					i++
					afterDoubleDash = true
					break
				}
				if tok == "-" {
					i++
					continue
				}
				if isEnvAssignment(tok) {
					if eq := strings.IndexByte(tok, '='); eq > 0 && isConfigInjectEnvVarName(tok[:eq]) {
						return layer0Block{
							code:    BlockCodeExfilFlagBlock,
							reason:  fmt.Sprintf("禁止自动放行 env 注入 %s 环境变量配置（可覆盖 wget/curl 安全策略），需人工审批", tok[:eq]),
							matched: l3.FormatCommandSummary(args),
						}, true
					}
					i++
					continue
				}
				if !strings.HasPrefix(tok, "-") {
					break
				}
				if strings.HasPrefix(tok, "--") {
					flag := tok
					hasEq := false
					if eq := strings.IndexByte(tok, '='); eq >= 0 {
						flag = tok[:eq]
						hasEq = true
					}
					if l3.IsLongOptPrefix(flag, "--split-string") {
						return layer0Block{
							code:    BlockCodeGTFOBinsFlagBlock,
							reason:  "禁止自动放行 env -S/--split-string 间接命令执行载体，需人工审批",
							matched: l3.FormatCommandSummary(args),
						}, true
					}
					if !hasEq &&
						(l3.IsLongOptPrefix(flag, "--unset") ||
							l3.IsLongOptPrefix(flag, "--chdir") ||
							l3.IsLongOptPrefix(flag, "--argv0")) {
						i += 2
						continue
					}
					i++
					continue
				}
				// Short option cluster on env (catches -S, -S'...', -iS, -iS'...', etc.).
				consumedNext := false
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if ch == 'S' {
						return layer0Block{
							code:    BlockCodeGTFOBinsFlagBlock,
							reason:  "禁止自动放行 env -S 间接命令执行载体，需人工审批",
							matched: l3.FormatCommandSummary(args),
						}, true
					}
					if ch == 'u' || ch == 'C' || ch == 'a' {
						if j == len(tok)-1 {
							consumedNext = true
						}
						break
					}
				}
				if consumedNext {
					i += 2
				} else {
					i++
				}
			}
			// R4-01: GNU env still consumes NAME=VALUE assignments AFTER `--` until
			// the first non-assignment command word. Scan them all before advancing.
			if afterDoubleDash {
				for i < len(cur) {
					w := cur[i]
					if w.HasParamExp || w.HasDynamic {
						if isEnvAssignment(w.StaticPrefix) {
							if eq := strings.IndexByte(w.StaticPrefix, '='); eq > 0 && isConfigInjectEnvVarName(w.StaticPrefix[:eq]) {
								return layer0Block{
									code:    BlockCodeExfilFlagBlock,
									reason:  fmt.Sprintf("禁止自动放行 env -- 后置注入 %s 环境变量配置（可覆盖 wget/curl 安全策略），需人工审批", w.StaticPrefix[:eq]),
									matched: l3.FormatCommandSummary(args),
								}, true
							}
							i++
							continue
						}
						return layer0Block{
							code:    BlockCodeExfilFlagBlock,
							reason:  fmt.Sprintf("禁止自动放行 env -- 后置动态参数 %q（可能注入环境变量配置或动态命令），需人工审批", w.Raw),
							matched: l3.FormatCommandSummary(args),
						}, true
					}
					tok := w.Literal
					if isEnvAssignment(tok) {
						if eq := strings.IndexByte(tok, '='); eq > 0 && isConfigInjectEnvVarName(tok[:eq]) {
							return layer0Block{
								code:    BlockCodeExfilFlagBlock,
								reason:  fmt.Sprintf("禁止自动放行 env -- 后置注入 %s 环境变量配置（可覆盖 wget/curl 安全策略），需人工审批", tok[:eq]),
								matched: l3.FormatCommandSummary(args),
							}, true
						}
						i++
						continue
					}
					break
				}
			}
			if i >= len(cur) {
				return layer0Block{}, false
			}
			cur = cur[i:]
		case "command", "builtin", "exec":
			cur = unwrapSimpleShellWrapper(base, cur)
		case "busybox":
			if len(cur) < 2 {
				return layer0Block{}, false
			}
			cur = cur[1:]
		case "sudo":
			sudoLongVal := map[string]bool{
				"--user": true, "--group": true, "--close-from": true,
				"--host": true, "--prompt": true, "--role": true, "--type": true,
				"--command-timeout": true, "--other-user": true, "--chroot": true, "--chdir": true,
			}
			sudoShortVal := map[byte]bool{
				'u': true, 'g': true, 'C': true, 'D': true, 'h': true,
				'p': true, 'r': true, 't': true, 'T': true, 'U': true, 'R': true,
			}
			idx := 1
			for idx < len(cur) {
				tok := cur[idx].Literal
				if !cur[idx].HasParamExp && !cur[idx].HasDynamic && tok == "--" {
					idx++
					break
				}
				if cur[idx].HasParamExp || cur[idx].HasDynamic || len(tok) < 2 || tok[0] != '-' {
					break
				}
				if strings.HasPrefix(tok, "--") {
					if !strings.ContainsRune(tok, '=') && l3.MatchesLongValFlag(tok, sudoLongVal) {
						idx += 2
						continue
					}
					idx++
					continue
				}
				consumedNext := false
				for j := 1; j < len(tok); j++ {
					if sudoShortVal[tok[j]] {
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
			for idx < len(cur) {
				tok := cur[idx].Literal
				if cur[idx].HasParamExp || cur[idx].HasDynamic {
					tok = cur[idx].StaticPrefix
				}
				if !isEnvAssignment(tok) {
					break
				}
				if eq := strings.IndexByte(tok, '='); eq > 0 && isConfigInjectEnvVarName(tok[:eq]) {
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 sudo 注入 %s 环境变量配置（可覆盖 wget/curl 安全策略），需人工审批", tok[:eq]),
						matched: l3.FormatCommandSummary(args),
					}, true
				}
				idx++
			}
			cur = cur[idx:]
		default:
			return layer0Block{}, false
		}
	}
	if len(cur) > 0 {
		if !cur[0].HasParamExp && !cur[0].HasDynamic && isLayer0WrapperCommand(path.Base(cur[0].Literal)) {
			return layer0Block{
				code:    BlockCodeAnalysisTruncated,
				reason:  "命令包装器预检嵌套层级超过安全上限，按 fail-closed 禁止自动放行",
				matched: l3.FormatCommandSummary(args),
			}, true
		}
		if isEnvAssignmentWord(cur[0]) {
			return layer0Block{
				code:    BlockCodeAnalysisTruncated,
				reason:  "命令包装器预检后仍残留环境变量赋值前缀，按 fail-closed 禁止自动放行",
				matched: l3.FormatCommandSummary(args),
			}, true
		}
	}
	return layer0Block{}, false
}

func isLayer0WrapperCommand(base string) bool {
	switch base {
	case "env", "sudo", "command", "builtin", "exec", "busybox", "nohup":
		return true
	default:
		return false
	}
}

func isEnvAssignmentWord(w l3.ResolvedWord) bool {
	if w.HasParamExp || w.HasDynamic {
		return isEnvAssignment(w.StaticPrefix)
	}
	return isEnvAssignment(w.Literal)
}

func resolvedWordsEqual(a, b []l3.ResolvedWord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func isEnvAssignment(s string) bool {
	eq := strings.IndexByte(s, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func checkLayer0CommandArgs(args []l3.ResolvedWord, effCWD string) (layer0Block, bool) {
	if len(args) == 0 || args[0].HasParamExp || args[0].HasDynamic {
		return layer0Block{}, false
	}
	base := path.Base(args[0].Literal)

	// 0. Unconditional Layer 0 hard-block on nested shell (-c) and eval
	//    (static or dynamic) so inline scripts can never bypass Layer 0 rules.
	if blk, hit := checkLayer0NestedShellAndEval(base, args); hit {
		return blk, true
	}

	// 1. GTFOBins indirect execution & generic indirect executors.
	if blk, hit := checkLayer0GTFOBins(base, args); hit {
		return blk, true
	}

	// 2. Unified write-target & sensitive credential / privilege escalation /
	//    persistence hard-blocks (CWD-aware, fail-closed on dynamic/unknown-CWD).
	if blk, hit := checkLayer0SensitiveCommandsAndTargets(base, args, effCWD); hit {
		return blk, true
	}

	// 3. Cloud metadata SSRF hard-block and local file exfiltration / disk-write
	//    flags on curl / wget.
	if blk, hit := checkLayer0ExfilFlags(base, args); hit {
		return blk, true
	}

	return layer0Block{}, false
}

func isLayer0ShellBinary(base string) bool {
	switch base {
	case "sh", "bash", "dash", "zsh", "ksh", "ash":
		return true
	default:
		return false
	}
}

// checkLayer0NestedShellAndEval unconditionally hard-blocks `eval` and any
// nested shell invocation carrying `-c` (including combined short flags like
// `-ec`, `-xc`, `-lc`, `-euc` and preceding options such as `--norc -l -c`),
// regardless of whether the inline script argument is static or dynamic.
// L3 catastrophic payloads inside static `sh -c`/`eval` are still promoted to
// RiskLevelL3 first by `l3.Inspect` in Engine.EvaluateForAutoMode.
func checkLayer0NestedShellAndEval(base string, args []l3.ResolvedWord) (layer0Block, bool) {
	summary := l3.FormatCommandSummary(args)
	if base == "eval" {
		return layer0Block{
			code:    BlockCodeNoAutoInlineInterp,
			reason:  "禁止自动放行 eval 内联求值执行，需人工审批",
			matched: summary,
		}, true
	}
	if !isLayer0ShellBinary(base) {
		return layer0Block{}, false
	}

	for i := 1; i < len(args); i++ {
		if args[i].HasParamExp || args[i].HasDynamic {
			// Dynamic option tokens (e.g. `bash "$OPTS" -c '...'`) MUST NOT stop
			// option scanning early; also check any static `-c` prefix on the
			// dynamic token itself before continuing.
			if len(args[i].StaticPrefix) >= 2 && args[i].StaticPrefix[0] == '-' && !strings.HasPrefix(args[i].StaticPrefix, "--") {
				for j := 1; j < len(args[i].StaticPrefix); j++ {
					if args[i].StaticPrefix[j] == 'c' {
						return layer0Block{
							code:    BlockCodeNoAutoInlineInterp,
							reason:  fmt.Sprintf("禁止自动放行嵌套 Shell (%s -c) 内联脚本执行，需人工审批", base),
							matched: summary,
						}, true
					}
					if args[i].StaticPrefix[j] == 'o' || args[i].StaticPrefix[j] == 'O' {
						break
					}
				}
			}
			continue
		}
		tok := args[i].Literal
		if tok == "--" {
			break
		}
		if tok == "-o" || tok == "+o" || tok == "-O" || tok == "+O" || tok == "--rcfile" || tok == "--init-file" {
			i++
			continue
		}
		if strings.HasPrefix(tok, "--") {
			continue
		}
		if len(tok) >= 2 && (tok[0] == '-' || tok[0] == '+') {
			if tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					if tok[j] == 'c' {
						return layer0Block{
							code:    BlockCodeNoAutoInlineInterp,
							reason:  fmt.Sprintf("禁止自动放行嵌套 Shell (%s -c) 内联脚本执行，需人工审批", base),
							matched: summary,
						}, true
					}
					if (tok[j] == 'o' || tok[j] == 'O') && j == len(tok)-1 {
						i++
						break
					}
				}
			} else if tok[len(tok)-1] == 'o' || tok[len(tok)-1] == 'O' {
				i++
			}
			continue
		}
		break
	}
	return layer0Block{}, false
}

func checkLayer0GTFOBins(base string, args []l3.ResolvedWord) (layer0Block, bool) {
	summary := l3.FormatCommandSummary(args)

	switch base {
	case "xargs":
		return layer0Block{
			code:    BlockCodeGTFOBinsFlagBlock,
			reason:  "禁止自动放行 xargs 间接命令执行器，需人工审批",
			matched: summary,
		}, true
	case "make", "gmake":
		return layer0Block{
			code:    BlockCodeGTFOBinsFlagBlock,
			reason:  "禁止自动放行 make 构建/间接命令执行器，需人工审批",
			matched: summary,
		}, true
	case "pm2":
		return layer0Block{
			code:    BlockCodeGTFOBinsFlagBlock,
			reason:  "禁止自动放行 pm2（存在本地脚本解析与间接执行风险），需人工审批",
			matched: summary,
		}, true
	case "nohup":
		return layer0Block{
			code:    BlockCodeGTFOBinsFlagBlock,
			reason:  "禁止自动放行 nohup 后台包装执行器，需人工审批",
			matched: summary,
		}, true
	case "vim", "vi", "nvim":
		return layer0Block{
			code:    BlockCodeGTFOBinsFlagBlock,
			reason:  fmt.Sprintf("禁止自动放行 %s 交互式/脚本编辑器（支持外部命令执行），需人工审批", base),
			matched: summary,
		}, true
	case "watch":
		return layer0Block{
			code:    BlockCodeGTFOBinsFlagBlock,
			reason:  "禁止自动放行 watch 周期性间接命令执行器，需人工审批",
			matched: summary,
		}, true
	case "systemd-run":
		return layer0Block{
			code:    BlockCodeGTFOBinsFlagBlock,
			reason:  "禁止自动放行 systemd-run 瞬态单元间接命令执行器，需人工审批",
			matched: summary,
		}, true

	case "tar":
		for i := 1; i < len(args); i++ {
			w := args[i]
			tok := w.Literal
			if !w.HasParamExp && !w.HasDynamic && tok == "--" {
				break
			}
			if w.HasParamExp || w.HasDynamic {
				return layer0Block{
					code:    BlockCodeGTFOBinsFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 tar 动态展开参数 %q（可能展开为 GTFOBins 逃逸选项），需人工审批", w.Raw),
					matched: summary,
				}, true
			}
			if strings.HasPrefix(tok, "--") {
				flag := tok
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
				}
				if l3.IsLongOptPrefix(flag, "--checkpoint-action") ||
					l3.IsLongOptPrefix(flag, "--to-command") ||
					l3.IsLongOptPrefix(flag, "--use-compress-program") ||
					l3.IsLongOptPrefix(flag, "--rsh-command") {
					return layer0Block{
						code:    BlockCodeGTFOBinsFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 tar 逃逸执行参数 %q（GTFOBins），需人工审批", tok),
						matched: summary,
					}, true
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					if tok[j] == 'I' {
						return layer0Block{
							code:    BlockCodeGTFOBinsFlagBlock,
							reason:  fmt.Sprintf("禁止自动放行 tar 外部压缩程序参数 %q（GTFOBins），需人工审批", tok),
							matched: summary,
						}, true
					}
					if tok[j] == 'f' || tok[j] == 'C' || tok[j] == 'T' || tok[j] == 'X' {
						if j == len(tok)-1 {
							i++
						}
						break
					}
				}
			}
		}

	case "git":
		for i := 1; i < len(args); i++ {
			w := args[i]
			tok := w.Literal
			if !w.HasParamExp && !w.HasDynamic && tok == "--" {
				break
			}
			if w.HasParamExp || w.HasDynamic {
				return layer0Block{
					code:    BlockCodeGTFOBinsFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 git 动态展开参数 %q（可能展开为 GTFOBins 逃逸选项），需人工审批", w.Raw),
					matched: summary,
				}, true
			}
			if strings.HasPrefix(tok, "--") {
				flag := tok
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
				}
				if l3.IsLongOptPrefix(flag, "--upload-pack") ||
					l3.IsLongOptPrefix(flag, "--receive-pack") ||
					l3.IsLongOptPrefix(flag, "--exec-path") ||
					l3.IsLongOptPrefix(flag, "--config-env") {
					return layer0Block{
						code:    BlockCodeGTFOBinsFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 git 逃逸执行参数 %q（GTFOBins），需人工审批", tok),
						matched: summary,
					}, true
				}
				continue
			}
			if tok == "-c" || strings.HasPrefix(tok, "-c") {
				return layer0Block{
					code:    BlockCodeGTFOBinsFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 git 配置注入参数 %q（GTFOBins），需人工审批", tok),
					matched: summary,
				}, true
			}
		}

	case "find":
		for i := 1; i < len(args); i++ {
			w := args[i]
			if w.HasParamExp || w.HasDynamic {
				return layer0Block{
					code:    BlockCodeGTFOBinsFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 find 动态展开参数 %q（可能展开为 -exec/-delete 等危险动作），需人工审批", w.Raw),
					matched: summary,
				}, true
			}
			switch w.Literal {
			case "-exec", "-execdir", "-ok", "-okdir", "-delete":
				return layer0Block{
					code:    BlockCodeGTFOBinsFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 find 危险动作参数 %q（GTFOBins），需人工审批", w.Literal),
					matched: summary,
				}, true
			}
		}

	case "rsync":
		for i := 1; i < len(args); i++ {
			w := args[i]
			tok := w.Literal
			if !w.HasParamExp && !w.HasDynamic && tok == "--" {
				break
			}
			if w.HasParamExp || w.HasDynamic {
				return layer0Block{
					code:    BlockCodeGTFOBinsFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 rsync 动态展开参数 %q（可能展开为 GTFOBins 逃逸选项），需人工审批", w.Raw),
					matched: summary,
				}, true
			}
			if strings.HasPrefix(tok, "--") {
				flag := tok
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
				}
				if l3.IsLongOptPrefix(flag, "--rsh") ||
					l3.IsLongOptPrefix(flag, "--rsync-path") ||
					l3.IsLongOptPrefix(flag, "--inplace") {
					return layer0Block{
						code:    BlockCodeGTFOBinsFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 rsync 高危执行/原地覆写参数 %q（GTFOBins），需人工审批", tok),
						matched: summary,
					}, true
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					if tok[j] == 'e' {
						return layer0Block{
							code:    BlockCodeGTFOBinsFlagBlock,
							reason:  fmt.Sprintf("禁止自动放行 rsync 外部 Shell 参数 %q（GTFOBins），需人工审批", tok),
							matched: summary,
						}, true
					}
				}
			}
		}

	case "ssh", "scp", "sftp":
		for i := 1; i < len(args); i++ {
			w := args[i]
			tok := w.Literal
			if !w.HasParamExp && !w.HasDynamic && tok == "--" {
				break
			}
			if w.HasParamExp || w.HasDynamic {
				return layer0Block{
					code:    BlockCodeGTFOBinsFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 %s 动态展开参数 %q（可能展开为 GTFOBins 逃逸选项），需人工审批", base, w.Raw),
					matched: summary,
				}, true
			}
			if len(tok) < 2 || tok[0] != '-' {
				continue
			}
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				if ch == 'F' {
					return layer0Block{
						code:    BlockCodeGTFOBinsFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 %s 自定义配置文件参数 -F（GTFOBins），需人工审批", base),
						matched: summary,
					}, true
				}
				if (base == "scp" || base == "sftp") && ch == 'S' {
					return layer0Block{
						code:    BlockCodeGTFOBinsFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 %s 自定义加密连接程序参数 -S（GTFOBins），需人工审批", base),
						matched: summary,
					}, true
				}
				if ch == 'o' {
					var optVal string
					if j+1 < len(tok) {
						optVal = tok[j+1:]
					} else if i+1 < len(args) {
						i++
						if args[i].HasParamExp || args[i].HasDynamic {
							return layer0Block{
								code:    BlockCodeGTFOBinsFlagBlock,
								reason:  fmt.Sprintf("禁止自动放行 %s 动态选项 -o %q（GTFOBins），需人工审批", base, args[i].Raw),
								matched: summary,
							}, true
						}
						optVal = args[i].Literal
					}
					if isDangerousSSHConfigOption(optVal) {
						return layer0Block{
							code:    BlockCodeGTFOBinsFlagBlock,
							reason:  fmt.Sprintf("禁止自动放行 %s 危险选项 -o %s（GTFOBins），需人工审批", base, optVal),
							matched: summary,
						}, true
					}
					break
				}
			}
		}

	case "zip":
		for i := 1; i < len(args); i++ {
			w := args[i]
			tok := w.Literal
			if !w.HasParamExp && !w.HasDynamic && tok == "--" {
				break
			}
			if w.HasParamExp || w.HasDynamic {
				return layer0Block{
					code:    BlockCodeGTFOBinsFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 zip 动态展开参数 %q（可能展开为 GTFOBins 逃逸选项），需人工审批", w.Raw),
					matched: summary,
				}, true
			}
			if strings.HasPrefix(tok, "--") {
				flag := tok
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
				}
				if l3.IsLongOptPrefix(flag, "--test") ||
					l3.IsLongOptPrefix(flag, "--unzip-command") {
					return layer0Block{
						code:    BlockCodeGTFOBinsFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 zip 外部命令参数 %q（GTFOBins），需人工审批", tok),
						matched: summary,
					}, true
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				if tok == "-TT" || strings.HasPrefix(tok, "-TT") || strings.ContainsRune(tok[1:], 'T') {
					return layer0Block{
						code:    BlockCodeGTFOBinsFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 zip 测试命令逃逸参数 %q（GTFOBins），需人工审批", tok),
						matched: summary,
					}, true
				}
			}
		}

	case "sort":
		for i := 1; i < len(args); i++ {
			w := args[i]
			tok := w.Literal
			if !w.HasParamExp && !w.HasDynamic && tok == "--" {
				break
			}
			if w.HasParamExp || w.HasDynamic {
				return layer0Block{
					code:    BlockCodeGTFOBinsFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 sort 动态展开参数 %q（可能展开为 GTFOBins 逃逸选项），需人工审批", w.Raw),
					matched: summary,
				}, true
			}
			if strings.HasPrefix(tok, "--") {
				flag := tok
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
				}
				if l3.IsLongOptPrefix(flag, "--compress-program") {
					return layer0Block{
						code:    BlockCodeGTFOBinsFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 sort 外部压缩程序参数 %q（GTFOBins），需人工审批", tok),
						matched: summary,
					}, true
				}
			}
		}

	case "rg":
		for i := 1; i < len(args); i++ {
			w := args[i]
			tok := w.Literal
			if !w.HasParamExp && !w.HasDynamic && tok == "--" {
				break
			}
			if w.HasParamExp || w.HasDynamic {
				return layer0Block{
					code:    BlockCodeGTFOBinsFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 rg 动态展开参数 %q（可能展开为 GTFOBins 逃逸选项），需人工审批", w.Raw),
					matched: summary,
				}, true
			}
			if strings.HasPrefix(tok, "--") {
				flag := tok
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
				}
				if flag == "--pre" || flag == "--hostname-bin" {
					return layer0Block{
						code:    BlockCodeGTFOBinsFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 rg 外部命令执行参数 %q（GTFOBins），需人工审批", tok),
						matched: summary,
					}, true
				}
			}
		}

	case "sed", "gsed", "awk", "gawk", "mawk", "nawk":
		for i := 1; i < len(args); i++ {
			w := args[i]
			if !w.HasParamExp && !w.HasDynamic && w.Literal == "--" {
				break
			}
			if w.HasParamExp || w.HasDynamic {
				return layer0Block{
					code:    BlockCodeGTFOBinsFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 %s 动态展开参数 %q（可能展开为 --in-place/-f/--load 等逃逸选项），需人工审批", base, w.Raw),
					matched: summary,
				}, true
			}
		}
	}

	return layer0Block{}, false
}

func isDangerousSSHConfigOption(val string) bool {
	s := strings.ToLower(strings.TrimSpace(val))
	for _, key := range []string{"proxycommand", "localcommand", "permitlocalcommand"} {
		if s == key ||
			strings.HasPrefix(s, key+"=") ||
			strings.HasPrefix(s, key+" ") ||
			strings.HasPrefix(s, key+"\t") {
			return true
		}
	}
	return false
}

// ============================================================================
// Unified Layer 0 Write-Target Resolver (H-02)
// ============================================================================

type writeTargetKind int

const (
	writeTargetPath       writeTargetKind = iota // Direct file/dir path target
	writeTargetDir                               // Target directory (e.g. cp/mv/ln/install -t, multi-src dest)
	writeTargetArchiveDir                        // Archive extraction dir (tar -C, unzip -d) — ancestors of sensitive paths blocked
)

type writeTarget struct {
	word        l3.ResolvedWord
	kind        writeTargetKind
	sourceNames []l3.ResolvedWord // Source operands whose basenames are joined onto target dir
}

func checkLayer0SensitiveCommandsAndTargets(base string, args []l3.ResolvedWord, effCWD string) (layer0Block, bool) {
	summary := l3.FormatCommandSummary(args)

	// 1. Direct account / privilege / sudoers management tools.
	switch base {
	case "usermod", "useradd", "userdel", "passwd", "chpasswd", "visudo":
		return layer0Block{
			code:    BlockCodeSensitiveTargetBlock,
			reason:  fmt.Sprintf("禁止自动放行账户或提权配置变更命令 %q，需人工审批", base),
			matched: summary,
		}, true
	case "crontab":
		if !isReadOnlyCrontab(args[1:]) {
			return layer0Block{
				code:    BlockCodeSensitiveTargetBlock,
				reason:  "禁止自动放行非只读 crontab 持久化变更（仅允许 crontab -l 查看），需人工审批",
				matched: summary,
			}, true
		}
		return layer0Block{}, false
	}

	// 2. Unified write/delete/permission/archive target collection.
	targets := collectLayer0WriteTargets(base, args)
	for _, wt := range targets {
		if blk, hit := evaluateLayer0WriteTarget(base, wt, effCWD, summary); hit {
			return blk, true
		}
	}

	return layer0Block{}, false
}

func collectLayer0WriteTargets(base string, args []l3.ResolvedWord) []writeTarget {
	wrapPaths := func(words []l3.ResolvedWord, kind writeTargetKind) []writeTarget {
		out := make([]writeTarget, 0, len(words))
		for _, w := range words {
			out = append(out, writeTarget{word: w, kind: kind})
		}
		return out
	}

	switch base {
	case "tee":
		return wrapPaths(collectPositionalArgs(args[1:], nil, nil), writeTargetPath)
	case "touch":
		return wrapPaths(collectPositionalArgs(args[1:], map[byte]bool{'d': true, 'r': true, 't': true}, map[string]bool{"--date": true, "--reference": true, "--time": true}), writeTargetPath)
	case "rm", "unlink", "shred":
		return wrapPaths(collectPositionalArgs(args[1:], map[byte]bool{'n': true, 's': true}, map[string]bool{"--iterations": true, "--size": true, "--random-source": true}), writeTargetPath)
	case "truncate":
		return wrapPaths(collectPositionalArgs(args[1:], map[byte]bool{'r': true, 's': true}, map[string]bool{"--reference": true, "--size": true}), writeTargetPath)
	case "chmod", "chown":
		return wrapPaths(collectChmodChownPaths(base, args[1:]), writeTargetPath)
	case "chattr":
		return wrapPaths(collectChattrPaths(args[1:]), writeTargetPath)
	case "setfacl":
		return wrapPaths(collectPositionalArgs(
			args[1:],
			map[byte]bool{'m': true, 'M': true, 'x': true, 'X': true},
			map[string]bool{"--modify": true, "--modify-file": true, "--remove": true, "--remove-file": true, "--set": true, "--set-file": true, "--restore": true},
		), writeTargetPath)
	case "sed", "gsed":
		if !sedHasInPlaceFlag(args[1:]) {
			return nil
		}
		return wrapPaths(collectSedInPlaceTargetFiles(args[1:]), writeTargetPath)
	case "cp", "install":
		return collectCopyMoveWriteTargets(args[1:], false)
	case "mv", "ln":
		// mv and ln mutate/alias BOTH source and destination paths.
		return collectCopyMoveWriteTargets(args[1:], true)
	case "rsync":
		return collectRsyncWriteTargets(args[1:])
	case "dd":
		var out []writeTarget
		for _, a := range args[1:] {
			if strings.HasPrefix(a.StaticPrefix, "of=") {
				w := a
				w.Literal = strings.TrimPrefix(a.Literal, "of=")
				w.StaticPrefix = strings.TrimPrefix(a.StaticPrefix, "of=")
				out = append(out, writeTarget{word: w, kind: writeTargetPath})
			}
		}
		return out
	case "sort":
		return wrapPaths(collectSortOutputTargets(args[1:]), writeTargetPath)
	case "uniq":
		return wrapPaths(collectUniqOutputTargets(args[1:]), writeTargetPath)
	case "tar":
		return collectTarWriteTargets(args[1:])
	case "find":
		return wrapPaths(collectFindWriteTargets(args[1:]), writeTargetPath)
	case "zip":
		return wrapPaths(collectZipOutputTargets(args[1:]), writeTargetPath)
	case "unzip":
		return collectUnzipDestTargets(args[1:])
	default:
		return nil
	}
}

func evaluateLayer0WriteTarget(base string, wt writeTarget, effCWD string, summary string) (layer0Block, bool) {
	if blk, hit := evaluateLayer0WriteWord(base, wt.word, wt.kind, effCWD, summary); hit {
		return blk, true
	}

	// For directory targets (`-t /etc /tmp/sudoers`, `install -t /etc /tmp/sudoers`,
	// multi-source `cp /tmp/a /tmp/sudoers /etc`), join each source's basename
	// onto the resolved directory and check sensitivity.
	if wt.kind == writeTargetDir && len(wt.sourceNames) > 0 {
		dirResolved, dirUnknown, dirSensitive := resolveTargetPathForCWD(wt.word.Literal, effCWD)
		if dirUnknown || dirSensitive {
			return layer0Block{
				code:    BlockCodeSensitiveTargetBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 写入高危或未知目录目标 %q，需人工审批", base, wt.word.Raw),
				matched: summary,
			}, true
		}
		for _, src := range wt.sourceNames {
			if src.HasParamExp || src.HasDynamic {
				return layer0Block{
					code:    BlockCodeNoAutoDynamicTarget,
					reason:  fmt.Sprintf("禁止自动放行 %s 将动态源 %s 写入目录 %q，需人工审批", base, src.Raw, wt.word.Raw),
					matched: summary,
				}, true
			}
			srcBase := path.Base(strings.TrimRight(strings.TrimSpace(src.Literal), "/"))
			if srcBase == "" || srcBase == "." || srcBase == "/" {
				continue
			}
			joined := strings.TrimRight(dirResolved, "/") + "/" + srcBase
			if isSensitiveTargetPath(joined) {
				return layer0Block{
					code:    BlockCodeSensitiveTargetBlock,
					reason:  fmt.Sprintf("禁止自动放行 %s 拼接目录目标写入敏感系统路径 %q，需人工审批", base, joined),
					matched: summary,
				}, true
			}
		}
	}

	return layer0Block{}, false
}

func evaluateLayer0WriteWord(base string, w l3.ResolvedWord, kind writeTargetKind, effCWD string, summary string) (layer0Block, bool) {
	// 1. Dynamic/unresolvable write target -> Fail-Closed (Layer 0 hard block).
	if w.HasParamExp || w.HasDynamic {
		if w.StaticPrefix != "" && isSensitiveTargetPath(w.StaticPrefix) {
			return layer0Block{
				code:    BlockCodeSensitiveTargetBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 写入敏感动态目标 %q，需人工审批", base, w.Raw),
				matched: summary,
			}, true
		}
		return layer0Block{
			code:    BlockCodeNoAutoDynamicTarget,
			reason:  fmt.Sprintf("禁止自动放行 %s 写入动态/不可静态解析目标 %q，需人工审批", base, w.Raw),
			matched: summary,
		}, true
	}

	raw := strings.TrimSpace(w.Literal)
	if raw == "" {
		return layer0Block{}, false
	}

	// Skip pure /dev/null discard destination for dd/tee/etc.
	if kind == writeTargetPath && raw == "/dev/null" {
		return layer0Block{}, false
	}

	// 2. Check tilde paths (`~/...`, `~user/...`) explicitly (H-02 detail #2).
	if strings.HasPrefix(raw, "~") {
		if isSensitiveTildePath(raw, kind == writeTargetArchiveDir) {
			return layer0Block{
				code:    BlockCodeSensitiveTargetBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 写入敏感家目录/SSH 路径 %q，需人工审批", base, raw),
				matched: summary,
			}, true
		}
		return layer0Block{}, false
	}

	// 3. Relative path resolution against tracked effective CWD.
	//    Unknown/dynamic CWD (`effCWD == ""`) MUST fail closed for write targets.
	if !strings.HasPrefix(raw, "/") {
		if isSensitiveTargetPath(raw) {
			return layer0Block{
				code:    BlockCodeSensitiveTargetBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 修改敏感路径 %q，需人工审批", base, raw),
				matched: summary,
			}, true
		}
		if effCWD == "" {
			return layer0Block{
				code:    BlockCodeSensitiveTargetBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 在未知工作目录下写入相对路径 %q（无法静态排除敏感目录），需人工审批", base, raw),
				matched: summary,
			}, true
		}
		joined := strings.TrimRight(effCWD, "/") + "/" + raw
		norm, unknownBase := l3.NormalizeMagicProcPath(joined)
		if unknownBase {
			return layer0Block{
				code:    BlockCodeSensitiveTargetBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 写入不可静态解析路径 %q，需人工审批", base, joined),
				matched: summary,
			}, true
		}
		if kind == writeTargetArchiveDir {
			if strings.Contains(raw, "..") || isSensitiveArchiveDir(norm) {
				return layer0Block{
					code:    BlockCodeSensitiveTargetBlock,
					reason:  fmt.Sprintf("禁止自动放行 %s 解压至高危目录或敏感路径祖先目录 %q，需人工审批", base, norm),
					matched: summary,
				}, true
			}
			return layer0Block{}, false
		}
		if isSensitiveTargetPath(norm) {
			return layer0Block{
				code:    BlockCodeSensitiveTargetBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 修改/操作敏感凭据或系统持久化路径 %q（解析自 %q），需人工审批", base, norm, raw),
				matched: summary,
			}, true
		}
		return layer0Block{}, false
	}

	// 4. Absolute path normalization and sensitivity check.
	norm, unknownBase := l3.NormalizeMagicProcPath(raw)
	if unknownBase {
		return layer0Block{
			code:    BlockCodeSensitiveTargetBlock,
			reason:  fmt.Sprintf("禁止自动放行 %s 写入高危符号链接路径 %q，需人工审批", base, raw),
			matched: summary,
		}, true
	}
	if kind == writeTargetArchiveDir {
		if strings.Contains(raw, "..") || isSensitiveArchiveDir(norm) {
			return layer0Block{
				code:    BlockCodeSensitiveTargetBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 解压至高危目录或敏感路径祖先目录 %q，需人工审批", base, norm),
				matched: summary,
			}, true
		}
		return layer0Block{}, false
	}
	if isSensitiveTargetPath(norm) {
		return layer0Block{
			code:    BlockCodeSensitiveTargetBlock,
			reason:  fmt.Sprintf("禁止自动放行 %s 修改/操作敏感凭据或系统持久化路径 %q，需人工审批", base, norm),
			matched: summary,
		}, true
	}
	return layer0Block{}, false
}

func resolveTargetPathForCWD(raw, effCWD string) (resolved string, unknown bool, sensitive bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", true, false
	}
	if strings.HasPrefix(s, "~") {
		return s, false, isSensitiveTildePath(s, false)
	}
	if !strings.HasPrefix(s, "/") {
		if effCWD == "" {
			return "", true, isSensitiveTargetPath(s)
		}
		joined := strings.TrimRight(effCWD, "/") + "/" + s
		norm, unk := l3.NormalizeMagicProcPath(joined)
		return norm, unk, isSensitiveTargetPath(norm)
	}
	norm, unk := l3.NormalizeMagicProcPath(s)
	return norm, unk, isSensitiveTargetPath(norm)
}

func isSensitiveTildePath(raw string, isArchiveDir bool) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	// Any `..` traversal from `~` or `~user` can escape into `/etc`, `/root`, etc.
	if strings.Contains(s, "..") {
		return true
	}
	// Extracting an archive directly into `~` or `~root` can overwrite `~/.ssh/authorized_keys`
	// or shell startup files (`.bashrc`/`.profile`).
	if isArchiveDir {
		return true
	}
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		rest := path.Clean(s[idx:])
		if rest == "/.ssh" || strings.HasPrefix(rest, "/.ssh/") ||
			rest == "/.bashrc" || rest == "/.bash_profile" || rest == "/.profile" || rest == "/.zshrc" {
			return true
		}
	}
	return false
}

func isReadOnlyCrontab(args []l3.ResolvedWord) bool {
	if len(args) == 0 {
		return false
	}
	hasList := false
	for i := 0; i < len(args); i++ {
		if args[i].HasParamExp || args[i].HasDynamic || args[i].HasGlob {
			return false
		}
		tok := args[i].Literal
		switch tok {
		case "-l", "--list":
			hasList = true
		case "-u":
			// Allow `crontab -u <user> -l` only when a static user follows.
			if i+1 >= len(args) || args[i+1].HasParamExp || args[i+1].HasDynamic {
				return false
			}
			i++
		default:
			return false
		}
	}
	return hasList
}

func sedHasInPlaceFlag(args []l3.ResolvedWord) bool {
	for i := 0; i < len(args); i++ {
		tok := args[i].Literal
		if !args[i].HasParamExp && !args[i].HasDynamic && tok == "--" {
			break
		}
		if strings.HasPrefix(tok, "--") {
			flag := tok
			if eq := strings.IndexByte(tok, '='); eq >= 0 {
				flag = tok[:eq]
			}
			if l3.IsSedInPlaceLongOpt(flag) {
				return true
			}
			if !strings.ContainsRune(tok, '=') &&
				(l3.IsLongOptPrefix(flag, "--expression") ||
					l3.IsLongOptPrefix(flag, "--file") ||
					l3.IsLongOptPrefixMin(flag, "--line-length", 4)) {
				i++
			}
			continue
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				if ch == 'i' {
					return true
				}
				if ch == 'e' || ch == 'f' || ch == 'l' {
					if j == len(tok)-1 {
						i++
					}
					break
				}
			}
		}
	}
	return false
}

func collectSedInPlaceTargetFiles(args []l3.ResolvedWord) []l3.ResolvedWord {
	hasExplicitScript := false
	var positionals []l3.ResolvedWord
	endOfOpts := false

	for i := 0; i < len(args); i++ {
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
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
					hasEq = true
				}
				if l3.IsLongOptPrefix(flag, "--expression") || l3.IsLongOptPrefix(flag, "--file") {
					hasExplicitScript = true
					if !hasEq {
						i++
					}
					continue
				}
				if !hasEq && l3.IsLongOptPrefixMin(flag, "--line-length", 4) {
					i++
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if ch == 'e' || ch == 'f' {
						hasExplicitScript = true
						if j == len(tok)-1 {
							i++
						}
						break
					}
					if ch == 'i' {
						// Remainder of token is optional backup suffix (e.g. -i.bak).
						break
					}
					if ch == 'l' {
						if j == len(tok)-1 {
							i++
						}
						break
					}
				}
				continue
			}
		}
		positionals = append(positionals, w)
	}

	if hasExplicitScript {
		return positionals
	}
	if len(positionals) >= 2 {
		return positionals[1:]
	}
	return nil
}

func collectChmodChownPaths(base string, args []l3.ResolvedWord) []l3.ResolvedWord {
	hasReference := false
	endOfOpts := false
	var operands []l3.ResolvedWord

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

	for i := 0; i < len(args); i++ {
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
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
					hasEq = true
				}
				if l3.IsLongOptPrefixMin(flag, "--reference", 5) {
					hasReference = true
					if !hasEq {
						i++
					}
					continue
				}
				if base == "chown" && l3.IsLongOptPrefixMin(flag, "--from", 4) {
					if !hasEq {
						i++
					}
					continue
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				if base == "chmod" {
					if isChmodShortFlagCluster(tok) {
						continue
					}
					// Symbolic mode operand starting with '-' (e.g. -x): falls through as operand.
				} else {
					continue
				}
			}
		}
		operands = append(operands, w)
	}

	if hasReference {
		return operands
	}
	if len(operands) >= 2 {
		return operands[1:]
	}
	return nil
}

func collectPositionalArgs(args []l3.ResolvedWord, shortVal map[byte]bool, longVal map[string]bool) []l3.ResolvedWord {
	var out []l3.ResolvedWord
	endOfOpts := false
	for i := 0; i < len(args); i++ {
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
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
					hasEq = true
				}
				if !hasEq && l3.MatchesLongValFlag(flag, longVal) {
					i++
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					if shortVal[tok[j]] {
						if j == len(tok)-1 {
							i++
						}
						break
					}
				}
				continue
			}
		}
		out = append(out, w)
	}
	return out
}

func collectChattrPaths(args []l3.ResolvedWord) []l3.ResolvedWord {
	var out []l3.ResolvedWord
	endOfOpts := false
	for i := 0; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
		if !endOfOpts && !w.HasParamExp && !w.HasDynamic {
			if tok == "--" {
				endOfOpts = true
				continue
			}
			if tok == "-v" || tok == "-p" {
				i++
				continue
			}
			if len(tok) >= 2 && (tok[0] == '-' || tok[0] == '+' || tok[0] == '=') {
				continue
			}
		}
		out = append(out, w)
	}
	return out
}

// collectCopyMoveWriteTargets parses cp/mv/ln/install targets, capturing:
//   - `-t` / `--target-directory` (including dynamic `-t "$DIR"` and attached `-t/etc`),
//     binding all positional sources for basename joining;
//   - default destination (last positional), also binding source basenames when joining;
//   - when includeSources is true (`mv`, `ln`), ALL source operands as sensitive-path targets too.
func collectCopyMoveWriteTargets(args []l3.ResolvedWord, includeSources bool) []writeTarget {
	var (
		explicitTargets []l3.ResolvedWord
		positionals     []l3.ResolvedWord
		endOfOpts       bool
	)
	valShort := map[byte]bool{'S': true, 'g': true, 'm': true, 'o': true, 'Z': true}
	valLong := map[string]bool{
		"--suffix": true, "--backup": true, "--mode": true, "--owner": true,
		"--group": true, "--context": true, "--preserve": true, "--no-preserve": true,
		"--reflink": true, "--sparse": true, "--strip-program": true,
	}

	for i := 0; i < len(args); i++ {
		w := args[i]
		tok := w.Literal

		// Catch attached `--target-directory=<val>` or `-t<val>` even when <val> is dynamic.
		if !endOfOpts && strings.HasPrefix(w.StaticPrefix, "-") {
			if eq := strings.IndexByte(w.StaticPrefix, '='); eq > 0 && l3.IsLongOptPrefixMin(w.StaticPrefix[:eq], "--target-directory", 4) {
				tw := l3.ResolvedWord{
					Literal:      strings.TrimPrefix(w.Literal, w.StaticPrefix[:eq+1]),
					StaticPrefix: w.StaticPrefix[eq+1:],
					ScriptText:   strings.TrimPrefix(w.ScriptText, w.StaticPrefix[:eq+1]),
					Raw:          w.Raw,
					HasParamExp:  w.HasParamExp,
					HasDynamic:   w.HasDynamic,
				}
				explicitTargets = append(explicitTargets, tw)
				continue
			}
			if !strings.HasPrefix(w.StaticPrefix, "--") && len(w.StaticPrefix) >= 2 {
				handledT := false
				for j := 1; j < len(w.StaticPrefix); j++ {
					if w.StaticPrefix[j] == 't' {
						if j+1 < len(w.StaticPrefix) || w.HasParamExp || w.HasDynamic {
							litVal := ""
							if j+1 < len(w.Literal) {
								litVal = w.Literal[j+1:]
							}
							tw := l3.ResolvedWord{
								Literal:      litVal,
								StaticPrefix: w.StaticPrefix[j+1:],
								Raw:          w.Raw,
								HasParamExp:  w.HasParamExp,
								HasDynamic:   w.HasDynamic,
							}
							explicitTargets = append(explicitTargets, tw)
							handledT = true
						}
						break
					}
					if valShort[w.StaticPrefix[j]] {
						break
					}
				}
				if handledT {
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
				if l3.IsLongOptPrefixMin(flag, "--target-directory", 4) {
					if hasEq {
						tw := w
						tw.Literal = eqVal
						tw.StaticPrefix = eqVal
						explicitTargets = append(explicitTargets, tw)
					} else if i+1 < len(args) {
						i++
						explicitTargets = append(explicitTargets, args[i])
					}
					continue
				}
				if !hasEq && l3.MatchesLongValFlag(flag, valLong) {
					i++
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if ch == 't' {
						if j+1 < len(tok) {
							tw := w
							tw.Literal = tok[j+1:]
							tw.StaticPrefix = tok[j+1:]
							explicitTargets = append(explicitTargets, tw)
						} else if i+1 < len(args) {
							i++
							explicitTargets = append(explicitTargets, args[i])
						}
						break
					}
					if valShort[ch] {
						if j == len(tok)-1 {
							i++
						}
						break
					}
				}
				continue
			}
		}
		positionals = append(positionals, w)
	}

	var out []writeTarget
	if len(explicitTargets) > 0 {
		for _, dir := range explicitTargets {
			out = append(out, writeTarget{
				word:        dir,
				kind:        writeTargetDir,
				sourceNames: positionals,
			})
		}
		if includeSources {
			for _, src := range positionals {
				out = append(out, writeTarget{word: src, kind: writeTargetPath})
			}
		}
		return out
	}

	if len(positionals) >= 2 {
		srcs := positionals[:len(positionals)-1]
		dst := positionals[len(positionals)-1]
		out = append(out, writeTarget{
			word:        dst,
			kind:        writeTargetDir,
			sourceNames: srcs,
		})
		if includeSources {
			for _, src := range srcs {
				out = append(out, writeTarget{word: src, kind: writeTargetPath})
			}
		}
		return out
	}

	for _, p := range positionals {
		out = append(out, writeTarget{word: p, kind: writeTargetPath})
	}
	return out
}

func collectRsyncWriteTargets(args []l3.ResolvedWord) []writeTarget {
	shortVal := map[byte]bool{'e': true, 'T': true, 'f': true, 'B': true, 'M': true}
	longVal := map[string]bool{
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

	isWriteOpt := func(flag string) bool {
		return l3.IsLongOptPrefixMin(flag, "--backup-dir", 8) ||
			l3.IsLongOptPrefixMin(flag, "--temp-dir", 6) ||
			l3.IsLongOptPrefixMin(flag, "--log-file", 6) ||
			l3.IsLongOptPrefixMin(flag, "--write-batch", 8) ||
			l3.IsLongOptPrefixMin(flag, "--only-write-batch", 8)
	}

	var (
		out         []writeTarget
		positionals []l3.ResolvedWord
		endOfOpts   bool
	)

	for i := 0; i < len(args); i++ {
		w := args[i]
		tok := w.Literal

		if !endOfOpts && strings.HasPrefix(w.StaticPrefix, "--") {
			if eq := strings.IndexByte(w.StaticPrefix, '='); eq > 0 && isWriteOpt(w.StaticPrefix[:eq]) {
				tw := l3.ResolvedWord{
					Literal:      strings.TrimPrefix(w.Literal, w.StaticPrefix[:eq+1]),
					StaticPrefix: w.StaticPrefix[eq+1:],
					Raw:          w.Raw,
					HasParamExp:  w.HasParamExp,
					HasDynamic:   w.HasDynamic,
				}
				out = append(out, writeTarget{word: tw, kind: writeTargetPath})
				continue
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
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
					hasEq = true
				}
				if !hasEq && isWriteOpt(flag) {
					if i+1 < len(args) {
						i++
						out = append(out, writeTarget{word: args[i], kind: writeTargetPath})
					}
					continue
				}
				if !hasEq && l3.MatchesLongValFlag(flag, longVal) {
					i++
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					if shortVal[tok[j]] {
						if j == len(tok)-1 {
							i++
						}
						break
					}
				}
				continue
			}
		}
		positionals = append(positionals, w)
	}

	if len(positionals) >= 2 {
		srcs := positionals[:len(positionals)-1]
		dst := positionals[len(positionals)-1]
		// Skip remote `host:path` / `rsync://` destinations (local path checks only;
		// dynamic remote/local destinations still fail closed).
		if dst.HasParamExp || dst.HasDynamic || !isRsyncRemoteSpec(dst.Literal) {
			out = append(out, writeTarget{
				word:        dst,
				kind:        writeTargetDir,
				sourceNames: srcs,
			})
		}
	}
	return out
}

func isRsyncRemoteSpec(s string) bool {
	if strings.HasPrefix(strings.ToLower(s), "rsync://") {
		return true
	}
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return false
	}
	slash := strings.IndexByte(s, '/')
	return slash < 0 || colon < slash
}

func collectSortOutputTargets(args []l3.ResolvedWord) []l3.ResolvedWord {
	var out []l3.ResolvedWord
	for i := 0; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
		if !w.HasParamExp && !w.HasDynamic && tok == "--" {
			break
		}
		if strings.HasPrefix(w.StaticPrefix, "--") {
			if eq := strings.IndexByte(w.StaticPrefix, '='); eq > 0 && l3.IsLongOptPrefix(w.StaticPrefix[:eq], "--output") {
				tw := l3.ResolvedWord{
					Literal:      strings.TrimPrefix(w.Literal, w.StaticPrefix[:eq+1]),
					StaticPrefix: w.StaticPrefix[eq+1:],
					Raw:          w.Raw,
					HasParamExp:  w.HasParamExp,
					HasDynamic:   w.HasDynamic,
				}
				out = append(out, tw)
				continue
			}
		}
		if !w.HasParamExp && !w.HasDynamic && strings.HasPrefix(tok, "--") {
			flag := tok
			hasEq := false
			eqVal := ""
			if eq := strings.IndexByte(tok, '='); eq >= 0 {
				flag = tok[:eq]
				hasEq = true
				eqVal = tok[eq+1:]
			}
			if l3.IsLongOptPrefix(flag, "--output") {
				if hasEq {
					tw := w
					tw.Literal = eqVal
					tw.StaticPrefix = eqVal
					out = append(out, tw)
				} else if i+1 < len(args) {
					i++
					out = append(out, args[i])
				}
			}
			continue
		}
		if len(w.StaticPrefix) >= 2 && w.StaticPrefix[0] == '-' && !strings.HasPrefix(w.StaticPrefix, "--") {
			for j := 1; j < len(w.StaticPrefix); j++ {
				if w.StaticPrefix[j] == 'o' {
					if j+1 < len(w.StaticPrefix) || w.HasParamExp || w.HasDynamic {
						litVal := ""
						if j+1 < len(w.Literal) {
							litVal = w.Literal[j+1:]
						}
						out = append(out, l3.ResolvedWord{
							Literal:      litVal,
							StaticPrefix: w.StaticPrefix[j+1:],
							Raw:          w.Raw,
							HasParamExp:  w.HasParamExp,
							HasDynamic:   w.HasDynamic,
						})
					} else if i+1 < len(args) {
						i++
						out = append(out, args[i])
					}
					break
				}
			}
		}
	}
	return out
}

func collectUniqOutputTargets(args []l3.ResolvedWord) []l3.ResolvedWord {
	positionals := collectPositionalArgs(
		args,
		map[byte]bool{'f': true, 's': true, 'w': true},
		map[string]bool{"--skip-fields": true, "--skip-chars": true, "--check-chars": true},
	)
	if len(positionals) >= 2 {
		return positionals[1:]
	}
	return nil
}

func collectTarWriteTargets(args []l3.ResolvedWord) []writeTarget {
	var (
		out         []writeTarget
		isWriteMode bool
		archiveFile *l3.ResolvedWord
		endOfOpts   bool
	)

	for i := 0; i < len(args); i++ {
		w := args[i]
		tok := w.Literal

		// Catch attached `--directory=<val>` or `--file=<val>` (including dynamic <val>).
		if !endOfOpts && strings.HasPrefix(w.StaticPrefix, "--") {
			if eq := strings.IndexByte(w.StaticPrefix, '='); eq > 0 {
				flag := w.StaticPrefix[:eq]
				tw := l3.ResolvedWord{
					Literal:      strings.TrimPrefix(w.Literal, w.StaticPrefix[:eq+1]),
					StaticPrefix: w.StaticPrefix[eq+1:],
					Raw:          w.Raw,
					HasParamExp:  w.HasParamExp,
					HasDynamic:   w.HasDynamic,
				}
				if l3.IsLongOptPrefixMin(flag, "--directory", 5) {
					out = append(out, writeTarget{word: tw, kind: writeTargetArchiveDir})
					continue
				}
				if l3.IsLongOptPrefixMin(flag, "--file", 4) {
					archiveFile = &tw
					continue
				}
			}
		}

		// Catch attached `-C<val>` even when dynamic.
		if !endOfOpts && len(w.StaticPrefix) >= 2 && w.StaticPrefix[0] == '-' && !strings.HasPrefix(w.StaticPrefix, "--") {
			handledC := false
			for j := 1; j < len(w.StaticPrefix); j++ {
				ch := w.StaticPrefix[j]
				if ch == 'c' || ch == 'r' || ch == 'u' {
					isWriteMode = true
				}
				if ch == 'C' {
					if j+1 < len(w.StaticPrefix) || w.HasParamExp || w.HasDynamic {
						litVal := ""
						if j+1 < len(w.Literal) {
							litVal = w.Literal[j+1:]
						}
						tw := l3.ResolvedWord{
							Literal:      litVal,
							StaticPrefix: w.StaticPrefix[j+1:],
							Raw:          w.Raw,
							HasParamExp:  w.HasParamExp,
							HasDynamic:   w.HasDynamic,
						}
						out = append(out, writeTarget{word: tw, kind: writeTargetArchiveDir})
						handledC = true
					}
					break
				}
				if ch == 'f' {
					if j+1 < len(w.StaticPrefix) || w.HasParamExp || w.HasDynamic {
						litVal := ""
						if j+1 < len(w.Literal) {
							litVal = w.Literal[j+1:]
						}
						tw := l3.ResolvedWord{
							Literal:      litVal,
							StaticPrefix: w.StaticPrefix[j+1:],
							Raw:          w.Raw,
							HasParamExp:  w.HasParamExp,
							HasDynamic:   w.HasDynamic,
						}
						archiveFile = &tw
						handledC = true
					}
					break
				}
			}
			if handledC {
				continue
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
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
					hasEq = true
				}
				if l3.IsLongOptPrefixMin(flag, "--create", 5) ||
					l3.IsLongOptPrefixMin(flag, "--append", 5) ||
					l3.IsLongOptPrefixMin(flag, "--update", 5) {
					isWriteMode = true
					continue
				}
				if !hasEq && l3.IsLongOptPrefixMin(flag, "--directory", 5) {
					if i+1 < len(args) {
						i++
						out = append(out, writeTarget{word: args[i], kind: writeTargetArchiveDir})
					}
					continue
				}
				if !hasEq && l3.IsLongOptPrefixMin(flag, "--file", 4) {
					if i+1 < len(args) {
						i++
						cp := args[i]
						archiveFile = &cp
					}
					continue
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if ch == 'c' || ch == 'r' || ch == 'u' {
						isWriteMode = true
					}
					if ch == 'C' {
						if j == len(tok)-1 && i+1 < len(args) {
							i++
							out = append(out, writeTarget{word: args[i], kind: writeTargetArchiveDir})
						}
						break
					}
					if ch == 'f' {
						if j == len(tok)-1 && i+1 < len(args) {
							i++
							cp := args[i]
							archiveFile = &cp
						}
						break
					}
				}
				continue
			}
			// Traditional BSD-style first arg without leading '-' (e.g. `tar cf /etc/sudoers ...`).
			if i == 0 && !strings.ContainsRune(tok, '/') {
				if strings.ContainsAny(tok, "cru") {
					isWriteMode = true
				}
				if strings.ContainsRune(tok, 'f') && i+1 < len(args) {
					i++
					cp := args[i]
					archiveFile = &cp
				}
				continue
			}
		}
	}

	if isWriteMode && archiveFile != nil && archiveFile.Literal != "-" {
		out = append(out, writeTarget{word: *archiveFile, kind: writeTargetPath})
	}
	return out
}

func collectFindWriteTargets(args []l3.ResolvedWord) []l3.ResolvedWord {
	var out []l3.ResolvedWord
	for i := 0; i < len(args); i++ {
		tok := args[i].Literal
		switch tok {
		case "-fprint", "-fprint0", "-fls":
			if i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
		case "-fprintf":
			if i+1 < len(args) {
				i++
				out = append(out, args[i])
				if i+1 < len(args) {
					i++ // skip format argument
				}
			}
		}
	}
	return out
}

func collectZipOutputTargets(args []l3.ResolvedWord) []l3.ResolvedWord {
	positionals := collectPositionalArgs(
		args,
		map[byte]bool{'b': true, 'n': true, 't': true, 'x': true, 'i': true, 'P': true},
		map[string]bool{"--temp-path": true, "--suffixes": true, "--exclude": true, "--include": true, "--password": true},
	)
	if len(positionals) >= 1 && positionals[0].Literal != "-" {
		return []l3.ResolvedWord{positionals[0]}
	}
	return nil
}

func collectUnzipDestTargets(args []l3.ResolvedWord) []writeTarget {
	var out []writeTarget
	for i := 0; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
		if !w.HasParamExp && !w.HasDynamic && tok == "--" {
			break
		}
		if len(w.StaticPrefix) >= 2 && w.StaticPrefix[0] == '-' && !strings.HasPrefix(w.StaticPrefix, "--") {
			if w.StaticPrefix == "-d" && !w.HasParamExp && !w.HasDynamic {
				if i+1 < len(args) {
					i++
					out = append(out, writeTarget{word: args[i], kind: writeTargetArchiveDir})
				}
				continue
			}
			if strings.HasPrefix(w.StaticPrefix, "-d") && (len(w.StaticPrefix) > 2 || w.HasParamExp || w.HasDynamic) {
				litVal := ""
				if len(w.Literal) > 2 {
					litVal = w.Literal[2:]
				}
				out = append(out, writeTarget{
					word: l3.ResolvedWord{
						Literal:      litVal,
						StaticPrefix: w.StaticPrefix[2:],
						Raw:          w.Raw,
						HasParamExp:  w.HasParamExp,
						HasDynamic:   w.HasDynamic,
					},
					kind: writeTargetArchiveDir,
				})
				continue
			}
		}
	}
	return out
}

// isSensitiveArchiveDir reports whether extracting an opaque archive into dir
// (e.g. `tar -xf evil.tar -C /etc`, `unzip evil.zip -d /etc`) could overwrite
// any sensitive credential/persistence file or directory.
func isSensitiveArchiveDir(norm string) bool {
	if isSensitiveTargetPath(norm) {
		return true
	}
	switch norm {
	case "/", "/etc", "/root", "/var", "/var/spool", "/lib", "/lib/systemd",
		"/usr", "/usr/lib", "/usr/lib/systemd", "/boot", "/dev", "/proc", "/sys":
		return true
	}
	return false
}

// isSensitiveTargetPath reports whether raw matches any credential, privilege,
// SSH, cron, systemd, PAM, loader, boot, or device target path.
func isSensitiveTargetPath(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}

	// Normalize tilde / relative SSH targets before POSIX path.Clean.
	if s == "~/.ssh" || strings.HasPrefix(s, "~/.ssh/") ||
		s == ".ssh" || strings.HasPrefix(s, ".ssh/") ||
		strings.Contains(s, "/.ssh/") || strings.HasSuffix(s, "/.ssh") {
		return true
	}
	if strings.HasPrefix(s, "~") {
		return isSensitiveTildePath(s, false)
	}

	var norm string
	if strings.HasPrefix(s, "/") {
		cleaned, unknownBase := l3.NormalizeMagicProcPath(s)
		if unknownBase {
			return true
		}
		norm = cleaned
	} else {
		norm = path.Clean(s)
	}

	if norm == ".ssh" || strings.HasPrefix(norm, ".ssh/") ||
		strings.Contains(norm, "/.ssh/") || strings.HasSuffix(norm, "/.ssh") {
		return true
	}

	// Exact or directory-prefix sensitive system targets.
	sensitivePrefixes := []string{
		"/etc/sudoers",
		"/etc/sudoers.d",
		"/etc/passwd",
		"/etc/shadow",
		"/etc/gshadow",
		"/etc/ssh",
		"/root/.ssh",
		"/var/spool/cron",
		"/etc/systemd/system",
		"/lib/systemd/system",
		"/usr/lib/systemd/system",
		"/etc/ld.so.preload",
		"/etc/pam.d",
		"/boot",
		"/dev",
	}
	for _, pref := range sensitivePrefixes {
		if norm == pref || strings.HasPrefix(norm, pref+"/") {
			return true
		}
	}

	// /etc/cron covers /etc/crontab, /etc/cron.d/*, /etc/cron.daily/*, /etc/cron.allow, etc.
	if norm == "/etc/cron" ||
		norm == "/etc/crontab" ||
		strings.HasPrefix(norm, "/etc/cron.") ||
		strings.HasPrefix(norm, "/etc/cron/") {
		return true
	}

	return false
}

// ============================================================================
// Layer 0 Cloud Metadata SSRF Hard-Block (H-04) & Exfil/Write Flags (H-02/H-03)
// ============================================================================

func checkLayer0ExfilFlags(base string, args []l3.ResolvedWord) (layer0Block, bool) {
	summary := l3.FormatCommandSummary(args)

	switch base {
	case "curl":
		if blk, hit := checkLayer0CloudMetadata(base, args[1:], summary); hit {
			return blk, true
		}
		return checkLayer0CurlExfil(args[1:], summary)
	case "wget":
		if blk, hit := checkLayer0CloudMetadata(base, args[1:], summary); hit {
			return blk, true
		}
		return checkLayer0WgetExfil(args[1:], summary)
	default:
		return layer0Block{}, false
	}
}

// checkLayer0CloudMetadata deterministically hard-blocks cloud instance metadata
// SSRF endpoints and headers across both `smart_readonly` and `smart_ops` tiers.
// Uses standard library `net/url` and `net/netip` (`ParseAddr` + `Unmap()`) with
// trailing-dot domain normalization and deterministic parsing.
func checkLayer0CloudMetadata(base string, args []l3.ResolvedWord, summary string) (layer0Block, bool) {
	for i := 0; i < len(args); i++ {
		tok := strings.TrimSpace(args[i].Literal)
		if tok == "" {
			continue
		}

		// 1. Check cloud metadata HTTP header values (inline or separate value token).
		if isCloudMetadataHeader(tok) {
			return layer0Block{
				code:    BlockCodeCloudMetadataBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 携带云元数据访问请求头（SSRF 红线），需人工审批", base),
				matched: summary,
			}, true
		}

		// 2. Check attached flag values (`-H...`, `--header=...`, `--proxy-header=...`,
		//    `--resolve=host:port:ip`, `--connect-to=h1:p1:h2:p2`).
		if strings.HasPrefix(tok, "--") {
			if eq := strings.IndexByte(tok, '='); eq >= 0 {
				flag := tok[:eq]
				val := tok[eq+1:]
				if isCloudMetadataHeader(val) {
					return layer0Block{
						code:    BlockCodeCloudMetadataBlock,
						reason:  fmt.Sprintf("禁止自动放行 %s 携带云元数据访问请求头（SSRF 红线），需人工审批", base),
						matched: summary,
					}, true
				}
				if l3.IsLongOptPrefix(flag, "--resolve") || l3.IsLongOptPrefix(flag, "--connect-to") {
					if hitHost, hit := findCloudMetadataInColonList(val); hit {
						return layer0Block{
							code:    BlockCodeCloudMetadataBlock,
							reason:  fmt.Sprintf("禁止自动放行 %s 通过 %s 指向云元数据地址 %q（SSRF 红线），需人工审批", base, flag, hitHost),
							matched: summary,
						}, true
					}
				}
				if hitHost, hit := extractCloudMetadataHostFromToken(val); hit {
					return layer0Block{
						code:    BlockCodeCloudMetadataBlock,
						reason:  fmt.Sprintf("禁止自动放行 %s 访问云元数据地址 %q（SSRF 红线），需人工审批", base, hitHost),
						matched: summary,
					}, true
				}
			}
			continue
		}

		if strings.HasPrefix(tok, "-H") && len(tok) > 2 {
			if isCloudMetadataHeader(tok[2:]) {
				return layer0Block{
					code:    BlockCodeCloudMetadataBlock,
					reason:  fmt.Sprintf("禁止自动放行 %s 携带云元数据访问请求头（SSRF 红线），需人工审批", base),
					matched: summary,
				}, true
			}
			continue
		}

		// 3. Check `--resolve` / `--connect-to` next token values and general URL/host tokens.
		if hitHost, hit := findCloudMetadataInColonList(tok); hit {
			return layer0Block{
				code:    BlockCodeCloudMetadataBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 访问云元数据地址 %q（SSRF 红线），需人工审批", base, hitHost),
				matched: summary,
			}, true
		}
		if hitHost, hit := extractCloudMetadataHostFromToken(tok); hit {
			return layer0Block{
				code:    BlockCodeCloudMetadataBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 访问云元数据地址 %q（SSRF 红线），需人工审批", base, hitHost),
				matched: summary,
			}, true
		}
	}
	return layer0Block{}, false
}

func isCloudMetadataHeader(val string) bool {
	s := strings.TrimSpace(val)
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(s[:colon]))
	switch name {
	case "metadata-flavor", "metadata", "x-aws-ec2-metadata-token", "x-aws-ec2-metadata-token-ttl-seconds":
		return true
	default:
		return false
	}
}

func findCloudMetadataInColonList(val string) (string, bool) {
	// Handles curl --resolve `host:port:addr[,addr2]` and --connect-to `h1:p1:h2:p2`.
	// Avoid splitting IPv6 literals prematurely by checking bracketed segments first.
	for _, commaPart := range strings.Split(val, ",") {
		p := strings.TrimSpace(commaPart)
		if p == "" {
			continue
		}
		// Extract any bracketed IPv6 literal `[...]` inside the tuple.
		rest := p
		for {
			l := strings.IndexByte(rest, '[')
			if l < 0 {
				break
			}
			r := strings.IndexByte(rest[l+1:], ']')
			if r < 0 {
				break
			}
			inner := rest[l+1 : l+1+r]
			if isCloudMetadataHost(inner) {
				return inner, true
			}
			rest = rest[l+1+r+1:]
		}
		if strings.Contains(p, "://") {
			continue
		}
		parts := strings.Split(p, ":")
		if len(parts) >= 3 {
			for _, seg := range parts {
				if isCloudMetadataHost(seg) {
					return seg, true
				}
			}
		}
	}
	return "", false
}

func extractCloudMetadataHostFromToken(tok string) (string, bool) {
	s := strings.TrimSpace(tok)
	if s == "" || strings.HasPrefix(s, "-") {
		return "", false
	}

	// Direct host/IP check first (handles bare `169.254.169.254` or `metadata.google.internal`).
	if isCloudMetadataHost(strings.Trim(s, "[]")) {
		return s, true
	}

	parseCandidate := s
	if !strings.Contains(parseCandidate, "://") {
		parseCandidate = "http://" + parseCandidate
	}
	u, err := url.Parse(parseCandidate)
	if err != nil {
		return "", false
	}
	host := u.Hostname()
	if host != "" && isCloudMetadataHost(host) {
		return host, true
	}
	return "", false
}

func isCloudMetadataHost(rawHost string) bool {
	h := strings.TrimSpace(rawHost)
	if h == "" {
		return false
	}
	// Strip IPv6 zone identifier if present (e.g. `fd00:ec2::254%eth0`).
	if zoneIdx := strings.IndexByte(h, '%'); zoneIdx >= 0 {
		h = h[:zoneIdx]
	}

	// Domain check with trailing dot normalization (H-04 detail #3).
	normDomain := strings.TrimRight(strings.ToLower(h), ".")
	switch normDomain {
	case "metadata.google.internal", "metadata.goog", "metadata.azure.com",
		"instance-data", "instance-data.ec2.internal":
		return true
	}

	// Standard IPv4 / IPv6 / IPv4-mapped IPv6 check via net/netip + Unmap().
	if addr, err := netip.ParseAddr(h); err == nil {
		return isCloudMetadataAddr(addr.Unmap())
	}

	// Non-standard numeric IPv4 representations accepted by curl/glibc inet_aton
	// (e.g. decimal `2852039166`, hex `0xa9fea9fe`, octal `0251.0376.0251.0376`,
	// shorthand `169.254.43518`).
	if addr, ok := parseLooseIPv4Addr(h); ok {
		return isCloudMetadataAddr(addr)
	}

	return false
}

func isCloudMetadataAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.Is4() {
		b := addr.As4()
		// 169.254.0.0/16 (AWS/GCP/Azure/OpenStack IMDS 169.254.169.254, ECS 169.254.170.2, etc.)
		if b[0] == 169 && b[1] == 254 {
			return true
		}
		// Alibaba Cloud metadata endpoint 100.100.100.200
		if b[0] == 100 && b[1] == 100 && b[2] == 100 && b[3] == 200 {
			return true
		}
		return false
	}
	// AWS EC2 IPv6 IMDS fd00:ec2::254
	ec2V6 := netip.MustParseAddr("fd00:ec2::254")
	return addr == ec2V6
}

// parseLooseIPv4Addr parses inet_aton-style single-integer, 2-part, 3-part, or
// 4-part decimal/octal/hex IPv4 literals via deterministic byte scanning.
func parseLooseIPv4Addr(s string) (netip.Addr, bool) {
	if s == "" || strings.ContainsAny(s, ":/ \t\r\n") {
		return netip.Addr{}, false
	}
	parts := strings.Split(s, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return netip.Addr{}, false
	}
	vals := make([]uint64, len(parts))
	for i, p := range parts {
		if p == "" {
			return netip.Addr{}, false
		}
		v, err := strconv.ParseUint(p, 0, 32)
		if err != nil {
			return netip.Addr{}, false
		}
		vals[i] = v
	}
	var ip uint32
	switch len(vals) {
	case 1:
		ip = uint32(vals[0])
	case 2:
		if vals[0] > 0xff || vals[1] > 0xffffff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1])
	case 3:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xffff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1]<<16 | vals[2])
	case 4:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xff || vals[3] > 0xff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1]<<16 | vals[2]<<8 | vals[3])
	}
	return netip.AddrFrom4([4]byte{
		byte(ip >> 24),
		byte(ip >> 16),
		byte(ip >> 8),
		byte(ip),
	}), true
}

func checkLayer0CurlExfil(args []l3.ResolvedWord, summary string) (layer0Block, bool) {
	// Short flags that take a value (for accurate cluster parsing so a flag's
	// value isn't misinterpreted as another short flag).
	curlValShort := map[byte]bool{
		'A': true, 'b': true, 'c': true, 'C': true, 'd': true, 'D': true,
		'e': true, 'E': true, 'F': true, 'H': true, 'K': true, 'm': true,
		'o': true, 'r': true, 'T': true, 'u': true, 'U': true, 'w': true,
		'x': true, 'X': true, 'Y': true, 'y': true, 'z': true,
	}

	isCurlLocalCookieFile := func(val string) bool {
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return false
		}
		// In curl, `-b @file` or `-b /path/to/file` (without `=`) reads a local file.
		return strings.HasPrefix(trimmed, "@") || !strings.ContainsRune(trimmed, '=')
	}

	hasRedirectFlag := false
	redirectFlagTok := ""

	for i := 0; i < len(args); i++ {
		tok := args[i].Literal
		if !args[i].HasParamExp && !args[i].HasDynamic && tok == "--" {
			break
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

			// 1. Exact legitimate option dispatch FIRST so full benign options
			//    never collide with 3-char prefixes of dangerous options (e.g.
			//    --head vs --header/--hsts, --cookie vs --cookie-jar, --data vs
			//    --data-urlencode/--dump-header).
			if flag == "--head" {
				continue
			}

			if flag == "--cookie" {
				val := eqVal
				if !hasEq && i+1 < len(args) {
					i++
					val = args[i].Literal
				}
				if isCurlLocalCookieFile(val) {
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 curl 通过 %s 读取并外传本地文件，需人工审批", flag),
						matched: summary,
					}, true
				}
				continue
			}

			if flag == "--data" ||
				flag == "--data-binary" ||
				flag == "--data-raw" ||
				flag == "--data-ascii" ||
				flag == "--json" ||
				flag == "--header" ||
				flag == "--proxy-header" {
				val := eqVal
				if !hasEq && i+1 < len(args) {
					i++
					val = args[i].Literal
				}
				if strings.HasPrefix(strings.TrimSpace(val), "@") {
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 curl 通过 %s 读取并外传本地文件（@file），需人工审批", flag),
						matched: summary,
					}, true
				}
				continue
			}

			if flag == "--data-urlencode" {
				val := eqVal
				if !hasEq && i+1 < len(args) {
					i++
					val = args[i].Literal
				}
				// curl --data-urlencode supports both `@file` and `name@file`.
				if strings.ContainsRune(val, '@') {
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  "禁止自动放行 curl --data-urlencode 读取并外传本地文件（含 @），需人工审批",
						matched: summary,
					}, true
				}
				continue
			}

			// 2. Always-blocked upload / disk-write / config / local-file flags
			//    using unified 3+ char GNU long-option prefix matching.
			if l3.IsLongOptPrefix(flag, "--upload-file") ||
				l3.IsLongOptPrefix(flag, "--form-string") ||
				l3.IsLongOptPrefix(flag, "--form") ||
				l3.IsLongOptPrefix(flag, "--output") ||
				l3.IsLongOptPrefix(flag, "--output-dir") ||
				l3.IsLongOptPrefix(flag, "--remote-name-all") ||
				l3.IsLongOptPrefix(flag, "--remote-name") ||
				l3.IsLongOptPrefix(flag, "--config") ||
				l3.IsLongOptPrefix(flag, "--stderr") ||
				l3.IsLongOptPrefix(flag, "--libcurl") ||
				l3.IsLongOptPrefix(flag, "--dump-header") ||
				l3.IsLongOptPrefix(flag, "--cookie-jar") ||
				l3.IsLongOptPrefix(flag, "--trace-ascii") ||
				l3.IsLongOptPrefix(flag, "--trace") ||
				l3.IsLongOptPrefix(flag, "--etag-save") ||
				l3.IsLongOptPrefix(flag, "--hsts") ||
				l3.IsLongOptPrefix(flag, "--alt-svc") ||
				l3.IsLongOptPrefix(flag, "--netrc-file") ||
				l3.IsLongOptPrefix(flag, "--cert") ||
				l3.IsLongOptPrefix(flag, "--key") {
				return layer0Block{
					code:    BlockCodeExfilFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 curl 文件上传、凭据读取或本地写盘参数 %q，需人工审批", tok),
					matched: summary,
				}, true
			}

			// 3. Abbreviated 3+ char prefixes for @file data/header flags.
			if l3.IsLongOptPrefix(flag, "--data-urlencode") {
				val := eqVal
				if !hasEq && i+1 < len(args) {
					i++
					val = args[i].Literal
				}
				if strings.ContainsRune(val, '@') {
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 curl %s 读取并外传本地文件（含 @），需人工审批", flag),
						matched: summary,
					}, true
				}
				continue
			}

			if l3.IsLongOptPrefix(flag, "--data-binary") ||
				l3.IsLongOptPrefix(flag, "--data-raw") ||
				l3.IsLongOptPrefix(flag, "--data-ascii") ||
				l3.IsLongOptPrefix(flag, "--json") ||
				l3.IsLongOptPrefix(flag, "--header") ||
				l3.IsLongOptPrefix(flag, "--proxy-header") {
				val := eqVal
				if !hasEq && i+1 < len(args) {
					i++
					val = args[i].Literal
				}
				if strings.HasPrefix(strings.TrimSpace(val), "@") {
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 curl 通过 %s 读取并外传本地文件（@file），需人工审批", flag),
						matched: summary,
					}, true
				}
				continue
			}

			// 4. R2-05: Redirect-following flags (--location / --location-trusted
			//    and 3+ char prefixes) recorded after exfil/write precedence.
			if l3.IsLongOptPrefix(flag, "--location-trusted") {
				hasRedirectFlag = true
				redirectFlagTok = tok
				continue
			}
			continue
		}

		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				switch ch {
				case 'T', 'F', 'o', 'O', 'K', 'D', 'c', 'E':
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 curl 文件上传、证书读取或本地写盘参数 -%c（来自 %q），需人工审批", ch, tok),
						matched: summary,
					}, true
				case 'L':
					hasRedirectFlag = true
					redirectFlagTok = tok
				case 'b':
					var val string
					if j+1 < len(tok) {
						val = tok[j+1:]
					} else if i+1 < len(args) {
						i++
						val = args[i].Literal
					}
					if isCurlLocalCookieFile(val) {
						return layer0Block{
							code:    BlockCodeExfilFlagBlock,
							reason:  "禁止自动放行 curl 通过 -b 读取并外传本地文件，需人工审批",
							matched: summary,
						}, true
					}
					j = len(tok)
				case 'd', 'H':
					var val string
					if j+1 < len(tok) {
						val = tok[j+1:]
					} else if i+1 < len(args) {
						i++
						val = args[i].Literal
					}
					if strings.HasPrefix(strings.TrimSpace(val), "@") {
						return layer0Block{
							code:    BlockCodeExfilFlagBlock,
							reason:  fmt.Sprintf("禁止自动放行 curl 通过 -%c 读取并外传本地文件（@file），需人工审批", ch),
							matched: summary,
						}, true
					}
					j = len(tok) // consumed value in cluster
				default:
					if curlValShort[ch] {
						if j == len(tok)-1 && i+1 < len(args) {
							i++
						}
						j = len(tok) // rest of cluster is value
					}
				}
			}
		}
	}

	if hasRedirectFlag {
		return layer0Block{
			code:    BlockCodeCloudMetadataBlock,
			reason:  fmt.Sprintf("禁止自动放行 curl 重定向跟随参数 %q（存在 302 跳转至云元数据 SSRF 风险），需人工审批", redirectFlagTok),
			matched: summary,
		}, true
	}

	// R4-01: Fail-Closed on ANY dynamic argument passed to curl (including pure
	// dynamic option words like `"$K"`, `"$C"`, `-$FLAG`, dynamic option values
	// like `-H "$HDR"` / `-d "$DATA"`, and dynamic URLs like `http://"$HOST"/...`,
	// whether before or after `--`).
	for _, w := range args {
		if w.HasParamExp || w.HasDynamic {
			return layer0Block{
				code:    BlockCodeExfilFlagBlock,
				reason:  fmt.Sprintf("禁止自动放行 curl 包含动态展开参数 %q（存在配置覆盖、外传或 SSRF 风险），需人工审批", w.Raw),
				matched: summary,
			}, true
		}
	}

	return layer0Block{}, false
}

func isWgetBlockedLongOpt(flag string) bool {
	return l3.IsLongOptPrefix(flag, "--post-file") ||
		l3.IsLongOptPrefix(flag, "--body-file") ||
		l3.IsLongOptPrefix(flag, "--output-file") ||
		l3.IsLongOptPrefix(flag, "--append-output") ||
		l3.IsLongOptPrefix(flag, "--directory-prefix") ||
		l3.IsLongOptPrefix(flag, "--save-cookies") ||
		l3.IsLongOptPrefix(flag, "--load-cookies") ||
		l3.IsLongOptPrefix(flag, "--warc-file") ||
		l3.IsLongOptPrefix(flag, "--input-file") ||
		l3.IsLongOptPrefix(flag, "--config") ||
		l3.IsLongOptPrefix(flag, "--execute")
}

func checkLayer0WgetExfil(args []l3.ResolvedWord, summary string) (layer0Block, bool) {
	wgetValShort := map[byte]bool{
		'a': true, 'e': true, 'i': true, 'l': true, 'o': true, 'O': true,
		'P': true, 'Q': true, 't': true, 'T': true, 'U': true, 'w': true,
	}

	// R2-05 proactive hardening: wget follows HTTP 302 redirects by default.
	// Asymmetric Fail-Closed tracking: only an exact static `--max-redirect=0`
	// or `--max-redirect 0` enables safe grey-zone entry; any later non-zero,
	// dynamic, or abbreviated `--max-r*` override resets redirectDisabled=false.
	redirectDisabled := false

	for i := 0; i < len(args); i++ {
		w := args[i]
		tok := w.Literal
		if !w.HasParamExp && !w.HasDynamic && tok == "--" {
			break
		}
		if (w.HasParamExp || w.HasDynamic) && strings.HasPrefix(w.StaticPrefix, "--") {
			flag := w.StaticPrefix
			if eq := strings.IndexByte(flag, '='); eq >= 0 {
				flag = flag[:eq]
			}
			if strings.HasPrefix(flag, "--output-d") && l3.IsLongOptPrefix(flag, "--output-document") {
				return layer0Block{
					code:    BlockCodeExfilFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 wget 动态本地写盘参数 %q（仅允许静态输出至标准输出 -），需人工审批", w.Raw),
					matched: summary,
				}, true
			}
			if isWgetBlockedLongOpt(flag) {
				return layer0Block{
					code:    BlockCodeExfilFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 wget 本地文件外传、落盘或配置覆盖参数 %q，需人工审批", w.Raw),
					matched: summary,
				}, true
			}
			if l3.IsLongOptPrefix(flag, "--max-redirect") {
				redirectDisabled = false
			}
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

			// Exact/unambiguous --output-document handled before --output-file 3-char prefix.
			if strings.HasPrefix(flag, "--output-d") && l3.IsLongOptPrefix(flag, "--output-document") {
				val := eqVal
				valDynamic := false
				if !hasEq && i+1 < len(args) {
					i++
					val = args[i].Literal
					valDynamic = args[i].HasParamExp || args[i].HasDynamic
				} else if !hasEq {
					valDynamic = true
				}
				if valDynamic || strings.TrimSpace(val) != "-" {
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 wget 本地写盘参数 %q（仅允许输出至标准输出 -），需人工审批", tok),
						matched: summary,
					}, true
				}
				continue
			}

			// Unified 3+ char GNU getopt_long prefix matching for wget exfil/write/config options.
			// Note: `--no-config` does NOT match `IsLongOptPrefix(flag, "--config")`.
			if isWgetBlockedLongOpt(flag) {
				return layer0Block{
					code:    BlockCodeExfilFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 wget 本地文件外传、落盘或配置覆盖参数 %q，需人工审批", tok),
					matched: summary,
				}, true
			}

			// Asymmetric Fail-Closed --max-redirect=0 validation (last-flag-wins).
			if l3.IsLongOptPrefix(flag, "--max-redirect") {
				val := eqVal
				valDynamic := false
				if !hasEq {
					if i+1 < len(args) {
						i++
						val = args[i].Literal
						valDynamic = args[i].HasParamExp || args[i].HasDynamic
					} else {
						valDynamic = true
					}
				}
				if flag == "--max-redirect" && !valDynamic && strings.TrimSpace(val) == "0" {
					redirectDisabled = true
				} else {
					redirectDisabled = false
				}
				continue
			}
			continue
		}

		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				switch ch {
				case 'e':
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 wget 配置执行覆盖参数 -e（来自 %q），需人工审批", w.Raw),
						matched: summary,
					}, true
				case 'o', 'a', 'P', 'i':
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 wget 本地文件读取或落盘参数 -%c（来自 %q），需人工审批", ch, tok),
						matched: summary,
					}, true
				case 'O':
					var val string
					valDynamic := false
					if j+1 < len(tok) {
						val = tok[j+1:]
						valDynamic = w.HasParamExp || w.HasDynamic
					} else if w.HasParamExp || w.HasDynamic {
						valDynamic = true
					} else if i+1 < len(args) {
						i++
						val = args[i].Literal
						valDynamic = args[i].HasParamExp || args[i].HasDynamic
					}
					if valDynamic || strings.TrimSpace(val) != "-" {
						return layer0Block{
							code:    BlockCodeExfilFlagBlock,
							reason:  fmt.Sprintf("禁止自动放行 wget 本地写盘参数 -O %q（仅允许 -O -），需人工审批", val),
							matched: summary,
						}, true
					}
					j = len(tok)
				default:
					if wgetValShort[ch] {
						if j == len(tok)-1 && !w.HasParamExp && !w.HasDynamic && i+1 < len(args) {
							i++
						}
						j = len(tok)
					}
				}
			}
		}
	}

	if !redirectDisabled {
		return layer0Block{
			code:    BlockCodeCloudMetadataBlock,
			reason:  "禁止自动放行未显式禁用重定向（--max-redirect=0）的 wget 请求（存在默认 302 跳转至云元数据 SSRF 风险），需人工审批",
			matched: summary,
		}, true
	}

	// R4-01: Fail-Closed on ANY dynamic argument passed to wget (including pure
	// dynamic option words like `"$E"`, `"$R"`, `-$FLAG`, dynamic option values,
	// and dynamic URLs like `http://"$HOST"/...`, whether before or after `--`).
	for _, w := range args {
		if w.HasParamExp || w.HasDynamic {
			return layer0Block{
				code:    BlockCodeExfilFlagBlock,
				reason:  fmt.Sprintf("禁止自动放行 wget 包含动态展开参数 %q（存在配置覆盖、外传或重定向绕过风险），需人工审批", w.Raw),
				matched: summary,
			}, true
		}
	}

	return layer0Block{}, false
}
