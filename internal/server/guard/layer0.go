package guard

import (
	"fmt"
	"path"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
	"mvdan.cc/sh/v3/syntax"
)

type layer0Block struct {
	code    string
	reason  string
	matched string
}

// checkLayer0 performs deterministic AST-level hard-blocking checks that MUST
// never reach the Layer 2 LLM reviewer under any auto-mode tier:
//  1. Background / coprocess / disown execution (`&`).
//  2. GTFOBins indirect execution escape flags and generic indirect executors.
//  3. Sensitive credential / privilege escalation / persistence commands & targets.
//  4. Local file exfiltration and arbitrary file-write flags on curl / wget.
func checkLayer0(stmts []*syntax.Stmt) (layer0Block, bool) {
	var (
		blocked layer0Block
		hit     bool
	)

	for _, root := range stmts {
		if hit {
			break
		}
		syntax.Walk(root, func(n syntax.Node) bool {
			if hit || n == nil {
				return false
			}
			switch v := n.(type) {
			case *syntax.Stmt:
				if v.Background || v.Coprocess || v.Disown {
					blocked = layer0Block{
						code:    BlockCodeGTFOBinsFlagBlock,
						reason:  "禁止自动放行后台常驻(&)或协程任务，需人工审批",
						matched: l3.PrintNode(v),
					}
					hit = true
					return false
				}
				for _, r := range v.Redirs {
					if blk, ok := checkLayer0Redirect(r); ok {
						blocked = blk
						hit = true
						return false
					}
				}
			case *syntax.CallExpr:
				if len(v.Args) == 0 {
					return true
				}
				if blk, ok := checkLayer0CallExpr(v); ok {
					blocked = blk
					hit = true
					return false
				}
			}
			return true
		})
	}
	return blocked, hit
}

func checkLayer0Redirect(r *syntax.Redirect) (layer0Block, bool) {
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

	rw := l3.ResolveWord(r.Word)
	if rw.HasParamExp || rw.HasDynamic {
		// Dynamic targets are also caught by l3.RuleNoAutoDynamicTarget;
		// check static prefix defensively in case a sensitive prefix is visible.
		if rw.StaticPrefix != "" && isSensitiveTargetPath(rw.StaticPrefix) {
			return layer0Block{
				code:    BlockCodeSensitiveTargetBlock,
				reason:  fmt.Sprintf("禁止自动放行重定向写入敏感系统路径 %q，需人工审批", rw.Raw),
				matched: l3.PrintNode(r),
			}, true
		}
		return layer0Block{}, false
	}

	// Exempt pure discard redirections to /dev/null: >/dev/null, 1>/dev/null,
	// 2>/dev/null, &>/dev/null (and append/clobber equivalents).
	if isHarmlessDevNullDiscardRedir(r, rw) {
		return layer0Block{}, false
	}

	if isSensitiveTargetPath(rw.Literal) {
		return layer0Block{
			code:    BlockCodeSensitiveTargetBlock,
			reason:  fmt.Sprintf("禁止自动放行重定向写入敏感凭据或系统持久化路径 %q，需人工审批", rw.Literal),
			matched: l3.PrintNode(r),
		}, true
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

func checkLayer0CallExpr(call *syntax.CallExpr) (layer0Block, bool) {
	args := l3.ResolveWords(call.Args)
	if len(args) == 0 {
		return layer0Block{}, false
	}
	if blk, hit := checkLayer0ResolvedCallArgs(args); hit {
		return blk, true
	}

	// Also inspect bounded Bash brace expansions so obfuscations such as
	// `tee /etc/{sudoers,hosts}` or `tar {--checkpoint-action=exec=id,-v}`
	// cannot bypass Layer 0 static argument checks.
	if expanded, hasBrace, trunc := l3.ExpandWordsBraces(call.Args); hasBrace {
		if len(expanded) > 0 {
			if blk, hit := checkLayer0ResolvedCallArgs(expanded); hit {
				return blk, true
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

func checkLayer0ResolvedCallArgs(args []l3.ResolvedWord) (layer0Block, bool) {
	// Pre-unwrap checks: catch wrappers that are themselves Layer 0 blocked
	// (`env -S`, `nohup`) before UnwrapCommandArgs peels or splices them.
	if blk, hit := checkLayer0PreUnwrap(args); hit {
		return blk, true
	}

	// Unwrap known command wrappers (sudo, env, timeout, nice, command, etc.)
	// so wrapped GTFOBins / sensitive writes / exfil flags cannot evade Layer 0.
	// Note: bare `sudo` without Layer 0 inner commands is intentionally NOT
	// hard-blocked here so it can enter the Layer 2 grey zone.
	unwrapped, _, trunc, envSInvalid := l3.UnwrapCommandArgs(args, "")
	if trunc || envSInvalid {
		return layer0Block{
			code:    BlockCodeGTFOBinsFlagBlock,
			reason:  "命令包装器展开超限或 env -S 语法不可静态判定，禁止自动放行",
			matched: l3.FormatCommandSummary(args),
		}, true
	}

	if blk, hit := checkLayer0CommandArgs(unwrapped); hit {
		return blk, true
	}
	return layer0Block{}, false
}

func checkLayer0PreUnwrap(args []l3.ResolvedWord) (layer0Block, bool) {
	if len(args) == 0 || args[0].HasParamExp || args[0].HasDynamic {
		return layer0Block{}, false
	}
	base := path.Base(args[0].Literal)
	switch base {
	case "nohup":
		return layer0Block{
			code:    BlockCodeGTFOBinsFlagBlock,
			reason:  "禁止自动放行 nohup 后台包装执行器，需人工审批",
			matched: l3.FormatCommandSummary(args),
		}, true
	case "env":
		for i := 1; i < len(args); i++ {
			tok := args[i].Literal
			if tok == "--" {
				break
			}
			if tok == "-" || isEnvAssignment(tok) {
				continue
			}
			if !strings.HasPrefix(tok, "-") {
				break
			}
			if strings.HasPrefix(tok, "--") {
				flag := tok
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
				}
				if l3.IsLongOptPrefixMin(flag, "--split-string", 4) {
					return layer0Block{
						code:    BlockCodeGTFOBinsFlagBlock,
						reason:  "禁止自动放行 env -S/--split-string 间接命令执行载体，需人工审批",
						matched: l3.FormatCommandSummary(args),
					}, true
				}
				if !strings.ContainsRune(tok, '=') &&
					(l3.IsLongOptPrefixMin(flag, "--unset", 4) ||
						l3.IsLongOptPrefixMin(flag, "--chdir", 4) ||
						l3.IsLongOptPrefixMin(flag, "--argv0", 4)) {
					i++
				}
				continue
			}
			// Short option cluster on env.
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
						i++
					}
					break
				}
			}
		}
	}
	return layer0Block{}, false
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

func checkLayer0CommandArgs(args []l3.ResolvedWord) (layer0Block, bool) {
	if len(args) == 0 || args[0].HasParamExp || args[0].HasDynamic {
		return layer0Block{}, false
	}
	base := path.Base(args[0].Literal)

	// 1. GTFOBins indirect execution & generic indirect executors.
	if blk, hit := checkLayer0GTFOBins(base, args); hit {
		return blk, true
	}

	// 2. Sensitive credential / privilege escalation / persistence commands & targets.
	if blk, hit := checkLayer0SensitiveCommandsAndTargets(base, args); hit {
		return blk, true
	}

	// 3. Local file exfiltration / arbitrary disk write flags on curl / wget.
	if blk, hit := checkLayer0ExfilFlags(base, args); hit {
		return blk, true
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

	case "tar":
		for i := 1; i < len(args); i++ {
			tok := args[i].Literal
			if tok == "--" {
				break
			}
			if strings.HasPrefix(tok, "--") {
				flag := tok
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
				}
				if l3.IsLongOptPrefixMin(flag, "--checkpoint-action", 12) ||
					l3.IsLongOptPrefixMin(flag, "--to-command", 6) ||
					l3.IsLongOptPrefixMin(flag, "--use-compress-program", 6) ||
					l3.IsLongOptPrefixMin(flag, "--rsh-command", 6) {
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
			tok := args[i].Literal
			if tok == "--" {
				break
			}
			if strings.HasPrefix(tok, "--") {
				flag := tok
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
				}
				if flag == "--upload-pack" || flag == "--receive-pack" || flag == "--exec-path" || flag == "--config-env" {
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
			switch args[i].Literal {
			case "-exec", "-execdir", "-ok", "-okdir", "-delete":
				return layer0Block{
					code:    BlockCodeGTFOBinsFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 find 危险动作参数 %q（GTFOBins），需人工审批", args[i].Literal),
					matched: summary,
				}, true
			}
		}

	case "rsync":
		for i := 1; i < len(args); i++ {
			tok := args[i].Literal
			if tok == "--" {
				break
			}
			if strings.HasPrefix(tok, "--") {
				flag := tok
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
				}
				if flag == "--rsh" || flag == "--rsync-path" {
					return layer0Block{
						code:    BlockCodeGTFOBinsFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 rsync 远程命令逃逸参数 %q（GTFOBins），需人工审批", tok),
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
			tok := args[i].Literal
			if tok == "--" {
				break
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
				if ch == 'o' {
					var optVal string
					if j+1 < len(tok) {
						optVal = tok[j+1:]
					} else if i+1 < len(args) {
						i++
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
			tok := args[i].Literal
			if tok == "--" {
				break
			}
			if strings.HasPrefix(tok, "--") {
				flag := tok
				if eq := strings.IndexByte(tok, '='); eq >= 0 {
					flag = tok[:eq]
				}
				if flag == "--test" || flag == "--unzip-command" {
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

	case "unzip":
		for i := 1; i < len(args); i++ {
			tok := args[i].Literal
			if tok == "--" {
				break
			}
			if tok == "-d" && i+1 < len(args) {
				dest := args[i+1].Literal
				if strings.Contains(dest, "..") || isSensitiveTargetPath(dest) {
					return layer0Block{
						code:    BlockCodeSensitiveTargetBlock,
						reason:  fmt.Sprintf("禁止自动放行 unzip 解压至高危或路径穿越目标 %q，需人工审批", dest),
						matched: summary,
					}, true
				}
				i++
			} else if strings.HasPrefix(tok, "-d") && len(tok) > 2 {
				dest := tok[2:]
				if strings.Contains(dest, "..") || isSensitiveTargetPath(dest) {
					return layer0Block{
						code:    BlockCodeSensitiveTargetBlock,
						reason:  fmt.Sprintf("禁止自动放行 unzip 解压至高危或路径穿越目标 %q，需人工审批", dest),
						matched: summary,
					}, true
				}
			}
		}

	case "sort":
		for i := 1; i < len(args); i++ {
			tok := args[i].Literal
			if tok == "--" {
				break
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
			tok := args[i].Literal
			if tok == "--" {
				break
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

func checkLayer0SensitiveCommandsAndTargets(base string, args []l3.ResolvedWord) (layer0Block, bool) {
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

	// 2. Write / delete / permission / attribute commands targeting sensitive paths.
	var targets []l3.ResolvedWord
	switch base {
	case "tee":
		targets = collectPositionalArgs(args[1:], nil, nil)
	case "rm", "unlink", "shred":
		targets = collectPositionalArgs(args[1:], map[byte]bool{'n': true, 's': true}, map[string]bool{"--iterations": true, "--size": true})
	case "truncate":
		targets = collectPositionalArgs(args[1:], map[byte]bool{'r': true, 's': true}, map[string]bool{"--reference": true, "--size": true})
	case "chmod", "chown":
		targets = collectPositionalArgs(args[1:], nil, map[string]bool{"--reference": true, "--from": true})
	case "chattr":
		// chattr options include +i, -i, =a, -R, -v <ver>, -p <proj>
		targets = collectChattrPaths(args[1:])
	case "setfacl":
		targets = collectPositionalArgs(
			args[1:],
			map[byte]bool{'m': true, 'M': true, 'x': true, 'X': true},
			map[string]bool{"--modify": true, "--modify-file": true, "--remove": true, "--remove-file": true, "--set": true, "--set-file": true, "--restore": true},
		)
	case "sed":
		if !sedHasInPlaceFlag(args[1:]) {
			return layer0Block{}, false
		}
		targets = collectPositionalArgs(args[1:], map[byte]bool{'e': true, 'f': true, 'l': true}, map[string]bool{"--expression": true, "--file": true, "--line-length": true})
	case "cp", "mv", "ln", "install":
		targets = collectCopyMoveTargets(args[1:])
	case "dd":
		for _, a := range args[1:] {
			if strings.HasPrefix(a.StaticPrefix, "of=") {
				w := a
				w.Literal = strings.TrimPrefix(a.Literal, "of=")
				w.StaticPrefix = strings.TrimPrefix(a.StaticPrefix, "of=")
				targets = append(targets, w)
			}
		}
	case "sort":
		targets = collectSortOutputTargets(args[1:])
	default:
		return layer0Block{}, false
	}

	for _, t := range targets {
		cand := t.Literal
		if t.HasParamExp || t.HasDynamic {
			cand = t.StaticPrefix
		}
		if cand != "" && isSensitiveTargetPath(cand) {
			return layer0Block{
				code:    BlockCodeSensitiveTargetBlock,
				reason:  fmt.Sprintf("禁止自动放行 %s 修改/操作敏感凭据或系统持久化路径 %q，需人工审批", base, cand),
				matched: summary,
			}, true
		}
	}

	return layer0Block{}, false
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
		if tok == "--" {
			break
		}
		if strings.HasPrefix(tok, "--") {
			flag := tok
			if eq := strings.IndexByte(tok, '='); eq >= 0 {
				flag = tok[:eq]
			}
			if flag == "--in-place" {
				return true
			}
			if !strings.ContainsRune(tok, '=') && (flag == "--expression" || flag == "--file" || flag == "--line-length") {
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

func collectPositionalArgs(args []l3.ResolvedWord, shortVal map[byte]bool, longVal map[string]bool) []l3.ResolvedWord {
	var out []l3.ResolvedWord
	endOfOpts := false
	for i := 0; i < len(args); i++ {
		tok := args[i].Literal
		if !endOfOpts {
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
				if !hasEq && longVal[flag] {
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
		out = append(out, args[i])
	}
	return out
}

func collectChattrPaths(args []l3.ResolvedWord) []l3.ResolvedWord {
	var out []l3.ResolvedWord
	endOfOpts := false
	for i := 0; i < len(args); i++ {
		tok := args[i].Literal
		if !endOfOpts {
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
		out = append(out, args[i])
	}
	return out
}

func collectCopyMoveTargets(args []l3.ResolvedWord) []l3.ResolvedWord {
	var (
		explicitTargets []l3.ResolvedWord
		positionals     []l3.ResolvedWord
		endOfOpts       bool
	)
	valShort := map[byte]bool{'S': true, 'g': true, 'm': true, 'o': true}
	valLong := map[string]bool{"--suffix": true, "--backup": true, "--mode": true, "--owner": true, "--group": true}

	for i := 0; i < len(args); i++ {
		tok := args[i].Literal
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
				if l3.IsLongOptPrefixMin(flag, "--target-directory", 8) {
					if hasEq {
						w := args[i]
						w.Literal = eqVal
						w.StaticPrefix = eqVal
						explicitTargets = append(explicitTargets, w)
					} else if i+1 < len(args) {
						i++
						explicitTargets = append(explicitTargets, args[i])
					}
					continue
				}
				if !hasEq && valLong[flag] {
					i++
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if ch == 't' {
						if j+1 < len(tok) {
							w := args[i]
							w.Literal = tok[j+1:]
							w.StaticPrefix = tok[j+1:]
							explicitTargets = append(explicitTargets, w)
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
		positionals = append(positionals, args[i])
	}

	if len(explicitTargets) > 0 {
		return explicitTargets
	}
	if len(positionals) >= 2 {
		return []l3.ResolvedWord{positionals[len(positionals)-1]}
	}
	return positionals
}

func collectSortOutputTargets(args []l3.ResolvedWord) []l3.ResolvedWord {
	var out []l3.ResolvedWord
	for i := 0; i < len(args); i++ {
		tok := args[i].Literal
		if tok == "--" {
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
			if l3.IsLongOptPrefix(flag, "--output") {
				if hasEq {
					w := args[i]
					w.Literal = eqVal
					w.StaticPrefix = eqVal
					out = append(out, w)
				} else if i+1 < len(args) {
					i++
					out = append(out, args[i])
				}
			}
			continue
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				if tok[j] == 'o' {
					if j+1 < len(tok) {
						w := args[i]
						w.Literal = tok[j+1:]
						w.StaticPrefix = tok[j+1:]
						out = append(out, w)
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
		if idx := strings.IndexByte(s, '/'); idx >= 0 {
			rest := s[idx:]
			if rest == "/.ssh" || strings.HasPrefix(rest, "/.ssh/") {
				return true
			}
		}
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

func checkLayer0ExfilFlags(base string, args []l3.ResolvedWord) (layer0Block, bool) {
	summary := l3.FormatCommandSummary(args)

	switch base {
	case "curl":
		return checkLayer0CurlExfil(args[1:], summary)
	case "wget":
		return checkLayer0WgetExfil(args[1:], summary)
	default:
		return layer0Block{}, false
	}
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

	for i := 0; i < len(args); i++ {
		tok := args[i].Literal
		if tok == "--" {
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

			switch flag {
			case "--upload-file", "--form", "--form-string",
				"--output", "--remote-name", "--remote-name-all",
				"--config", "--stderr", "--libcurl",
				"--dump-header", "--cookie-jar", "--trace", "--trace-ascii":
				return layer0Block{
					code:    BlockCodeExfilFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 curl 文件上传或本地写盘参数 %q，需人工审批", tok),
					matched: summary,
				}, true

			case "--data", "--data-binary", "--data-raw", "--data-ascii", "--json", "--header":
				val := eqVal
				if !hasEq {
					if i+1 < len(args) {
						i++
						val = args[i].Literal
					}
				}
				if strings.HasPrefix(strings.TrimSpace(val), "@") {
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 curl 通过 %s 读取并外传本地文件（@file），需人工审批", flag),
						matched: summary,
					}, true
				}

			case "--data-urlencode":
				val := eqVal
				if !hasEq {
					if i+1 < len(args) {
						i++
						val = args[i].Literal
					}
				}
				// curl --data-urlencode supports both `@file` and `name@file`.
				if strings.ContainsRune(val, '@') {
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  "禁止自动放行 curl --data-urlencode 读取并外传本地文件（含 @），需人工审批",
						matched: summary,
					}, true
				}
			}
			continue
		}

		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				switch ch {
				case 'T', 'F', 'o', 'O', 'K', 'D', 'c':
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 curl 文件上传或本地写盘参数 -%c（来自 %q），需人工审批", ch, tok),
						matched: summary,
					}, true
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

	return layer0Block{}, false
}

func checkLayer0WgetExfil(args []l3.ResolvedWord, summary string) (layer0Block, bool) {
	wgetValShort := map[byte]bool{
		'a': true, 'i': true, 'l': true, 'o': true, 'O': true, 'P': true,
		'Q': true, 't': true, 'T': true, 'U': true, 'w': true,
	}

	for i := 0; i < len(args); i++ {
		tok := args[i].Literal
		if tok == "--" {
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

			switch flag {
			case "--post-file", "--output-file", "--append-output", "--directory-prefix":
				return layer0Block{
					code:    BlockCodeExfilFlagBlock,
					reason:  fmt.Sprintf("禁止自动放行 wget 本地文件外传或落盘参数 %q，需人工审批", tok),
					matched: summary,
				}, true
			case "--output-document":
				val := eqVal
				if !hasEq {
					if i+1 < len(args) {
						i++
						val = args[i].Literal
					}
				}
				if strings.TrimSpace(val) != "-" {
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 wget 本地写盘参数 %q（仅允许输出至标准输出 -），需人工审批", tok),
						matched: summary,
					}, true
				}
			}
			continue
		}

		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				switch ch {
				case 'o', 'a', 'P':
					return layer0Block{
						code:    BlockCodeExfilFlagBlock,
						reason:  fmt.Sprintf("禁止自动放行 wget 本地落盘参数 -%c（来自 %q），需人工审批", ch, tok),
						matched: summary,
					}, true
				case 'O':
					var val string
					if j+1 < len(tok) {
						val = tok[j+1:]
					} else if i+1 < len(args) {
						i++
						val = args[i].Literal
					}
					if strings.TrimSpace(val) != "-" {
						return layer0Block{
							code:    BlockCodeExfilFlagBlock,
							reason:  fmt.Sprintf("禁止自动放行 wget 本地写盘参数 -O %q（仅允许 -O -），需人工审批", val),
							matched: summary,
						}, true
					}
					j = len(tok)
				default:
					if wgetValShort[ch] {
						if j == len(tok)-1 && i+1 < len(args) {
							i++
						}
						j = len(tok)
					}
				}
			}
		}
	}

	return layer0Block{}, false
}
