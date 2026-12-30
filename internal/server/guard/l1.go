package guard

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
	"mvdan.cc/sh/v3/syntax"
)

type argValidator func(args []l3.ResolvedWord) (ok bool, reason string, blockAuto bool)

// builtinGroupA lists pure read-only diagnostic commands that have no file
// writing or arbitrary command execution flags.
var builtinGroupA = map[string]string{
	"df":         "查看文件系统磁盘空间使用情况",
	"free":       "查看内存与 Swap 使用情况",
	"uptime":     "查看系统运行时间与平均负载",
	"uname":      "查看内核与系统架构信息",
	"ps":         "查看进程列表快照",
	"lsblk":      "查看块设备列表与挂载拓扑",
	"lscpu":      "查看 CPU 硬件架构信息",
	"lsmem":      "查看内存区块范围与联机状态",
	"nproc":      "查看可用处理器核心数",
	"whoami":     "查看当前用户名",
	"id":         "查看当前用户与组 ID",
	"w":          "查看已登录用户及其活动",
	"who":        "查看当前已登录会话",
	"last":       "查看历史登录记录",
	"vmstat":     "查看虚拟内存与系统统计",
	"netstat":    "查看网络连接与端口监听状态",
	"cat":        "输出文件内容至标准输出",
	"head":       "查看文件或流前部内容",
	"grep":       "按模式检索文本行",
	"egrep":      "按扩展模式检索文本行",
	"fgrep":      "按固定字符串检索文本行",
	"ls":         "列出目录内容",
	"stat":       "查看文件或文件系统元信息",
	"wc":         "统计行数、词数或字节数",
	"du":         "统计目录与文件磁盘占用",
	"pwd":        "输出当前工作目录",
	"echo":       "输出文本至标准输出",
	"cut":        "按列或分隔符截取文本",
	"tr":         "转换或压缩标准输入字符",
	"column":     "将文本按列对齐格式化输出",
	"nl":         "为文本行添加行号输出",
	"tac":        "按行逆序输出文本内容",
	"basename":   "提取路径中的文件名部分",
	"dirname":    "提取路径中的目录部分",
	"realpath":   "解析规范化绝对路径",
	"readlink":   "读取符号链接目标路径",
	"md5sum":     "计算文件 MD5 摘要",
	"sha256sum":  "计算文件 SHA-256 摘要",
	"sha1sum":    "计算文件 SHA-1 摘要",
	"dig":        "执行 DNS 记录查询",
	"nslookup":   "查询 DNS 域名解析",
	"host":       "执行简明 DNS 查询",
	"traceroute": "追踪网络路由跳数",
	"tracepath":  "追踪网络路径与 MTU",
	"lsof":       "列出打开的文件与套接字",
}

type builtinValidatorEntry struct {
	description string
	validate    argValidator
}

// builtinGroupB lists multi-purpose commands that are only safe for L1 when
// their subcommands and options pass strict deterministic parameter validation.
var builtinGroupB = map[string]builtinValidatorEntry{
	"systemctl": {
		description: "仅放行只读展示参数与 status / is-active / is-enabled / list-units / list-timers / show / cat 子命令",
		validate:    validateSystemctlL1,
	},
	"docker": {
		description: "仅放行只读全局参数与 ps / inspect / images / logs(禁止-f) / stats(--no-stream) / network(ls|inspect) / volume(ls|inspect)",
		validate:    validateDockerL1,
	},
	"curl": {
		description: "严格参数白名单，仅放行含 -I/--head 的 HTTP(S) 只读探测请求",
		validate:    validateCurlL1,
	},
	"ip": {
		description: "仅放行只读展示选项与 addr/route/link/neigh/rule 的 show/list/get 查询",
		validate:    validateIPL1,
	},
	"top": {
		description: "仅放行批处理非交互模式 -b 且限定次数 -n (1..20)",
		validate:    validateTopL1,
	},
	"ping": {
		description: "仅放行限定次数 -c (1..100) 且禁止洪水模式与过短发包间隔",
		validate:    validatePingL1,
	},
	"ss": {
		description: "禁止断链 (-K/--kill) 与诊断写盘 (-D/--diag)",
		validate:    validateSSL1,
	},
	"journalctl": {
		description: "禁止日志清理、轮转、刷盘与密钥写入参数",
		validate:    validateJournalctlL1,
	},
	"dmesg": {
		description: "禁止清空内核环形缓冲区或修改控制台日志级别",
		validate:    validateDmesgL1,
	},
	"sort": {
		description: "禁止写输出文件 (-o/--output)、指定临时目录 (-T/--temporary-directory) 与外部压缩程序 (--compress-program)",
		validate:    validateSortL1,
	},
	"uniq": {
		description: "仅允许 0 或 1 个位置参数，禁止指定输出文件覆盖写盘",
		validate:    validateUniqL1,
	},
	"file": {
		description: "禁止编译写入 magic 文件 (-C/--compile)",
		validate:    validateFileL1,
	},
	"date": {
		description: "禁止修改系统时间 (-s/--set)",
		validate:    validateDateL1,
	},
	"hostname": {
		description: "仅允许无参数或只读展示选项，禁止修改主机名",
		validate:    validateHostnameL1,
	},
	"hostnamectl": {
		description: "仅允许无子命令或 status 只读查询，禁止修改主机名或远程目标",
		validate:    validateHostnamectlL1,
	},
	"findmnt": {
		description: "仅放行只读挂载表查询参数，禁止 --poll / -p 阻塞监听",
		validate:    validateFindmntL1,
	},
	"iostat": {
		description: "仅放行瞬时快照或有界采样次数 (1..20)，禁止无限阻塞采样",
		validate:    validateIostatL1,
	},
	"mpstat": {
		description: "仅放行瞬时快照或有界采样次数 (1..20)，禁止无限阻塞采样",
		validate:    validateMpstatL1,
	},
	"sar": {
		description: "仅放行只读历史/有界采样 (1..20)，严禁 -o/--output 写文件与无限采样",
		validate:    validateSarL1,
	},
	"tail": {
		description: "仅放行有界尾部读取，严禁 -f/-F/--follow/--retry/--pid 等长期阻塞参数",
		validate:    validateTailL1,
	},
	"rg": {
		description: "严格只读检索参数白名单，严禁 --pre 外部命令执行等高危参数",
		validate:    validateRgL1,
	},
	"jq": {
		description: "严格只读 JSON 查询参数白名单，禁止 env/$ENV 环境变量读取及外部模块/文件变量加载选项",
		validate:    validateJqL1,
	},
}

// forbiddenCustomCommands cannot be added to CustomWhitelist under any
// circumstances because they are destructive, write files, execute arbitrary
// code, or wrap/delegate other commands.
var forbiddenCustomCommands = map[string]bool{
	// L3 destructive tools
	"rm": true, "dd": true, "mkfs": true, "mke2fs": true, "mkswap": true,
	"mkdosfs": true, "mkntfs": true, "fdisk": true, "sfdisk": true,
	"cfdisk": true, "gdisk": true, "sgdisk": true, "cgdisk": true,
	"parted": true, "wipefs": true, "blkdiscard": true,
	"shutdown": true, "reboot": true, "poweroff": true, "halt": true,
	"init": true, "telinit": true, "chmod": true, "chown": true,
	// Generic write / overwrite / download commands
	"tee": true, "cp": true, "mv": true, "truncate": true, "shred": true, "wget": true,
	// Shells, script interpreters, execution wrappers, and network relays
	"sh": true, "bash": true, "dash": true, "zsh": true, "ksh": true, "ash": true, "fish": true,
	"eval": true, "exec": true, "source": true, ".": true,
	"sudo": true, "su": true, "doas": true, "pkexec": true, "env": true,
	"xargs": true, "find": true, "sed": true, "awk": true, "gawk": true, "mawk": true,
	"perl": true, "python": true, "python3": true, "ruby": true,
	"node": true, "nodejs": true, "php": true, "lua": true,
	"nc": true, "ncat": true, "netcat": true, "socat": true,
	"chroot": true, "nsenter": true, "unshare": true,
	"command": true, "builtin": true, "nohup": true, "timeout": true,
	"nice": true, "ionice": true, "stdbuf": true, "setsid": true, "busybox": true,
	"flock": true, "taskset": true, "chrt": true, "su-exec": true, "gosu": true,
}

func isBuiltinL1Command(cmd string) bool {
	if _, ok := builtinGroupA[cmd]; ok {
		return true
	}
	_, ok := builtinGroupB[cmd]
	return ok
}

func builtinL1RuleMetas() []RuleMeta {
	names := make([]string, 0, len(builtinGroupA)+len(builtinGroupB))
	for cmd := range builtinGroupA {
		names = append(names, cmd)
	}
	for cmd := range builtinGroupB {
		names = append(names, cmd)
	}
	sort.Strings(names)

	metas := make([]RuleMeta, 0, len(names))
	for _, cmd := range names {
		desc := builtinGroupA[cmd]
		if entry, ok := builtinGroupB[cmd]; ok {
			desc = entry.description
		}
		metas = append(metas, RuleMeta{
			ID:           "L1_CMD_" + strings.ToUpper(cmd),
			Level:        RiskLevelL1,
			Command:      cmd,
			Description:  desc,
			Configurable: true,
		})
	}
	return metas
}

// policySnapshot is an immutable snapshot of active L1 allowlist settings.
type policySnapshot struct {
	disabledBuiltin map[string]bool
	customAllowed   map[string]bool
}

func newDefaultPolicySnapshot() *policySnapshot {
	return &policySnapshot{
		disabledBuiltin: map[string]bool{},
		customAllowed:   map[string]bool{},
	}
}

func buildPolicySnapshot(cfg Config) (*policySnapshot, error) {
	disabled := make(map[string]bool, len(cfg.DisabledBuiltin))
	for _, raw := range cfg.DisabledBuiltin {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if isBuiltinL1Command(name) {
			disabled[name] = true
		}
	}

	custom := make(map[string]bool, len(cfg.CustomWhitelist))
	for _, raw := range cfg.CustomWhitelist {
		name := strings.TrimSpace(raw)
		if err := validateCustomCommandName(name); err != nil {
			return nil, err
		}
		if isForbiddenCustomCommand(name) {
			return nil, fmt.Errorf("%w: %q", ErrForbiddenCustomCommand, name)
		}
		// Never allow CustomWhitelist to override DisabledBuiltin or bypass
		// built-in strict parameter validators (Group B).
		if isBuiltinL1Command(name) {
			continue
		}
		custom[name] = true
	}

	return &policySnapshot{
		disabledBuiltin: disabled,
		customAllowed:   custom,
	}, nil
}

func validateCustomCommandName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("%w: %q", ErrInvalidCustomCommand, name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == ':'
		if !ok {
			return fmt.Errorf("%w: %q", ErrInvalidCustomCommand, name)
		}
	}
	return nil
}

func isForbiddenCustomCommand(name string) bool {
	if forbiddenCustomCommands[name] {
		return true
	}
	if strings.HasPrefix(name, "mkfs.") {
		return true
	}
	return false
}

// evaluateL1 checks whether the entire parsed AST satisfies the strict
// allowlist-only L1 structural gate and per-command whitelist/parameter rules.
// If any check fails, it returns an L2 Result explaining the exact reason.
func evaluateL1(stmts []*syntax.Stmt, policy *policySnapshot) Result {
	usedCustom := false

	for _, stmt := range stmts {
		res, customHit, ok := checkL1Stmt(stmt, policy)
		if !ok {
			return res
		}
		if customHit {
			usedCustom = true
		}
	}

	if usedCustom {
		return Result{
			Level:  RiskLevelL1,
			RuleID: RuleL1CustomAllowlist,
			Reason: "命中 L1 只读白名单（含用户自定义白名单命令）",
		}
	}
	return Result{
		Level:  RiskLevelL1,
		RuleID: RuleL1BuiltinAllowlist,
		Reason: "全部命令段均命中系统内置 L1 只读白名单且通过结构与参数校验",
	}
}

// maxL1PipeSegments bounds pure L1 read-only pipelines to prevent pathological
// pipe fan-out while preserving compatibility with audited 6-stage builtin Ops
// Skills (e.g. linux-network-connectivity: ss | cut | sort | uniq -c | sort -rn | head).
const maxL1PipeSegments = 8

// isHarmlessStderrToStdoutRedir reports whether r is strictly `2>&1`
// (source fd 2 duplicated onto target fd 1, with no dynamic words or file paths).
func isHarmlessStderrToStdoutRedir(r *syntax.Redirect) bool {
	if r == nil || r.Op != syntax.DplOut || r.N == nil || r.N.Value != "2" || r.Word == nil {
		return false
	}
	w := l3.ResolveWord(r.Word)
	return w.PlainLiteral && w.Literal == "1"
}

func allHarmlessL1Redirs(redirs []*syntax.Redirect) bool {
	for _, r := range redirs {
		if !isHarmlessStderrToStdoutRedir(r) {
			return false
		}
	}
	return true
}

// unwrapSafeNonInteractiveSudo unwraps a single explicit non-interactive sudo
// prefix (`sudo -n ...` or `sudo --non-interactive ...`) without allowing any
// other sudo flags (`-u`, `-E`, `-i`, `-s`, `-C`, `-g`, `-D`, etc.), bare sudo,
// inline env assignments, or nested sudo.
func unwrapSafeNonInteractiveSudo(args []l3.ResolvedWord) (inner []l3.ResolvedWord, ok bool, reason string) {
	if len(args) == 0 || !args[0].PlainLiteral || args[0].Literal != "sudo" {
		return nil, false, ""
	}
	sawNonInteractive := false
	idx := 1
	for idx < len(args) {
		if args[idx].HasGlob || args[idx].HasParamExp || args[idx].HasDynamic {
			return nil, false, "sudo 选项包含通配符或动态展开，降级为 L2 审批"
		}
		tok := args[idx].Literal
		if tok == "--" {
			idx++
			break
		}
		if tok == "-n" || tok == "--non-interactive" {
			sawNonInteractive = true
			idx++
			continue
		}
		if strings.HasPrefix(tok, "-") {
			return nil, false, fmt.Sprintf("sudo 仅允许非交互选项 -n / --non-interactive，禁止选项 %q，降级为 L2 审批", tok)
		}
		break
	}
	if !sawNonInteractive {
		return nil, false, "sudo 必须显式指定非交互开关 -n / --non-interactive，降级为 L2 审批"
	}
	if idx >= len(args) {
		return nil, false, "sudo 缺少内层可执行命令，降级为 L2 审批"
	}
	if isEnvAssignment(args[idx].Literal) {
		return nil, false, "sudo 禁止内联环境变量赋值，降级为 L2 审批"
	}
	if args[idx].Literal == "sudo" {
		return nil, false, "禁止嵌套 sudo 调用，降级为 L2 审批"
	}
	return args[idx:], true, ""
}

// flattenPipeSegments flattens a syntax.Pipe binary tree into ordered pipeline
// stage statements, rejecting unsupported outer flags or non-2>&1 redirections
// on intermediate BinaryCmd nodes.
func flattenPipeSegments(stmt *syntax.Stmt) (segs []*syntax.Stmt, failRes Result, ok bool) {
	if stmt == nil || stmt.Cmd == nil {
		return nil, Result{
			Level:  RiskLevelL2,
			RuleID: RuleL2DisallowedSyntax,
			Reason: "空语句或不支持的 Shell 语法结构，降级为 L2 审批",
		}, false
	}
	if stmt.Background || stmt.Negated || stmt.Coprocess || stmt.Disown {
		return nil, Result{
			Level:          RiskLevelL2,
			RuleID:         RuleL2DisallowedSyntax,
			Reason:         "L1 禁止后台执行(&)、取反(!)或协程语法，降级为 L2 审批",
			MatchedCommand: l3.PrintNode(stmt),
		}, false
	}
	if !allHarmlessL1Redirs(stmt.Redirs) {
		return nil, Result{
			Level:          RiskLevelL2,
			RuleID:         RuleL2Redirection,
			Reason:         "L1 仅允许无害 2>&1 重定向，禁止其他输入/输出重定向语法，降级为 L2 审批",
			MatchedCommand: l3.PrintNode(stmt),
		}, false
	}
	if bin, isBin := stmt.Cmd.(*syntax.BinaryCmd); isBin && bin.Op == syntax.Pipe {
		left, lFail, lOK := flattenPipeSegments(bin.X)
		if !lOK {
			return nil, lFail, false
		}
		right, rFail, rOK := flattenPipeSegments(bin.Y)
		if !rOK {
			return nil, rFail, false
		}
		return append(left, right...), Result{}, true
	}
	return []*syntax.Stmt{stmt}, Result{}, true
}

func checkL1Stmt(stmt *syntax.Stmt, policy *policySnapshot) (failRes Result, usedCustom bool, ok bool) {
	if stmt == nil || stmt.Cmd == nil {
		return Result{
			Level:  RiskLevelL2,
			RuleID: RuleL2DisallowedSyntax,
			Reason: "空语句或不支持的 Shell 语法结构，降级为 L2 审批",
		}, false, false
	}

	if stmt.Background || stmt.Negated || stmt.Coprocess || stmt.Disown {
		return Result{
			Level:          RiskLevelL2,
			RuleID:         RuleL2DisallowedSyntax,
			Reason:         "L1 禁止后台执行(&)、取反(!)或协程语法，降级为 L2 审批",
			MatchedCommand: l3.PrintNode(stmt),
		}, false, false
	}

	if !allHarmlessL1Redirs(stmt.Redirs) {
		return Result{
			Level:          RiskLevelL2,
			RuleID:         RuleL2Redirection,
			Reason:         "L1 仅允许无害 2>&1 重定向，禁止其他输入/输出重定向语法，降级为 L2 审批",
			MatchedCommand: l3.PrintNode(stmt),
		}, false, false
	}

	switch cmd := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		switch cmd.Op {
		case syntax.Pipe:
			segs, pipeFail, pipeOK := flattenPipeSegments(stmt)
			if !pipeOK {
				return pipeFail, false, false
			}
			if len(segs) > maxL1PipeSegments {
				return Result{
					Level:          RiskLevelL2,
					RuleID:         RuleL2DisallowedSyntax,
					Reason:         fmt.Sprintf("L1 只读管道链段数(%d)超过上限(%d)，降级为 L2 审批", len(segs), maxL1PipeSegments),
					MatchedCommand: l3.PrintNode(stmt),
				}, false, false
			}
			anyCustom := false
			for _, seg := range segs {
				segFail, segCustom, segOK := checkL1Stmt(seg, policy)
				if !segOK {
					return segFail, false, false
				}
				if segCustom {
					anyCustom = true
				}
			}
			return Result{}, anyCustom, true
		case syntax.AndStmt, syntax.OrStmt:
			leftFail, leftCustom, leftOK := checkL1Stmt(cmd.X, policy)
			if !leftOK {
				return leftFail, false, false
			}
			rightFail, rightCustom, rightOK := checkL1Stmt(cmd.Y, policy)
			if !rightOK {
				return rightFail, false, false
			}
			return Result{}, leftCustom || rightCustom, true
		default:
			return Result{
				Level:          RiskLevelL2,
				RuleID:         RuleL2DisallowedSyntax,
				Reason:         fmt.Sprintf("L1 禁止运算符 %q（含 stderr 重定向管道），降级为 L2 审批", cmd.Op.String()),
				MatchedCommand: l3.PrintNode(stmt),
			}, false, false
		}

	case *syntax.CallExpr:
		return checkL1CallExpr(cmd, policy)

	default:
		return Result{
			Level:          RiskLevelL2,
			RuleID:         RuleL2DisallowedSyntax,
			Reason:         fmt.Sprintf("L1 禁止子 Shell、代码块、控制流或函数定义等复杂语法（%T），降级为 L2 审批", cmd),
			MatchedCommand: l3.PrintNode(stmt),
		}, false, false
	}
}

func checkL1CallExpr(call *syntax.CallExpr, policy *policySnapshot) (failRes Result, usedCustom bool, ok bool) {
	if len(call.Assigns) > 0 {
		return Result{
			Level:          RiskLevelL2,
			RuleID:         RuleL2EnvAssignment,
			Reason:         "L1 禁止前置环境变量赋值或纯变量赋值语句，降级为 L2 审批",
			MatchedCommand: l3.PrintNode(call),
		}, false, false
	}

	if len(call.Args) == 0 {
		return Result{
			Level:  RiskLevelL2,
			RuleID: RuleL2EmptyCommand,
			Reason: "命令缺少可执行参数，降级为 L2 审批",
		}, false, false
	}

	// Strictly enforce WordPart allowlist on every word.
	for _, w := range call.Args {
		if reason, valid := checkL1WordParts(w); !valid {
			return Result{
				Level:          RiskLevelL2,
				RuleID:         RuleL2DynamicExpansion,
				Reason:         reason,
				MatchedCommand: l3.PrintNode(call),
			}, false, false
		}
	}

	args := l3.ResolveWords(call.Args)

	// Layer 1A: Safe non-interactive `sudo -n` / `sudo --non-interactive` unwrap.
	if args[0].PlainLiteral && args[0].Literal == "sudo" {
		inner, sudoOK, sudoReason := unwrapSafeNonInteractiveSudo(args)
		if !sudoOK {
			return Result{
				Level:          RiskLevelL2,
				RuleID:         RuleL2CommandNotAllowed,
				Reason:         sudoReason,
				MatchedCommand: l3.FormatCommandSummary(args),
			}, false, false
		}
		args = inner
	}

	// L1 command name must be a single unquoted, unescaped literal without '/'.
	cmdWord := args[0]
	if !cmdWord.PlainLiteral || cmdWord.Literal == "" || strings.ContainsRune(cmdWord.Literal, '/') {
		return Result{
			Level:          RiskLevelL2,
			RuleID:         RuleL2CommandNotAllowed,
			Reason:         fmt.Sprintf("L1 要求命令名为无路径、无引号、无转义的纯字面量（实际为 %s），降级为 L2 审批", cmdWord.Raw),
			MatchedCommand: l3.FormatCommandSummary(args),
		}, false, false
	}

	cmdName := cmdWord.Literal

	// Check Group A built-in commands.
	if _, isGroupA := builtinGroupA[cmdName]; isGroupA {
		if policy.disabledBuiltin[cmdName] {
			return Result{
				Level:          RiskLevelL2,
				RuleID:         RuleL2CommandNotAllowed,
				Reason:         fmt.Sprintf("内置只读命令 %q 已被安全策略禁用，降级为 L2 审批", cmdName),
				MatchedCommand: l3.FormatCommandSummary(args),
			}, false, false
		}
		return Result{}, false, true
	}

	// Check Group B built-in commands (strict parameter validators).
	if entry, isGroupB := builtinGroupB[cmdName]; isGroupB {
		if policy.disabledBuiltin[cmdName] {
			return Result{
				Level:          RiskLevelL2,
				RuleID:         RuleL2CommandNotAllowed,
				Reason:         fmt.Sprintf("内置命令 %q 已被安全策略禁用，降级为 L2 审批", cmdName),
				MatchedCommand: l3.FormatCommandSummary(args),
			}, false, false
		}
		if badArg, hasUnsafeGlob := findUnsafeGroupBGlob(args); hasUnsafeGlob {
			return Result{
				Level:              RiskLevelL2,
				RuleID:             RuleL2ArgNotAllowed,
				Reason:             fmt.Sprintf("L1 命令 %q 禁止可能展开为选项或文件读取语法的未引号通配符 %s，降级为 L2 审批", cmdName, badArg.Raw),
				MatchedCommand:     l3.FormatCommandSummary(args),
				AutoApproveBlocked: true,
			}, false, false
		}
		if valid, reason, blockAuto := entry.validate(args); !valid {
			return Result{
				Level:              RiskLevelL2,
				RuleID:             RuleL2ArgNotAllowed,
				Reason:             reason,
				MatchedCommand:     l3.FormatCommandSummary(args),
				AutoApproveBlocked: blockAuto,
			}, false, false
		}
		return Result{}, false, true
	}

	// Check user-configured custom L1 allowlist.
	if policy.customAllowed[cmdName] {
		return Result{}, true, true
	}

	return Result{
		Level:          RiskLevelL2,
		RuleID:         RuleL2CommandNotAllowed,
		Reason:         fmt.Sprintf("命令 %q 未命中 L1 只读白名单，降级为 L2 审批", cmdName),
		MatchedCommand: l3.FormatCommandSummary(args),
	}, false, false
}

// checkL1WordParts enforces the WordPart allowlist: only *syntax.Lit,
// non-ANSI-C *syntax.SglQuoted, or non-locale *syntax.DblQuoted consisting
// solely of *syntax.Lit are permitted in L1.
func checkL1WordParts(w *syntax.Word) (reason string, ok bool) {
	if w == nil {
		return "空命令词节点，降级为 L2 审批", false
	}
	// Expand any valid Bash brace expressions (e.g. `{a,b}`, `{1..1000000}`)
	// on a shallow copy so the live AST node is never mutated (preventing
	// upstream syntax.Printer panics on empty brace alternatives like `{a,}`).
	cp := l3.SplitBracesCopy(w)
	for _, part := range cp.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			// Allowed literal token.
		case *syntax.SglQuoted:
			if p.Dollar {
				return "L1 禁止 ANSI-C 转义引号 $'...'，降级为 L2 审批", false
			}
		case *syntax.DblQuoted:
			if p.Dollar {
				return "L1 禁止本地化引号 $\"...\"，降级为 L2 审批", false
			}
			for _, sub := range p.Parts {
				switch sub.(type) {
				case *syntax.Lit:
					// Allowed static literal inside double quotes.
				case *syntax.CmdSubst:
					return "L1 禁止双引号内命令替换 $(...) / `...`，降级为 L2 审批", false
				case *syntax.ParamExp:
					return "L1 禁止双引号内变量展开 $VAR，降级为 L2 审批", false
				case *syntax.ArithmExp:
					return "L1 禁止双引号内算术展开 $((...))，降级为 L2 审批", false
				default:
					return fmt.Sprintf("L1 禁止双引号内动态语法节点（%T），降级为 L2 审批", sub), false
				}
			}
		case *syntax.CmdSubst:
			return "L1 禁止命令替换 $(...) 或反引号 `...`，降级为 L2 审批", false
		case *syntax.ProcSubst:
			return "L1 禁止进程替换 <(...) / >(...)，降级为 L2 审批", false
		case *syntax.ParamExp:
			return "L1 禁止变量展开 $VAR / ${...}，降级为 L2 审批", false
		case *syntax.ArithmExp:
			return "L1 禁止算术展开 $((...))，降级为 L2 审批", false
		case *syntax.ExtGlob:
			return "L1 禁止扩展通配语法 ExtGlob，降级为 L2 审批", false
		case *syntax.BraceExp:
			return "L1 禁止花括号展开语法 BraceExp，降级为 L2 审批", false
		default:
			return fmt.Sprintf("L1 禁止动态语法节点（%T），降级为 L2 审批", part), false
		}
	}
	return "", true
}

// findUnsafeGroupBGlob checks whether any unquoted glob argument of a Group B
// command could expand into a CLI option (leading '-') or special prefix ('@'),
// e.g. `sort ?o /tmp/out /etc/hosts` expanding `?o` to `-o` when a file named
// `-o` exists in cwd.
func findUnsafeGroupBGlob(args []l3.ResolvedWord) (l3.ResolvedWord, bool) {
	for i := 1; i < len(args); i++ {
		w := args[i]
		if !w.HasGlob {
			continue
		}
		lit := w.Literal
		if lit == "" {
			return w, true
		}
		switch lit[0] {
		case '-', '*', '?', '[', '@':
			return w, true
		}
	}
	return l3.ResolvedWord{}, false
}

// --- Group B Strict Parameter Validators ---

func validateSystemctlL1(args []l3.ResolvedWord) (bool, string, bool) {
	allowedNoValLong := map[string]bool{
		"--no-pager": true, "--full": true, "--plain": true, "--no-legend": true,
		"--failed": true, "--all": true, "--user": true, "--system": true,
		"--quiet": true, "--no-ask-password": true, "--value": true,
	}
	allowedValLong := map[string]bool{
		"--lines": true, "--type": true, "--state": true, "--output": true, "--property": true,
	}
	allowedNoValShort := map[byte]bool{'l': true, 'a': true, 'q': true}
	allowedValShort := map[byte]bool{'n': true, 't': true, 'o': true, 'p': true}

	var positional []string
	endOfOpts := false

	for i := 1; i < len(args); i++ {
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
				if allowedNoValLong[flag] {
					if hasEq {
						return false, fmt.Sprintf("systemctl 选项 %q 不支持赋值形式，降级为 L2", tok), true
					}
					continue
				}
				if allowedValLong[flag] {
					if !hasEq {
						if i+1 >= len(args) {
							return false, fmt.Sprintf("systemctl 选项 %q 缺少参数值，降级为 L2", flag), true
						}
						i++
					}
					continue
				}
				return false, fmt.Sprintf("systemctl 选项 %q 不在 L1 只读选项白名单中，降级为 L2", tok), true
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if allowedNoValShort[ch] {
						continue
					}
					if allowedValShort[ch] {
						if j == len(tok)-1 {
							if i+1 >= len(args) {
								return false, fmt.Sprintf("systemctl 选项 -%c 缺少参数值，降级为 L2", ch), true
							}
							i++
						}
						// Remaining characters in this token (if any) are the option value.
						break
					}
					return false, fmt.Sprintf("systemctl 短选项 -%c（来自 %q）不在 L1 白名单中，降级为 L2", ch, tok), true
				}
				continue
			}
		}
		positional = append(positional, tok)
	}

	if len(positional) == 0 {
		return false, "systemctl 缺少明确只读子命令，降级为 L2", true
	}

	switch positional[0] {
	case "status", "is-active", "is-enabled", "list-units", "list-timers", "show", "cat":
		return true, "", false
	case "restart", "reload", "reload-or-restart", "try-restart", "start", "stop",
		"enable", "disable", "daemon-reload",
		"list-unit-files", "list-sockets":
		return false, fmt.Sprintf("systemctl 子命令 %q 不在 L1 只读白名单中，降级为 L2", positional[0]), false
	default:
		return false, fmt.Sprintf("systemctl 子命令 %q 不在 L1 只读白名单中，降级为 L2", positional[0]), true
	}
}

func validateDockerL1(args []l3.ResolvedWord) (bool, string, bool) {
	i := 1
	for i < len(args) {
		tok := args[i].Literal
		if tok == "--" {
			i++
			break
		}
		if len(tok) < 2 || tok[0] != '-' {
			break
		}
		if tok == "-D" || tok == "--debug" {
			i++
			continue
		}
		if tok == "-l" || tok == "--log-level" {
			if i+1 >= len(args) {
				return false, fmt.Sprintf("docker 全局选项 %q 缺少参数值，降级为 L2", tok), true
			}
			i += 2
			continue
		}
		if strings.HasPrefix(tok, "--log-level=") {
			i++
			continue
		}
		return false, fmt.Sprintf("docker 全局选项 %q 不在 L1 只读白名单中，降级为 L2", tok), true
	}

	if i >= len(args) {
		return false, "docker 缺少只读子命令，降级为 L2", true
	}

	sub := args[i].Literal
	subArgs := args[i+1:]
	switch sub {
	case "ps":
		return validateDockerFlagsL1(
			"docker ps",
			subArgs,
			map[byte]bool{'a': true, 'q': true, 'l': true, 's': true},
			map[byte]bool{'n': true, 'f': true},
			map[string]bool{"--all": true, "--quiet": true, "--latest": true, "--size": true, "--no-trunc": true},
			map[string]bool{"--last": true, "--filter": true, "--format": true},
		)
	case "inspect":
		return validateDockerFlagsL1(
			"docker inspect",
			subArgs,
			map[byte]bool{'s': true},
			map[byte]bool{'f': true},
			map[string]bool{"--size": true},
			map[string]bool{"--format": true, "--type": true},
		)
	case "logs":
		return validateDockerFlagsL1(
			"docker logs",
			subArgs,
			map[byte]bool{'t': true},
			map[byte]bool{'n': true},
			map[string]bool{"--timestamps": true, "--details": true},
			map[string]bool{"--tail": true, "--since": true, "--until": true},
		)
	case "stats":
		return validateDockerStatsL1(subArgs)
	case "images":
		return validateDockerFlagsL1(
			"docker images",
			subArgs,
			map[byte]bool{'a': true, 'q': true},
			map[byte]bool{'f': true},
			map[string]bool{"--all": true, "--quiet": true, "--digests": true, "--no-trunc": true, "--tree": true},
			map[string]bool{"--filter": true, "--format": true},
		)
	case "network":
		return validateDockerSubresourceL1("network", subArgs)
	case "volume":
		return validateDockerSubresourceL1("volume", subArgs)
	case "restart", "start", "stop", "pause", "unpause", "top", "port":
		return false, fmt.Sprintf("docker 子命令 %q 不在 L1 只读白名单中，降级为 L2", sub), false
	default:
		return false, fmt.Sprintf("docker 子命令 %q 不在 L1 只读白名单中，降级为 L2", sub), true
	}
}

func validateDockerFlagsL1(
	cmdLabel string,
	subArgs []l3.ResolvedWord,
	allowedNoValShort map[byte]bool,
	allowedValShort map[byte]bool,
	allowedNoValLong map[string]bool,
	allowedValLong map[string]bool,
) (bool, string, bool) {
	endOfOpts := false
	for i := 0; i < len(subArgs); i++ {
		tok := subArgs[i].Literal
		if endOfOpts {
			continue
		}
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
			if allowedNoValLong[flag] {
				if hasEq {
					return false, fmt.Sprintf("%s 选项 %q 不支持赋值形式，降级为 L2", cmdLabel, tok), true
				}
				continue
			}
			if allowedValLong[flag] {
				if !hasEq {
					if i+1 >= len(subArgs) {
						return false, fmt.Sprintf("%s 选项 %q 缺少参数值，降级为 L2", cmdLabel, flag), true
					}
					i++
				}
				continue
			}
			return false, fmt.Sprintf("%s 选项 %q 不在 L1 只读白名单中，降级为 L2", cmdLabel, tok), true
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				if allowedNoValShort[ch] {
					continue
				}
				if allowedValShort[ch] {
					if j == len(tok)-1 {
						if i+1 >= len(subArgs) {
							return false, fmt.Sprintf("%s 选项 -%c 缺少参数值，降级为 L2", cmdLabel, ch), true
						}
						i++
					}
					break
				}
				return false, fmt.Sprintf("%s 短选项 -%c（来自 %q）不在 L1 只读白名单中，降级为 L2", cmdLabel, ch, tok), true
			}
		}
	}
	return true, "", false
}

func validateDockerStatsL1(subArgs []l3.ResolvedWord) (bool, string, bool) {
	allowedNoValShort := map[byte]bool{'a': true}
	allowedNoValLong := map[string]bool{"--all": true, "--no-stream": true, "--no-trunc": true}
	allowedValLong := map[string]bool{"--format": true}

	hasNoStream := false
	endOfOpts := false
	for i := 0; i < len(subArgs); i++ {
		tok := subArgs[i].Literal
		if endOfOpts {
			continue
		}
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
			if allowedNoValLong[flag] {
				if hasEq {
					return false, fmt.Sprintf("docker stats 选项 %q 不支持赋值形式，降级为 L2", tok), true
				}
				if flag == "--no-stream" {
					hasNoStream = true
				}
				continue
			}
			if allowedValLong[flag] {
				if !hasEq {
					if i+1 >= len(subArgs) {
						return false, fmt.Sprintf("docker stats 选项 %q 缺少参数值，降级为 L2", flag), true
					}
					i++
				}
				continue
			}
			return false, fmt.Sprintf("docker stats 选项 %q 不在 L1 只读白名单中，降级为 L2", tok), true
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				if allowedNoValShort[ch] {
					continue
				}
				return false, fmt.Sprintf("docker stats 短选项 -%c（来自 %q）不在 L1 只读白名单中，降级为 L2", ch, tok), true
			}
		}
	}
	if !hasNoStream {
		return false, "docker stats 必须显式指定 --no-stream 避免持续阻塞，降级为 L2", true
	}
	return true, "", false
}

func validateDockerSubresourceL1(resource string, subArgs []l3.ResolvedWord) (bool, string, bool) {
	if len(subArgs) == 0 {
		return false, fmt.Sprintf("docker %s 缺少只读动作（仅放行 ls / list / inspect），降级为 L2", resource), true
	}
	action := subArgs[0].Literal
	rest := subArgs[1:]
	switch action {
	case "ls", "list":
		allowedNoValLong := map[string]bool{"--quiet": true}
		if resource == "network" {
			allowedNoValLong["--no-trunc"] = true
		}
		return validateDockerFlagsL1(
			fmt.Sprintf("docker %s %s", resource, action),
			rest,
			map[byte]bool{'q': true},
			map[byte]bool{'f': true},
			allowedNoValLong,
			map[string]bool{"--filter": true, "--format": true},
		)
	case "inspect":
		allowedNoValShort := map[byte]bool{}
		allowedNoValLong := map[string]bool{}
		if resource == "network" {
			allowedNoValShort['v'] = true
			allowedNoValLong["--verbose"] = true
		}
		return validateDockerFlagsL1(
			fmt.Sprintf("docker %s inspect", resource),
			rest,
			allowedNoValShort,
			map[byte]bool{'f': true},
			allowedNoValLong,
			map[string]bool{"--format": true},
		)
	default:
		return false, fmt.Sprintf("docker %s 动作 %q 不在 L1 只读白名单（仅放行 ls / inspect），降级为 L2", resource, action), true
	}
}

func validateCurlL1(args []l3.ResolvedWord) (bool, string, bool) {
	allowedNoValShort := map[byte]bool{
		'I': true, 's': true, 'S': true, 'L': true, 'k': true,
		'v': true, 'i': true, '4': true, '6': true, 'f': true, 'g': true,
	}
	allowedValShort := map[byte]bool{
		'm': true, 'H': true, 'A': true,
	}
	allowedNoValLong := map[string]bool{
		"--head": true, "--silent": true, "--show-error": true, "--location": true,
		"--insecure": true, "--verbose": true, "--include": true, "--ipv4": true,
		"--ipv6": true, "--http1.1": true, "--http2": true, "--fail": true,
		"--globoff": true, "--compressed": true,
	}
	allowedValLong := map[string]bool{
		"--max-time": true, "--connect-timeout": true, "--header": true,
		"--user-agent": true, "--resolve": true, "--max-redirs": true,
	}

	hasHead := false
	endOfOpts := false
	var urls []string

	for i := 1; i < len(args); i++ {
		if args[i].HasGlob {
			return false, fmt.Sprintf("curl 禁止未引号通配符参数 %s，降级为 L2", args[i].Raw), true
		}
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
				if allowedNoValLong[flag] {
					if hasEq {
						return false, fmt.Sprintf("curl 选项 %q 不支持赋值形式，降级为 L2", tok), true
					}
					if flag == "--head" {
						hasHead = true
					}
					continue
				}
				if allowedValLong[flag] {
					val := eqVal
					if !hasEq {
						if i+1 >= len(args) {
							return false, fmt.Sprintf("curl 选项 %q 缺少参数值，降级为 L2", flag), true
						}
						if args[i+1].HasGlob {
							return false, fmt.Sprintf("curl 选项 %q 禁止未引号通配符参数 %s，降级为 L2", flag, args[i+1].Raw), true
						}
						i++
						val = args[i].Literal
					}
					if flag == "--header" && strings.HasPrefix(strings.TrimSpace(val), "@") {
						return false, fmt.Sprintf("curl 选项 %q 禁止使用 @file 本地文件读取语法，降级为 L2", flag), true
					}
					continue
				}
				return false, fmt.Sprintf("curl 选项 %q 不在 L1 严格参数白名单中，降级为 L2", tok), true
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if allowedNoValShort[ch] {
						if ch == 'I' {
							hasHead = true
						}
						continue
					}
					if allowedValShort[ch] {
						var val string
						if j == len(tok)-1 {
							if i+1 >= len(args) {
								return false, fmt.Sprintf("curl 选项 -%c 缺少参数值，降级为 L2", ch), true
							}
							if args[i+1].HasGlob {
								return false, fmt.Sprintf("curl 选项 -%c 禁止未引号通配符参数 %s，降级为 L2", ch, args[i+1].Raw), true
							}
							i++
							val = args[i].Literal
						} else {
							val = tok[j+1:]
						}
						if ch == 'H' && strings.HasPrefix(strings.TrimSpace(val), "@") {
							return false, "curl 选项 -H 禁止使用 @file 本地文件读取语法，降级为 L2", true
						}
						break
					}
					return false, fmt.Sprintf("curl 短选项 -%c（来自 %q）不在 L1 严格参数白名单中，降级为 L2", ch, tok), true
				}
				continue
			}
			if tok == "-" {
				return false, "curl 不允许孤立短横线参数 '-'，降级为 L2", true
			}
		}
		urls = append(urls, tok)
	}

	if !hasHead {
		return false, "curl 必须显式指定 -I 或 --head 只读探测模式，降级为 L2", true
	}
	if len(urls) == 0 {
		return false, "curl 缺少目标 HTTP(S) URL，降级为 L2", true
	}
	for _, u := range urls {
		lower := strings.ToLower(u)
		if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			return false, fmt.Sprintf("curl 目标 %q 仅允许 http:// 或 https:// 协议，降级为 L2", u), true
		}
	}
	return true, "", false
}

func validateIPL1(args []l3.ResolvedWord) (bool, string, bool) {
	allowedOpts := map[string]bool{
		"4": true, "6": true,
		"br": true, "brief": true,
		"j": true, "json": true,
		"s": true, "stats": true,
		"d": true, "details": true,
		"o": true, "oneline": true,
		"c": true, "color": true,
		"h": true, "human": true, "human-readable": true,
	}

	i := 1
	for i < len(args) {
		tok := args[i].Literal
		if tok == "--" {
			i++
			break
		}
		if len(tok) < 2 || tok[0] != '-' {
			break
		}
		opt := strings.TrimPrefix(tok, "--")
		if opt == tok {
			opt = strings.TrimPrefix(tok, "-")
		}
		name := opt
		hasEq := false
		if eq := strings.IndexByte(opt, '='); eq >= 0 {
			name = opt[:eq]
			hasEq = true
		}
		if !allowedOpts[name] {
			return false, fmt.Sprintf("ip 选项 %q 不在 L1 只读选项白名单中，降级为 L2", tok), true
		}
		if hasEq && name != "c" && name != "color" {
			return false, fmt.Sprintf("ip 选项 %q 不支持赋值参数，降级为 L2", tok), true
		}
		i++
	}

	if i >= len(args) {
		return false, "ip 缺少目标对象（如 addr/route），降级为 L2", true
	}

	obj := args[i].Literal
	switch obj {
	case "addr", "a", "address",
		"route", "r", "ro",
		"link", "l",
		"neigh", "n",
		"rule", "ru":
	default:
		return false, fmt.Sprintf("ip 对象 %q 不在 L1 只读白名单中，降级为 L2", obj), true
	}

	if i+1 < len(args) {
		action := args[i+1].Literal
		switch action {
		case "show", "list", "lst", "get":
			return true, "", false
		default:
			return false, fmt.Sprintf("ip %s 操作 %q 非只读查询（仅放行 show/list/lst/get），降级为 L2", obj, action), true
		}
	}
	return true, "", false
}

func validateTopL1(args []l3.ResolvedWord) (bool, string, bool) {
	valShort := map[byte]bool{
		'd': true, 'n': true, 'p': true, 'u': true, 'U': true,
		'o': true, 'O': true, 'w': true, 'E': true, 'e': true,
	}

	hasBatch := false
	hasCount := false
	countVal := 0

	for i := 1; i < len(args); i++ {
		tok := args[i].Literal
		if tok == "--" {
			break
		}
		if len(tok) < 2 || tok[0] != '-' {
			continue
		}
		if strings.HasPrefix(tok, "--") {
			return false, fmt.Sprintf("top 不允许长选项 %q，降级为 L2", tok), true
		}
		for j := 1; j < len(tok); j++ {
			ch := tok[j]
			if ch == 'b' {
				hasBatch = true
				continue
			}
			if ch == 'n' {
				var raw string
				if j+1 < len(tok) {
					raw = tok[j+1:]
				} else if i+1 < len(args) {
					i++
					raw = args[i].Literal
				} else {
					return false, "top 选项 -n 缺少迭代次数参数，降级为 L2", true
				}
				n, err := strconv.Atoi(raw)
				if err != nil || n < 1 || n > 20 {
					return false, fmt.Sprintf("top -n 次数 %q 必须为 1..20 的正整数，降级为 L2", raw), true
				}
				hasCount = true
				countVal = n
				break
			}
			if valShort[ch] {
				if j == len(tok)-1 {
					i++
				}
				break
			}
		}
	}

	if !hasBatch || !hasCount || countVal < 1 || countVal > 20 {
		return false, "top 必须同时包含批处理参数 -b 与有界次数 -n (1..20)，降级为 L2", true
	}
	return true, "", false
}

func validatePingL1(args []l3.ResolvedWord) (bool, string, bool) {
	valShort := map[byte]bool{
		'c': true, 'i': true, 'I': true, 'W': true, 'w': true,
		's': true, 't': true, 'm': true, 'M': true, 'Q': true,
		'S': true, 'p': true, 'T': true, 'l': true,
	}

	hasCount := false
	endOfOpts := false
	positionalCount := 0

	for i := 1; i < len(args); i++ {
		tok := args[i].Literal
		if !endOfOpts {
			if tok == "--" {
				endOfOpts = true
				continue
			}
			if strings.HasPrefix(tok, "--") {
				return false, fmt.Sprintf("ping 不允许长选项 %q，降级为 L2", tok), true
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					switch ch {
					case 'f', 'A', 'l':
						return false, fmt.Sprintf("ping 禁止洪水/预载参数 -%c，降级为 L2", ch), true
					case 'c':
						var raw string
						if j+1 < len(tok) {
							raw = tok[j+1:]
						} else if i+1 < len(args) {
							i++
							raw = args[i].Literal
						} else {
							return false, "ping 选项 -c 缺少次数参数，降级为 L2", true
						}
						n, err := strconv.Atoi(raw)
						if err != nil || n < 1 || n > 100 {
							return false, fmt.Sprintf("ping -c 次数 %q 必须为 1..100 的正整数，降级为 L2", raw), true
						}
						hasCount = true
						j = len(tok) // consumed rest of cluster
					case 'i':
						var raw string
						if j+1 < len(tok) {
							raw = tok[j+1:]
						} else if i+1 < len(args) {
							i++
							raw = args[i].Literal
						} else {
							return false, "ping 选项 -i 缺少发包间隔参数，降级为 L2", true
						}
						interval, err := strconv.ParseFloat(raw, 64)
						if err != nil || math.IsNaN(interval) || math.IsInf(interval, 0) || interval < 0.2 {
							return false, fmt.Sprintf("ping -i 发包间隔 %q 非法或小于 0.2 秒，降级为 L2", raw), true
						}
						j = len(tok) // consumed rest of cluster
					case 'W', 'w':
						var raw string
						if j+1 < len(tok) {
							raw = tok[j+1:]
						} else if i+1 < len(args) {
							i++
							raw = args[i].Literal
						} else {
							return false, fmt.Sprintf("ping 选项 -%c 缺少超时参数，降级为 L2", ch), true
						}
						secs, err := strconv.Atoi(raw)
						if err != nil || secs < 1 || secs > 30 {
							return false, fmt.Sprintf("ping -%c 超时 %q 必须为 1..30 秒的正整数，降级为 L2", ch, raw), true
						}
						j = len(tok) // consumed rest of cluster
					default:
						if valShort[ch] {
							if j == len(tok)-1 {
								i++
							}
							j = len(tok)
						}
					}
				}
				continue
			}
		}
		positionalCount++
	}

	if !hasCount {
		return false, "ping 必须包含有界次数限制 -c (1..100)，降级为 L2", true
	}
	if positionalCount == 0 {
		return false, "ping 缺少目标主机参数，降级为 L2", true
	}
	return true, "", false
}

func validateSSL1(args []l3.ResolvedWord) (bool, string, bool) {
	valShort := map[byte]bool{'A': true, 'f': true, 'N': true, 'F': true}
	valLong := map[string]bool{"--query": true, "--family": true, "--net": true, "--filter": true}

	endOfOpts := false
	for i := 1; i < len(args); i++ {
		tok := args[i].Literal
		if endOfOpts {
			break
		}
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
			if l3.IsLongOptPrefix(flag, "--kill") || l3.IsLongOptPrefix(flag, "--diag") {
				return false, fmt.Sprintf("ss 禁止高危/写盘选项 %q，降级为 L2", tok), true
			}
			if !hasEq && valLong[flag] {
				i++
			}
			continue
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				if ch == 'K' || ch == 'D' {
					return false, fmt.Sprintf("ss 禁止选项 -%c（来自 %q），降级为 L2", ch, tok), true
				}
				if valShort[ch] {
					if j == len(tok)-1 {
						i++
					}
					break
				}
			}
		}
	}
	return true, "", false
}

func validateJournalctlL1(args []l3.ResolvedWord) (bool, string, bool) {
	// Strict allowlist of read-only journalctl options. Any write/mutate/unknown
	// option (including --cursor-file, --vacuum-*, --rotate, --flush, --sync,
	// --setup-keys, --follow, or abbreviated long flags) falls back to L2 with
	// AutoApproveBlocked=true.
	allowedNoValLong := map[string]bool{
		"--no-pager": true, "--no-full": true, "--full": true, "--all": true,
		"--pager-end": true, "--dmesg": true, "--merge": true, "--quiet": true,
		"--reverse": true, "--catalog": true, "--no-hostname": true, "--utc": true,
		"--system": true, "--user": true, "--disk-usage": true, "--list-boots": true,
		"--show-cursor": true, "--fields": true, "--header": true,
		"--version": true, "--help": true,
	}
	// Optional-arg long options: may appear standalone or with `=value`, NEVER consume next token blindly.
	allowedOptEqLong := map[string]bool{
		"--boot": true, "--case-sensitive": true,
	}
	allowedValLong := map[string]bool{
		"--unit": true, "--user-unit": true, "--identifier": true, "--priority": true,
		"--grep": true, "--output": true, "--output-fields": true, "--since": true,
		"--until": true, "--cursor": true, "--after-cursor": true, "--facility": true,
		"--field": true, "--lines": true, "--directory": true,
	}
	allowedNoValShort := map[byte]bool{
		'a': true, 'e': true, 'k': true, 'm': true, 'q': true, 'r': true,
		'x': true, 'h': true, 'l': true, 'N': true,
	}
	allowedValShort := map[byte]bool{
		'u': true, 't': true, 'p': true, 'g': true, 'o': true,
		'S': true, 'U': true, 'F': true, 'D': true,
	}

	endOfOpts := false
	for i := 1; i < len(args); i++ {
		if args[i].HasGlob {
			return false, fmt.Sprintf("journalctl 禁止未引号通配符参数 %s，降级为 L2", args[i].Raw), true
		}
		tok := args[i].Literal
		if endOfOpts {
			continue
		}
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
			if allowedNoValLong[flag] {
				if hasEq {
					return false, fmt.Sprintf("journalctl 选项 %q 不支持赋值形式，降级为 L2", tok), true
				}
				continue
			}
			if allowedOptEqLong[flag] {
				// Optional value only via `=val`; standalone form never skips next token.
				continue
			}
			if allowedValLong[flag] {
				if !hasEq {
					if i+1 >= len(args) {
						return false, fmt.Sprintf("journalctl 选项 %q 缺少参数值，降级为 L2", flag), true
					}
					nextTok := args[i+1].Literal
					if flag == "--lines" && strings.HasPrefix(nextTok, "-") {
						return false, fmt.Sprintf("journalctl 选项 %q 后紧跟选项 %q（可选值歧义），降级为 L2", flag, nextTok), true
					}
					i++
				}
				continue
			}
			return false, fmt.Sprintf("journalctl 选项 %q 不在 L1 严格只读白名单中，降级为 L2", tok), true
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				if allowedNoValShort[ch] {
					continue
				}
				if ch == 'b' {
					// `-b` has an optional boot offset; do not skip the next token unless attached.
					if j+1 < len(tok) {
						break
					}
					continue
				}
				if ch == 'n' {
					if j+1 < len(tok) {
						break
					}
					if i+1 < len(args) && !strings.HasPrefix(args[i+1].Literal, "-") {
						i++
						break
					}
					// Standalone `-n` (default 10 lines) without skipping following flags.
					continue
				}
				if allowedValShort[ch] {
					if j == len(tok)-1 {
						if i+1 >= len(args) {
							return false, fmt.Sprintf("journalctl 选项 -%c 缺少参数值，降级为 L2", ch), true
						}
						i++
					}
					break
				}
				return false, fmt.Sprintf("journalctl 短选项 -%c（来自 %q）不在 L1 严格只读白名单中，降级为 L2", ch, tok), true
			}
			continue
		}
	}
	return true, "", false
}

func validateDmesgL1(args []l3.ResolvedWord) (bool, string, bool) {
	// Strict allowlist of read-only dmesg options.
	// `--color[=when]` is an OPTIONAL-argument long option in util-linux:
	// standalone `--color` MUST NOT skip the following token (blocks `dmesg --color --clear`).
	allowedNoValLong := map[string]bool{
		"--ctime": true, "--human": true, "--kernel": true, "--userspace": true,
		"--decode": true, "--show-delta": true, "--reltime": true, "--raw": true,
		"--notime": true, "--nopager": true, "--force-prefix": true, "--syslog": true,
		"--noescape": true, "--json": true, "--help": true, "--version": true,
	}
	allowedOptEqLong := map[string]bool{
		"--color": true,
	}
	allowedValLong := map[string]bool{
		"--facility": true, "--level": true, "--buffer-size": true,
		"--file": true, "--time-format": true, "--since": true, "--until": true,
	}
	allowedNoValShort := map[byte]bool{
		'T': true, 'H': true, 'k': true, 'u': true, 'x': true,
		'd': true, 'e': true, 'r': true, 't': true, 'P': true,
		'L': true, 'S': true, 'h': true, 'V': true,
	}
	allowedValShort := map[byte]bool{'f': true, 'l': true, 's': true, 'F': true}

	for i := 1; i < len(args); i++ {
		if args[i].HasGlob {
			return false, fmt.Sprintf("dmesg 禁止未引号通配符参数 %s，降级为 L2", args[i].Raw), true
		}
		tok := args[i].Literal
		if tok == "--" {
			if i+1 < len(args) {
				return false, fmt.Sprintf("dmesg 不支持未知位置参数 %q，降级为 L2", args[i+1].Literal), true
			}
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
			if allowedNoValLong[flag] {
				if hasEq {
					return false, fmt.Sprintf("dmesg 选项 %q 不支持赋值形式，降级为 L2", tok), true
				}
				continue
			}
			if allowedOptEqLong[flag] {
				if hasEq {
					switch eqVal {
					case "auto", "always", "never":
					default:
						return false, fmt.Sprintf("dmesg 选项 %q 取值无效，降级为 L2", tok), true
					}
				}
				// Never skip next token for standalone `--color`.
				continue
			}
			if allowedValLong[flag] {
				if !hasEq {
					if i+1 >= len(args) {
						return false, fmt.Sprintf("dmesg 选项 %q 缺少参数值，降级为 L2", flag), true
					}
					i++
				}
				continue
			}
			return false, fmt.Sprintf("dmesg 选项 %q 不在 L1 严格只读白名单中，降级为 L2", tok), true
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				if allowedNoValShort[ch] {
					continue
				}
				if allowedValShort[ch] {
					if j == len(tok)-1 {
						if i+1 >= len(args) {
							return false, fmt.Sprintf("dmesg 选项 -%c 缺少参数值，降级为 L2", ch), true
						}
						i++
					}
					break
				}
				return false, fmt.Sprintf("dmesg 短选项 -%c（来自 %q）不在 L1 严格只读白名单中，降级为 L2", ch, tok), true
			}
			continue
		}
		return false, fmt.Sprintf("dmesg 不允许未知位置参数 %q，降级为 L2", tok), true
	}
	return true, "", false
}

func validateSortL1(args []l3.ResolvedWord) (bool, string, bool) {
	valShort := map[byte]bool{'k': true, 't': true, 'S': true}
	valLong := map[string]bool{
		"--key": true, "--field-separator": true,
		"--buffer-size": true, "--files0-from": true, "--parallel": true, "--sort": true,
	}

	for i := 1; i < len(args); i++ {
		tok := args[i].Literal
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
			if l3.IsLongOptPrefix(flag, "--output") ||
				l3.IsLongOptPrefix(flag, "--compress-program") ||
				l3.IsLongOptPrefix(flag, "--temporary-directory") {
				return false, fmt.Sprintf("sort 禁止写盘、临时目录重定向或外部命令选项 %q，降级为 L2", tok), true
			}
			if !hasEq && valLong[flag] {
				i++
			}
			continue
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				if ch == 'o' || ch == 'T' {
					return false, fmt.Sprintf("sort 禁止写输出文件或指定临时目录选项 -%c（来自 %q），降级为 L2", ch, tok), true
				}
				if valShort[ch] {
					if j == len(tok)-1 {
						i++
					}
					break
				}
			}
		}
	}
	return true, "", false
}

func validateUniqL1(args []l3.ResolvedWord) (bool, string, bool) {
	valShort := map[byte]bool{'f': true, 's': true, 'w': true}
	valLong := map[string]bool{"--skip-fields": true, "--skip-chars": true, "--check-chars": true}

	endOfOpts := false
	var positional []l3.ResolvedWord

	for i := 1; i < len(args); i++ {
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
				if !hasEq && valLong[flag] {
					i++
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					if valShort[tok[j]] {
						if j == len(tok)-1 {
							i++
						}
						break
					}
				}
				continue
			}
		}
		positional = append(positional, args[i])
	}

	if len(positional) > 1 {
		return false, "uniq 仅允许 0 或 1 个位置参数（第 2 个位置参数会覆盖写文件），降级为 L2", true
	}
	if len(positional) == 1 && (positional[0].HasGlob || positional[0].HasBrace) {
		return false, fmt.Sprintf("uniq 文件参数 %s 包含通配/花括号展开（可能展开为输出文件参数），降级为 L2", positional[0].Raw), true
	}
	return true, "", false
}

func validateFileL1(args []l3.ResolvedWord) (bool, string, bool) {
	valShort := map[byte]bool{'m': true, 'e': true, 'f': true, 'F': true, 'P': true}
	valLong := map[string]bool{
		"--magic-file": true, "--exclude": true, "--files-from": true,
		"--separator": true, "--parameter": true,
	}

	for i := 1; i < len(args); i++ {
		tok := args[i].Literal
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
			if l3.IsLongOptPrefix(flag, "--compile") {
				return false, fmt.Sprintf("file 禁止编译写盘选项 %q，降级为 L2", tok), true
			}
			if !hasEq && valLong[flag] {
				i++
			}
			continue
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				if ch == 'C' {
					return false, fmt.Sprintf("file 禁止编译写盘短选项 -C（来自 %q），降级为 L2", tok), true
				}
				if valShort[ch] {
					if j == len(tok)-1 {
						i++
					}
					break
				}
			}
		}
	}
	return true, "", false
}

func validateDateL1(args []l3.ResolvedWord) (bool, string, bool) {
	valShort := map[byte]bool{'d': true, 'f': true, 'r': true}
	valLong := map[string]bool{"--date": true, "--file": true, "--reference": true, "--rfc-3339": true}

	endOfOpts := false
	for i := 1; i < len(args); i++ {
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
				if l3.IsLongOptPrefix(flag, "--set") {
					return false, fmt.Sprintf("date 禁止修改系统时间选项 %q，降级为 L2", tok), true
				}
				if !hasEq && l3.MatchesLongValFlag(flag, valLong) {
					i++
				}
				continue
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if ch == 's' {
						return false, fmt.Sprintf("date 禁止修改系统时间短选项 -s（来自 %q），降级为 L2", tok), true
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
		// In POSIX/GNU date, any positional argument not starting with '+' sets
		// the system clock (e.g. `date 01010000`). Only +FORMAT is read-only.
		if !strings.HasPrefix(tok, "+") {
			return false, fmt.Sprintf("date 仅允许 '+' 开头的只读格式参数，禁止非格式位置参数 %q（可修改系统时间），降级为 L2", tok), true
		}
	}
	return true, "", false
}

func validateHostnameL1(args []l3.ResolvedWord) (bool, string, bool) {
	allowed := map[string]bool{
		"-a": true, "-A": true, "-d": true, "-f": true,
		"-i": true, "-I": true, "-s": true, "-y": true,
		"--alias": true, "--all-fqdns": true, "--all-ip-addresses": true,
		"--domain": true, "--fqdn": true, "--long": true,
		"--ip-address": true, "--short": true, "--yp": true, "--nis": true,
	}

	for i := 1; i < len(args); i++ {
		tok := args[i].Literal
		if !allowed[tok] {
			return false, fmt.Sprintf("hostname 仅允许纯只读展示选项，禁止参数 %q，降级为 L2", tok), true
		}
	}
	return true, "", false
}

func validateHostnamectlL1(args []l3.ResolvedWord) (bool, string, bool) {
	allowedNoValLong := map[string]bool{
		"--no-pager": true, "--no-ask-password": true,
		"--static": true, "--transient": true, "--pretty": true,
		"--help": true, "--version": true,
	}

	var positionals []string
	endOfOpts := false
	for i := 1; i < len(args); i++ {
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
				if allowedNoValLong[flag] {
					if hasEq {
						return false, fmt.Sprintf("hostnamectl 选项 %q 不支持赋值形式，降级为 L2", tok), true
					}
					continue
				}
				if flag == "--json" {
					val := eqVal
					if !hasEq {
						if i+1 >= len(args) {
							return false, "hostnamectl 选项 --json 缺少参数值，降级为 L2", true
						}
						i++
						val = args[i].Literal
					}
					switch val {
					case "short", "pretty", "off":
						continue
					default:
						return false, fmt.Sprintf("hostnamectl --json 取值 %q 非法，降级为 L2", val), true
					}
				}
				return false, fmt.Sprintf("hostnamectl 选项 %q 不在 L1 只读白名单中，降级为 L2", tok), true
			}
			if len(tok) >= 2 && tok[0] == '-' {
				return false, fmt.Sprintf("hostnamectl 选项 %q 不在 L1 只读白名单中，降级为 L2", tok), true
			}
		}
		positionals = append(positionals, tok)
	}

	if len(positionals) == 0 {
		return true, "", false
	}
	if len(positionals) == 1 && positionals[0] == "status" {
		return true, "", false
	}
	return false, fmt.Sprintf("hostnamectl 仅允许无子命令或 status 只读查询（实际为 %q），降级为 L2", strings.Join(positionals, " ")), true
}

func validateFindmntL1(args []l3.ResolvedWord) (bool, string, bool) {
	allowedNoValShort := map[byte]bool{
		'a': true, 'A': true, 'b': true, 'D': true, 'f': true, 'i': true,
		'J': true, 'l': true, 'n': true, 'P': true, 'r': true, 'R': true,
		'u': true, 'v': true, 'x': true, 's': true, 'm': true, 'k': true,
		'U': true, 'h': true, 'V': true,
	}
	allowedValShort := map[byte]bool{
		't': true, 'T': true, 'S': true, 'M': true, 'o': true, 'O': true,
		'F': true, 'N': true, 'd': true,
	}
	allowedNoValLong := map[string]bool{
		"--ascii": true, "--all": true, "--bytes": true, "--df": true,
		"--first-only": true, "--invert": true, "--json": true, "--list": true,
		"--noheadings": true, "--pairs": true, "--raw": true, "--submounts": true,
		"--notruncate": true, "--nofsroot": true, "--verify": true, "--fstab": true,
		"--mtab": true, "--kernel": true, "--uniq": true, "--real": true,
		"--pseudo": true, "--tree": true, "--verbose": true, "--help": true,
		"--version": true,
	}
	allowedValLong := map[string]bool{
		"--types": true, "--target": true, "--source": true, "--mountpoint": true,
		"--output": true, "--options": true, "--tab-file": true, "--task": true,
		"--direction": true,
	}

	endOfOpts := false
	for i := 1; i < len(args); i++ {
		tok := args[i].Literal
		if endOfOpts {
			continue
		}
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
			if allowedNoValLong[flag] {
				if hasEq {
					return false, fmt.Sprintf("findmnt 选项 %q 不支持赋值形式，降级为 L2", tok), true
				}
				continue
			}
			if allowedValLong[flag] {
				if !hasEq {
					if i+1 >= len(args) {
						return false, fmt.Sprintf("findmnt 选项 %q 缺少参数值，降级为 L2", flag), true
					}
					i++
				}
				continue
			}
			return false, fmt.Sprintf("findmnt 选项 %q 不在 L1 只读白名单中（禁止 --poll 等阻塞参数），降级为 L2", tok), true
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				if allowedNoValShort[ch] {
					continue
				}
				if allowedValShort[ch] {
					if j == len(tok)-1 {
						if i+1 >= len(args) {
							return false, fmt.Sprintf("findmnt 选项 -%c 缺少参数值，降级为 L2", ch), true
						}
						i++
					}
					break
				}
				return false, fmt.Sprintf("findmnt 短选项 -%c（来自 %q）不在 L1 只读白名单中，降级为 L2", ch, tok), true
			}
		}
	}
	return true, "", false
}

func isStrictDigits(s string) bool {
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

func validateIostatPositionals(positionals []string) (bool, string, bool) {
	// Upstream sysstat iostat parses numeric tokens in order as [interval [count]]
	// and non-numeric tokens as device names, even when interleaved (e.g. `iostat 1 sda`
	// means interval=1, count=infinite, device=sda). Enforce strict canonical order:
	// optional non-numeric device names BEFORE interval, and once numeric interval
	// appears, ONLY one optional numeric count (1..20) is permitted afterward.
	sawInterval := false
	intervalIdx := -1
	for i, tok := range positionals {
		if strings.HasPrefix(tok, "-") {
			return false, fmt.Sprintf("iostat 不允许以 '-' 开头的位置参数 %q，降级为 L2", tok), true
		}
		if isStrictDigits(tok) {
			if !sawInterval {
				sawInterval = true
				intervalIdx = i
			}
			continue
		}
		if sawInterval {
			return false, fmt.Sprintf("iostat 在采样间隔之后不允许出现非数字设备参数 %q（将触发无限流式输出），降级为 L2", tok), true
		}
	}

	if !sawInterval {
		return true, "", false
	}

	remaining := len(positionals) - intervalIdx
	switch remaining {
	case 1:
		return false, "iostat 指定采样间隔但缺少有界次数 count（将无限阻塞），降级为 L2", true
	case 2:
		interval, err1 := strconv.Atoi(positionals[intervalIdx])
		count, err2 := strconv.Atoi(positionals[intervalIdx+1])
		if err1 != nil || interval < 1 || interval > 60 {
			return false, fmt.Sprintf("iostat 采样间隔 %q 必须为 1..60 秒的整数，降级为 L2", positionals[intervalIdx]), true
		}
		if err2 != nil || count < 1 || count > 20 {
			return false, fmt.Sprintf("iostat 采样次数 %q 必须为 1..20 的正整数，降级为 L2", positionals[intervalIdx+1]), true
		}
		return true, "", false
	default:
		return false, "iostat 末尾数值参数过多（仅允许 0 个或 interval+count 两个参数），降级为 L2", true
	}
}

func validateIostatL1(args []l3.ResolvedWord) (bool, string, bool) {
	allowedNoValShort := map[byte]bool{
		'c': true, 'd': true, 'h': true, 'H': true, 'k': true, 'm': true,
		'N': true, 'p': true, 's': true, 't': true, 'V': true, 'x': true,
		'y': true, 'z': true,
	}
	allowedValShort := map[byte]bool{'j': true, 'g': true, 'f': true, 'o': true}
	allowedNoValLong := map[string]bool{"--human": true, "--pretty": true}
	allowedValLong := map[string]bool{"--dec": true}

	var positionals []string
	endOfOpts := false
	for i := 1; i < len(args); i++ {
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
				if allowedNoValLong[flag] {
					if hasEq {
						return false, fmt.Sprintf("iostat 选项 %q 不支持赋值形式，降级为 L2", tok), true
					}
					continue
				}
				if allowedValLong[flag] {
					if !hasEq {
						if i+1 >= len(args) {
							return false, fmt.Sprintf("iostat 选项 %q 缺少参数值，降级为 L2", flag), true
						}
						i++
					}
					continue
				}
				return false, fmt.Sprintf("iostat 选项 %q 不在 L1 只读白名单中，降级为 L2", tok), true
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
								return false, fmt.Sprintf("iostat 选项 -%c 缺少参数值，降级为 L2", ch), true
							}
							i++
							val = args[i].Literal
						} else {
							val = tok[j+1:]
						}
						if ch == 'o' && val != "JSON" {
							return false, fmt.Sprintf("iostat -o 仅允许 stdout JSON 输出格式（实际为 %q），降级为 L2", val), true
						}
						break
					}
					return false, fmt.Sprintf("iostat 短选项 -%c（来自 %q）不在 L1 只读白名单中，降级为 L2", ch, tok), true
				}
				continue
			}
		}
		positionals = append(positionals, tok)
	}
	return validateIostatPositionals(positionals)
}

func validateSysstatIntervalCount(cmdName string, positionals []string, allowNonNumericPrefix bool) (bool, string, bool) {
	// Count trailing integer tokens representing [interval [count]].
	trailingNums := 0
	for i := len(positionals) - 1; i >= 0; i-- {
		if isStrictDigits(positionals[i]) {
			trailingNums++
		} else {
			break
		}
	}

	prefixCount := len(positionals) - trailingNums
	if !allowNonNumericPrefix && prefixCount > 0 {
		return false, fmt.Sprintf("%s 不支持位置参数 %q，降级为 L2", cmdName, positionals[0]), true
	}

	switch trailingNums {
	case 0:
		return true, "", false
	case 1:
		return false, fmt.Sprintf("%s 指定采样间隔但缺少有界次数 count（将无限阻塞），降级为 L2", cmdName), true
	case 2:
		interval, err1 := strconv.Atoi(positionals[len(positionals)-2])
		count, err2 := strconv.Atoi(positionals[len(positionals)-1])
		if err1 != nil || interval < 1 || interval > 60 {
			return false, fmt.Sprintf("%s 采样间隔 %q 必须为 1..60 秒的整数，降级为 L2", cmdName, positionals[len(positionals)-2]), true
		}
		if err2 != nil || count < 1 || count > 20 {
			return false, fmt.Sprintf("%s 采样次数 %q 必须为 1..20 的正整数，降级为 L2", cmdName, positionals[len(positionals)-1]), true
		}
		return true, "", false
	default:
		return false, fmt.Sprintf("%s 末尾数值参数过多（仅允许 0 个或 interval+count 两个参数），降级为 L2", cmdName), true
	}
}

func validateMpstatL1(args []l3.ResolvedWord) (bool, string, bool) {
	allowedNoValShort := map[byte]bool{'A': true, 'n': true, 'T': true, 'u': true, 'V': true}
	allowedValShort := map[byte]bool{'I': true, 'N': true, 'P': true, 'o': true}
	allowedValLong := map[string]bool{"--dec": true}

	var positionals []string
	endOfOpts := false
	for i := 1; i < len(args); i++ {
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
				if allowedValLong[flag] {
					if !hasEq {
						if i+1 >= len(args) {
							return false, fmt.Sprintf("mpstat 选项 %q 缺少参数值，降级为 L2", flag), true
						}
						i++
					}
					continue
				}
				return false, fmt.Sprintf("mpstat 选项 %q 不在 L1 只读白名单中，降级为 L2", tok), true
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
								return false, fmt.Sprintf("mpstat 选项 -%c 缺少参数值，降级为 L2", ch), true
							}
							i++
							val = args[i].Literal
						} else {
							val = tok[j+1:]
						}
						if ch == 'o' && val != "JSON" {
							return false, fmt.Sprintf("mpstat -o 仅允许 stdout JSON 输出格式（实际为 %q），降级为 L2", val), true
						}
						break
					}
					return false, fmt.Sprintf("mpstat 短选项 -%c（来自 %q）不在 L1 只读白名单中，降级为 L2", ch, tok), true
				}
				continue
			}
		}
		positionals = append(positionals, tok)
	}
	return validateSysstatIntervalCount("mpstat", positionals, false)
}

func validateSarL1(args []l3.ResolvedWord) (bool, string, bool) {
	// Strictly omit `-o` / `--output` (writes binary sysstat files to disk).
	allowedNoValShort := map[byte]bool{
		'A': true, 'b': true, 'B': true, 'C': true, 'd': true, 'F': true,
		'h': true, 'H': true, 'p': true, 'q': true, 'r': true, 'R': true,
		'S': true, 't': true, 'u': true, 'v': true, 'V': true, 'w': true,
		'W': true, 'y': true, 'z': true,
	}
	allowedValShort := map[byte]bool{
		'f': true, 's': true, 'e': true, 'i': true, 'n': true, 'P': true,
		'I': true, 'm': true,
	}
	allowedNoValLong := map[string]bool{"--human": true, "--pretty": true}
	allowedValLong := map[string]bool{"--dec": true, "--iface": true, "--dev": true, "--fs": true}

	var positionals []string
	endOfOpts := false
	for i := 1; i < len(args); i++ {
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
				if allowedNoValLong[flag] {
					if hasEq {
						return false, fmt.Sprintf("sar 选项 %q 不支持赋值形式，降级为 L2", tok), true
					}
					continue
				}
				if allowedValLong[flag] {
					if !hasEq {
						if i+1 >= len(args) {
							return false, fmt.Sprintf("sar 选项 %q 缺少参数值，降级为 L2", flag), true
						}
						i++
					}
					continue
				}
				return false, fmt.Sprintf("sar 选项 %q 不在 L1 只读白名单中（禁止写盘等参数），降级为 L2", tok), true
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if allowedNoValShort[ch] {
						// Support optional keyword modifier (e.g. `sar -u ALL`, `sar -r ALL`, `sar -F MOUNT`, `sar -q LOAD`).
						if (ch == 'u' || ch == 'r' || ch == 'F' || ch == 'q') && j == len(tok)-1 && i+1 < len(args) {
							next := args[i+1].Literal
							if next == "ALL" || next == "MOUNT" || next == "LOAD" || next == "PSI" {
								i++
							}
						}
						continue
					}
					if allowedValShort[ch] {
						if j == len(tok)-1 {
							if i+1 >= len(args) {
								return false, fmt.Sprintf("sar 选项 -%c 缺少参数值，降级为 L2", ch), true
							}
							i++
						}
						break
					}
					return false, fmt.Sprintf("sar 短选项 -%c（来自 %q）不在 L1 只读白名单中（严禁 -o 写盘），降级为 L2", ch, tok), true
				}
				continue
			}
		}
		positionals = append(positionals, tok)
	}
	return validateSysstatIntervalCount("sar", positionals, false)
}

func validateTailL1(args []l3.ResolvedWord) (bool, string, bool) {
	// Strictly allow bounded tail options and reject long-blocking follow flags
	// (-f, -F, --follow, --retry, -s/--sleep-interval, --pid, etc.).
	allowedNoValShort := map[byte]bool{'q': true, 'v': true, 'z': true}
	allowedValShort := map[byte]bool{'n': true, 'c': true}
	allowedNoValLong := map[string]bool{
		"--quiet": true, "--silent": true, "--verbose": true,
		"--zero-terminated": true, "--help": true, "--version": true,
	}
	allowedValLong := map[string]bool{"--lines": true, "--bytes": true}

	endOfOpts := false
	for i := 1; i < len(args); i++ {
		tok := args[i].Literal
		if endOfOpts {
			continue
		}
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
			if allowedNoValLong[flag] {
				if hasEq {
					return false, fmt.Sprintf("tail 选项 %q 不支持赋值形式，降级为 L2", tok), true
				}
				continue
			}
			if allowedValLong[flag] {
				if !hasEq {
					if i+1 >= len(args) {
						return false, fmt.Sprintf("tail 选项 %q 缺少参数值，降级为 L2", flag), true
					}
					i++
				}
				continue
			}
			return false, fmt.Sprintf("tail 选项 %q 不在 L1 只读白名单中（严禁 --follow 等持续阻塞参数），降级为 L2", tok), true
		}
		if len(tok) >= 2 && tok[0] == '-' {
			// Allow legacy shorthand like `tail -50 /var/log/syslog`.
			if isStrictDigits(tok[1:]) {
				continue
			}
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				if allowedNoValShort[ch] {
					continue
				}
				if allowedValShort[ch] {
					if j == len(tok)-1 {
						if i+1 >= len(args) {
							return false, fmt.Sprintf("tail 选项 -%c 缺少参数值，降级为 L2", ch), true
						}
						i++
					}
					break
				}
				return false, fmt.Sprintf("tail 短选项 -%c（来自 %q）不在 L1 只读白名单中（严禁 -f/-F 持续阻塞），降级为 L2", ch, tok), true
			}
		}
	}
	return true, "", false
}

func validateRgL1(args []l3.ResolvedWord) (bool, string, bool) {
	// Strict read-only allowlist for ripgrep (blocks --pre, --pre-glob, -z/--search-zip,
	// --hostname-bin, --replace, etc.).
	allowedNoValShort := map[byte]bool{
		'i': true, 's': true, 'S': true, 'F': true, 'w': true, 'x': true,
		'v': true, 'n': true, 'N': true, 'H': true, 'I': true, 'l': true,
		'c': true, 'o': true, 'q': true, 'u': true, 'a': true, 'U': true,
		'P': true, 'L': true, 'h': true, 'V': true,
	}
	allowedValShort := map[byte]bool{
		'e': true, 'A': true, 'B': true, 'C': true, 'm': true, 'd': true,
		'g': true, 't': true, 'T': true, 'M': true, 'j': true,
	}
	allowedNoValLong := map[string]bool{
		"--ignore-case": true, "--case-sensitive": true, "--smart-case": true,
		"--fixed-strings": true, "--word-regexp": true, "--line-regexp": true,
		"--invert-match": true, "--line-number": true, "--no-line-number": true,
		"--with-filename": true, "--no-filename": true, "--files-with-matches": true,
		"--files-without-match": true, "--count": true, "--count-matches": true,
		"--only-matching": true, "--quiet": true, "--unrestricted": true,
		"--text": true, "--multiline": true, "--pcre2": true, "--follow": true,
		"--hidden": true, "--no-ignore": true, "--no-heading": true,
		"--no-messages": true, "--files": true, "--json": true, "--vimgrep": true,
		"--stats": true, "--trim": true, "--passthru": true, "--one-file-system": true,
		"--help": true, "--version": true,
	}
	allowedValLong := map[string]bool{
		"--regexp": true, "--after-context": true, "--before-context": true,
		"--context": true, "--max-count": true, "--max-depth": true,
		"--glob": true, "--iglob": true, "--type": true, "--type-not": true,
		"--max-columns": true, "--threads": true, "--color": true,
		"--sort": true, "--sortr": true, "--encoding": true,
	}

	endOfOpts := false
	for i := 1; i < len(args); i++ {
		tok := args[i].Literal
		if endOfOpts {
			continue
		}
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
			if allowedNoValLong[flag] {
				if hasEq {
					return false, fmt.Sprintf("rg 选项 %q 不支持赋值形式，降级为 L2", tok), true
				}
				continue
			}
			if allowedValLong[flag] {
				if !hasEq {
					if i+1 >= len(args) {
						return false, fmt.Sprintf("rg 选项 %q 缺少参数值，降级为 L2", flag), true
					}
					i++
				}
				continue
			}
			return false, fmt.Sprintf("rg 选项 %q 不在 L1 严格只读白名单中（禁止 --pre 等高危参数），降级为 L2", tok), true
		}
		if len(tok) >= 2 && tok[0] == '-' {
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				if allowedNoValShort[ch] {
					continue
				}
				if allowedValShort[ch] {
					if j == len(tok)-1 {
						if i+1 >= len(args) {
							return false, fmt.Sprintf("rg 选项 -%c 缺少参数值，降级为 L2", ch), true
						}
						i++
					}
					break
				}
				return false, fmt.Sprintf("rg 短选项 -%c（来自 %q）不在 L1 严格只读白名单中，降级为 L2", ch, tok), true
			}
		}
	}
	return true, "", false
}

func validateJqL1(args []l3.ResolvedWord) (bool, string, bool) {
	// Strict read-only allowlist for jq (blocks -f/--from-file, -L/--library-path,
	// --slurpfile, --rawfile, --argfile, etc.).
	allowedNoValShort := map[byte]bool{
		'r': true, 'c': true, 'S': true, 'e': true, 's': true, 'R': true,
		'M': true, 'C': true, 'a': true, 'n': true, 'j': true, '0': true,
		'h': true, 'V': true,
	}
	allowedNoValLong := map[string]bool{
		"--raw-output": true, "--compact-output": true, "--sort-keys": true,
		"--exit-status": true, "--slurp": true, "--raw-input": true,
		"--monochrome-output": true, "--color-output": true, "--ascii-output": true,
		"--null-input": true, "--join-output": true, "--raw-output0": true,
		"--tab": true, "--unbuffered": true, "--seq": true, "--stream": true,
		"--help": true, "--version": true,
	}
	allowedValLong := map[string]bool{"--indent": true}

	var positionals []string
	endOfOpts := false
	for i := 1; i < len(args); i++ {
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
				if allowedNoValLong[flag] {
					if hasEq {
						return false, fmt.Sprintf("jq 选项 %q 不支持赋值形式，降级为 L2", tok), true
					}
					continue
				}
				if allowedValLong[flag] {
					if !hasEq {
						if i+1 >= len(args) {
							return false, fmt.Sprintf("jq 选项 %q 缺少参数值，降级为 L2", flag), true
						}
						i++
					}
					continue
				}
				return false, fmt.Sprintf("jq 选项 %q 不在 L1 严格只读白名单中，降级为 L2", tok), true
			}
			if len(tok) >= 2 && tok[0] == '-' {
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if allowedNoValShort[ch] {
						continue
					}
					return false, fmt.Sprintf("jq 短选项 -%c（来自 %q）不在 L1 严格只读白名单中，降级为 L2", ch, tok), true
				}
				continue
			}
		}
		positionals = append(positionals, tok)
	}

	if len(positionals) == 0 {
		return false, "jq 缺少只读查询表达式参数，降级为 L2", true
	}
	if forbidden, ok := jqFilterForbiddenIdentifier(positionals[0]); ok {
		return false, fmt.Sprintf("jq 过滤器禁止引用 %s（防环境变量泄露或外部模块加载），降级为 L2", forbidden), true
	}
	return true, "", false
}

// jqFilterReferencesEnv reports whether filter references forbidden env/$ENV
// or module-loading directives (include/import/modulemeta).
func jqFilterReferencesEnv(filter string) bool {
	_, blocked := jqFilterForbiddenIdentifier(filter)
	return blocked
}

// jqFilterForbiddenIdentifier performs a deterministic lexical scan over a jq filter
// expression (including `\( ... )` string interpolations and `#` line comments)
// to detect any reference to the built-in `env` filter, `$ENV` variable, or module
// loading keywords (`include`, `import`, `modulemeta`) that could dump host
// environment secrets or load external jq modules. Regular JSON field accesses such
// as `.env`, `.include`, or `.[0].Config.Env` remain allowed.
func jqFilterForbiddenIdentifier(filter string) (string, bool) {
	type lexMode int
	const (
		modeCode lexMode = iota
		modeString
		modeInterp
	)
	type frame struct {
		mode       lexMode
		parenDepth int
	}

	isIdentStart := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
	}
	isIdentPart := func(b byte) bool {
		return isIdentStart(b) || (b >= '0' && b <= '9')
	}

	stack := []frame{{mode: modeCode}}
	n := len(filter)
	for i := 0; i < n; {
		top := &stack[len(stack)-1]
		if top.mode == modeString {
			if filter[i] == '\\' && i+1 < n {
				if filter[i+1] == '(' {
					stack = append(stack, frame{mode: modeInterp, parenDepth: 1})
					i += 2
					continue
				}
				i += 2
				continue
			}
			if filter[i] == '"' {
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					stack = append(stack, frame{mode: modeCode})
				}
				i++
				continue
			}
			i++
			continue
		}

		// modeCode or modeInterp
		ch := filter[i]
		if ch == '#' {
			for i < n && filter[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '"' {
			stack = append(stack, frame{mode: modeString})
			i++
			continue
		}
		if top.mode == modeInterp {
			if ch == '(' {
				top.parenDepth++
				i++
				continue
			}
			if ch == ')' {
				top.parenDepth--
				if top.parenDepth == 0 {
					stack = stack[:len(stack)-1]
				}
				i++
				continue
			}
		}
		if ch == '$' && i+1 < n && isIdentStart(filter[i+1]) {
			start := i + 1
			end := start + 1
			for end < n && isIdentPart(filter[end]) {
				end++
			}
			if filter[start:end] == "ENV" {
				return "$ENV", true
			}
			i = end
			continue
		}
		if isIdentStart(ch) {
			start := i
			end := start + 1
			for end < n && isIdentPart(filter[end]) {
				end++
			}
			ident := filter[start:end]
			switch ident {
			case "env", "include", "import", "modulemeta":
				isFieldAccess := start > 0 && filter[start-1] == '.' && !(start >= 2 && filter[start-2] == '.')
				if !isFieldAccess {
					return ident, true
				}
			}
			i = end
			continue
		}
		i++
	}
	return "", false
}
