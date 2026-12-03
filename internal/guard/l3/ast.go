package l3

import (
	"bytes"
	"path"
	"strings"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"
)

const (
	maxWrapperUnwrapDepth = 8
	maxScriptRecurseDepth = 5
	maxMatchedCommandLen  = 160
	maxBraceExpansions    = 64
	maxExpandedArgs       = 128
)

// ResolvedWord holds the statically resolved form of a syntax.Word along with
// structural metadata about quoting, globbing, and dynamic expansions.
type ResolvedWord struct {
	Literal      string // static unquoted/unescaped value across literal/quoted parts
	StaticPrefix string // static prefix accumulated before the first dynamic/param part
	ScriptText   string // unquoted word text preserving dynamic/param tokens for recursive script parsing
	Raw          string // original printed syntax representation
	HasParamExp  bool   // contains $VAR / ${...}
	HasDynamic   bool   // contains $(...), `...`, $((...)), <(...), >(...)
	HasGlob      bool   // contains unescaped *, ?, [ or ExtGlob
	HasBrace     bool   // contains unescaped { or BraceExp
	PlainLiteral bool   // single unquoted, unescaped *syntax.Lit
	Quoted       bool   // contains any quote or backslash escape
}

// ParseStmts parses src statement-by-statement under Bash syntax so that valid
// leading statements are collected even if a trailing syntax error occurs.
// It uses StmtsSeq without breaking early on error to avoid an upstream
// mvdan.cc/sh/v3 v3.14.1 double-yield panic on malformed heredocs.
func ParseStmts(src string) ([]*syntax.Stmt, error) {
	p := syntax.NewParser(syntax.Variant(syntax.LangBash))
	var (
		stmts    []*syntax.Stmt
		firstErr error
	)
	for s, err := range p.StmtsSeq(strings.NewReader(src)) {
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if s != nil {
			stmts = append(stmts, s)
		}
	}
	return stmts, firstErr
}

// ParseRecoverStmts performs a best-effort error-recovering parse strictly for
// L3 red-line scanning when the primary strict parse returns a syntax error
// (for example, "rm -rf / && ("). It is never used for L1 allowlisting.
func ParseRecoverStmts(src string) []*syntax.Stmt {
	p := syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.RecoverErrors(5))
	f, _ := p.Parse(strings.NewReader(src), "")
	if f == nil {
		return nil
	}
	return f.Stmts
}

// ResolveWord performs context-aware static lexical resolution of a shell word.
func ResolveWord(w *syntax.Word) ResolvedWord {
	if w == nil {
		return ResolvedWord{}
	}

	var (
		litBuf     strings.Builder
		prefixBuf  strings.Builder
		scriptBuf  strings.Builder
		hitDynamic bool
		res        ResolvedWord
	)

	res.Raw = PrintNode(w)

	appendStatic := func(s string) {
		litBuf.WriteString(s)
		scriptBuf.WriteString(s)
		if !hitDynamic {
			prefixBuf.WriteString(s)
		}
	}

	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			decoded, escaped, hasGlob, hasBrace := unescapeUnquotedLit(p.Value)
			appendStatic(decoded)
			if escaped {
				res.Quoted = true
			}
			if hasGlob {
				res.HasGlob = true
			}
			if hasBrace {
				res.HasBrace = true
			}

		case *syntax.SglQuoted:
			res.Quoted = true
			if p.Dollar {
				appendStatic(decodeANSIC(p.Value))
			} else {
				appendStatic(p.Value)
			}

		case *syntax.DblQuoted:
			res.Quoted = true
			for _, sub := range p.Parts {
				switch sp := sub.(type) {
				case *syntax.Lit:
					appendStatic(unescapeDblQuotedLit(sp.Value))
				case *syntax.ParamExp:
					res.HasParamExp = true
					hitDynamic = true
					scriptBuf.WriteString(PrintNode(sp))
				case *syntax.CmdSubst, *syntax.ArithmExp, *syntax.ProcSubst:
					res.HasDynamic = true
					hitDynamic = true
					scriptBuf.WriteString(PrintNode(sp))
				default:
					res.HasDynamic = true
					hitDynamic = true
					scriptBuf.WriteString(PrintNode(sp))
				}
			}

		case *syntax.ParamExp:
			res.HasParamExp = true
			hitDynamic = true
			scriptBuf.WriteString(PrintNode(p))

		case *syntax.CmdSubst, *syntax.ArithmExp, *syntax.ProcSubst:
			res.HasDynamic = true
			hitDynamic = true
			scriptBuf.WriteString(PrintNode(p))

		case *syntax.ExtGlob:
			res.HasGlob = true
			appendStatic(PrintNode(p))

		case *syntax.BraceExp:
			res.HasBrace = true
			appendStatic(PrintNode(p))

		default:
			res.HasDynamic = true
			hitDynamic = true
			scriptBuf.WriteString(PrintNode(p))
		}
	}

	res.Literal = litBuf.String()
	res.StaticPrefix = prefixBuf.String()
	res.ScriptText = scriptBuf.String()

	if len(w.Parts) == 1 && !res.Quoted && !res.HasParamExp && !res.HasDynamic {
		if _, ok := w.Parts[0].(*syntax.Lit); ok {
			res.PlainLiteral = true
		}
	}

	return res
}

// ResolveWords resolves a slice of *syntax.Word into ResolvedWord values.
func ResolveWords(words []*syntax.Word) []ResolvedWord {
	out := make([]ResolvedWord, len(words))
	for i, w := range words {
		out[i] = ResolveWord(w)
	}
	return out
}

// unescapeUnquotedLit decodes POSIX/Bash backslash escapes in an unquoted *syntax.Lit.
// Only unescaped '*', '?', '[' set hasGlob; only unescaped '{' sets hasBrace.
func unescapeUnquotedLit(s string) (decoded string, escaped, hasGlob, hasBrace bool) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) {
			escaped = true
			next := s[i+1]
			if next == '\n' {
				i++
				continue
			}
			b.WriteByte(next)
			i++
			continue
		}
		switch c {
		case '*', '?', '[':
			hasGlob = true
		case '{':
			hasBrace = true
		}
		b.WriteByte(c)
	}
	return b.String(), escaped, hasGlob, hasBrace
}

// unescapeDblQuotedLit decodes Bash double-quote backslash escapes.
// Inside "...", only \", \\, \$, \`, and \<newline> strip the backslash.
func unescapeDblQuotedLit(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case '"', '\\', '$', '`':
				b.WriteByte(s[i+1])
				i++
				continue
			case '\n':
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// decodeANSIC decodes Bash ANSI-C $'...' escape sequences, including \nnn (1-3
// octal digits without requiring a leading 0), \xHH, \uHHHH, \UHHHHHHHH, and \cX.
func decodeANSIC(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'e', 'E':
			b.WriteByte(0x1b)
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte('\v')
		case '\\', '\'', '"', '?':
			b.WriteByte(s[i])
		case '0', '1', '2', '3', '4', '5', '6', '7':
			val := int(s[i] - '0')
			for digits := 1; digits < 3 && i+1 < len(s); digits++ {
				if !isOctalDigit(s[i+1]) {
					break
				}
				i++
				val = val*8 + int(s[i]-'0')
			}
			b.WriteByte(byte(val & 0xff))
		case 'x':
			val, consumed := parseHexDigits(s[i+1:], 2)
			if consumed == 0 {
				b.WriteString(`\x`)
			} else {
				i += consumed
				b.WriteByte(byte(val & 0xff))
			}
		case 'u':
			val, consumed := parseHexDigits(s[i+1:], 4)
			if consumed == 0 {
				b.WriteString(`\u`)
			} else {
				i += consumed
				writeDecodedRune(&b, rune(val))
			}
		case 'U':
			val, consumed := parseHexDigits(s[i+1:], 8)
			if consumed == 0 {
				b.WriteString(`\U`)
			} else {
				i += consumed
				writeDecodedRune(&b, rune(val))
			}
		case 'c':
			if i+1 < len(s) {
				i++
				ch := s[i]
				if ch == '\\' && i+1 < len(s) && s[i+1] == '\\' {
					i++
					ch = '\\'
				}
				if ch == '?' {
					b.WriteByte(0x7f)
				} else {
					b.WriteByte(ch & 0x1f)
				}
			} else {
				b.WriteString(`\c`)
			}
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func isOctalDigit(b byte) bool {
	return b >= '0' && b <= '7'
}

func hexVal(b byte) (uint32, bool) {
	switch {
	case b >= '0' && b <= '9':
		return uint32(b - '0'), true
	case b >= 'a' && b <= 'f':
		return uint32(b-'a') + 10, true
	case b >= 'A' && b <= 'F':
		return uint32(b-'A') + 10, true
	default:
		return 0, false
	}
}

func parseHexDigits(s string, maxDigits int) (uint32, int) {
	var val uint32
	consumed := 0
	for consumed < maxDigits && consumed < len(s) {
		v, ok := hexVal(s[consumed])
		if !ok {
			break
		}
		val = (val << 4) | v
		consumed++
	}
	return val, consumed
}

func writeDecodedRune(b *strings.Builder, r rune) {
	if utf8.ValidRune(r) {
		b.WriteRune(r)
	} else {
		b.WriteRune(utf8.RuneError)
	}
}

// PrintNode safely prints a syntax.Node to string, recovering from any upstream
// printer panic on exotic AST shapes.
func PrintNode(n syntax.Node) (out string) {
	if n == nil {
		return ""
	}
	defer func() {
		if recover() != nil {
			out = ""
		}
	}()
	var buf bytes.Buffer
	_ = syntax.NewPrinter().Print(&buf, n)
	return strings.TrimSpace(buf.String())
}

// SplitBracesCopy runs syntax.SplitBraces on a shallow copy of w so the live
// AST node is never mutated (avoiding upstream syntax.Printer panics on empty
// brace elements such as `{rm,}`).
func SplitBracesCopy(w *syntax.Word) *syntax.Word {
	if w == nil {
		return nil
	}
	cp := &syntax.Word{
		Parts: append([]syntax.WordPart(nil), w.Parts...),
	}
	syntax.SplitBraces(cp)
	return cp
}

// expandWordsBraces performs bounded Bash brace expansion over a CallExpr's
// argument words strictly for L3 inspection. It returns (expanded, true) only
// if at least one word contained a valid Bash BraceExp.
func expandWordsBraces(words []*syntax.Word) ([]ResolvedWord, bool) {
	hasAnyBrace := false
	for _, w := range words {
		if wordHasBraceExp(w) {
			hasAnyBrace = true
			break
		}
	}
	if !hasAnyBrace {
		return nil, false
	}

	out := make([]ResolvedWord, 0, len(words)*2)
	for _, w := range words {
		exp, ok := expandWordBraces(w)
		if !ok {
			out = append(out, ResolveWord(w))
		} else {
			out = append(out, exp...)
		}
		if len(out) >= maxExpandedArgs {
			return out[:maxExpandedArgs], true
		}
	}
	return out, true
}

func wordHasBraceExp(w *syntax.Word) bool {
	cp := SplitBracesCopy(w)
	if cp == nil {
		return false
	}
	for _, p := range cp.Parts {
		if _, ok := p.(*syntax.BraceExp); ok {
			return true
		}
	}
	return false
}

func expandWordBraces(w *syntax.Word) ([]ResolvedWord, bool) {
	cp := SplitBracesCopy(w)
	if cp == nil {
		return nil, false
	}
	hasBrace := false
	for _, p := range cp.Parts {
		if _, ok := p.(*syntax.BraceExp); ok {
			hasBrace = true
			break
		}
	}
	if !hasBrace {
		return nil, false
	}

	rawOrig := PrintNode(w)
	results := expandWordPartsBraces(cp.Parts, 0)
	if len(results) == 0 {
		return nil, false
	}
	out := make([]ResolvedWord, 0, len(results))
	for _, r := range results {
		// In Bash, an unquoted completely empty brace branch (e.g. `{rm,}`)
		// produces no word at all.
		if r.Literal == "" && !r.Quoted && !r.HasParamExp && !r.HasDynamic {
			continue
		}
		if r.Raw == "" {
			r.Raw = rawOrig
		}
		out = append(out, r)
	}
	return out, true
}

func expandWordPartsBraces(parts []syntax.WordPart, depth int) []ResolvedWord {
	if depth > 4 {
		return nil
	}
	acc := []ResolvedWord{{}}
	for _, part := range parts {
		var segs []ResolvedWord
		switch p := part.(type) {
		case *syntax.BraceExp:
			if p.Sequence {
				// For sequence ranges like {1..1000}, inspect boundary endpoints
				// and preserve HasBrace so root-level /{1..1000} stays L3 without
				// allocating huge slices.
				for idx, elem := range p.Elems {
					if idx >= 2 {
						break
					}
					w := ResolveWord(elem)
					w.HasBrace = true
					segs = append(segs, w)
				}
			} else {
				for _, elem := range p.Elems {
					if elem == nil || len(elem.Parts) == 0 {
						segs = append(segs, ResolvedWord{})
						continue
					}
					sub := expandWordPartsBraces(elem.Parts, depth+1)
					if len(sub) == 0 {
						segs = append(segs, ResolveWord(elem))
					} else {
						segs = append(segs, sub...)
					}
					if len(segs) >= maxBraceExpansions {
						segs = segs[:maxBraceExpansions]
						break
					}
				}
			}
		default:
			segs = []ResolvedWord{ResolveWord(&syntax.Word{Parts: []syntax.WordPart{part}})}
		}
		if len(segs) == 0 {
			continue
		}
		next := make([]ResolvedWord, 0, min(len(acc)*len(segs), maxBraceExpansions))
		for _, a := range acc {
			for _, b := range segs {
				next = append(next, concatResolvedWord(a, b))
				if len(next) >= maxBraceExpansions {
					break
				}
			}
			if len(next) >= maxBraceExpansions {
				break
			}
		}
		acc = next
	}
	return acc
}

func concatResolvedWord(a, b ResolvedWord) ResolvedWord {
	out := ResolvedWord{
		Literal:     a.Literal + b.Literal,
		ScriptText:  a.ScriptText + b.ScriptText,
		HasParamExp: a.HasParamExp || b.HasParamExp,
		HasDynamic:  a.HasDynamic || b.HasDynamic,
		HasGlob:     a.HasGlob || b.HasGlob,
		HasBrace:    a.HasBrace || b.HasBrace,
		Quoted:      a.Quoted || b.Quoted,
	}
	if a.HasParamExp || a.HasDynamic {
		out.StaticPrefix = a.StaticPrefix
	} else {
		out.StaticPrefix = a.StaticPrefix + b.StaticPrefix
	}
	out.Raw = out.Literal
	return out
}

// IsLongOptPrefix reports whether tok (without "=value") is a GNU getopt_long
// unambiguous abbreviation or exact match of fullOpt (at least 3 chars, e.g. "--r").
func IsLongOptPrefix(tok, fullOpt string) bool {
	return IsLongOptPrefixMin(tok, fullOpt, 3)
}

// IsLongOptPrefixMin reports whether tok is at least minLen bytes, starts with
// "--", and is a prefix of fullOpt.
func IsLongOptPrefixMin(tok, fullOpt string, minLen int) bool {
	return len(tok) >= minLen && strings.HasPrefix(tok, "--") && strings.HasPrefix(fullOpt, tok)
}

// MatchesLongValFlag reports whether tok matches any flag in longValFlags
// either exactly or as a GNU getopt_long prefix of length >= 4.
func MatchesLongValFlag(tok string, longValFlags map[string]bool) bool {
	if len(longValFlags) == 0 || !strings.HasPrefix(tok, "--") {
		return false
	}
	if longValFlags[tok] {
		return true
	}
	if len(tok) < 4 {
		return false
	}
	for k := range longValFlags {
		if strings.HasPrefix(k, tok) {
			return true
		}
	}
	return false
}

// cmdBaseName extracts the POSIX basename of a resolved command token.
func cmdBaseName(lit string) string {
	if lit == "" {
		return ""
	}
	return path.Base(lit)
}

// FormatCommandSummary formats resolved command arguments into a bounded summary string.
func FormatCommandSummary(args []ResolvedWord) string {
	if len(args) == 0 {
		return ""
	}
	parts := make([]string, 0, len(args))
	for _, a := range args {
		if a.Raw != "" {
			parts = append(parts, a.Raw)
		} else {
			parts = append(parts, a.Literal)
		}
	}
	s := strings.Join(parts, " ")
	if len(s) > maxMatchedCommandLen {
		return s[:maxMatchedCommandLen] + "..."
	}
	return s
}

// isEnvAssignmentLiteral checks whether s has the form NAME=VALUE where NAME
// is a valid POSIX shell identifier.
func isEnvAssignmentLiteral(s string) bool {
	eq := strings.IndexByte(s, '=')
	if eq <= 0 {
		return false
	}
	return isShellIdentifier(s[:eq])
}

func isShellIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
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

// consumeWrapperOptions skips option tokens for a command wrapper, honoring
// single-letter value-taking flags (both attached like -uroot and separate like
// -u root), long value-taking flags (--user=root and --user root), and '--'.
// Returns the index of the first non-option argument.
func consumeWrapperOptions(args []ResolvedWord, start int, shortValFlags map[byte]bool, longValFlags map[string]bool) int {
	i := start
	for i < len(args) {
		tok := args[i].Literal
		if tok == "--" {
			return i + 1
		}
		if len(tok) < 2 || tok[0] != '-' {
			return i
		}
		if strings.HasPrefix(tok, "--") {
			if strings.ContainsRune(tok, '=') {
				i++
				continue
			}
			if MatchesLongValFlag(tok, longValFlags) {
				i += 2
			} else {
				i++
			}
			continue
		}
		// Short option or cluster like -nu root / -uroot.
		consumedNext := false
		for j := 1; j < len(tok); j++ {
			if shortValFlags[tok[j]] {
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
	return i
}

// unwrapCommandArgs peels off known prefix wrappers (sudo, env, timeout, nice,
// ionice, stdbuf, chroot, command, builtin, exec, nohup, setsid, busybox, doas,
// pkexec) in a bounded loop for L3 deep inspection. Any scripts passed via
// `env -S` / `env --split-string` are returned in extraScripts for recursive L3
// AST inspection. If a wrapper changes directory (e.g. `env -C /`), cwdOut
// reflects the updated working directory.
func unwrapCommandArgs(args []ResolvedWord, cwd string) (unwrapped []ResolvedWord, extraScripts []string, cwdOut string) {
	cur := args
	cwdOut = cwd
	for iter := 0; iter < maxWrapperUnwrapDepth && len(cur) > 0; iter++ {
		if cur[0].HasParamExp || cur[0].HasDynamic {
			break
		}
		base := cmdBaseName(cur[0].Literal)
		switch base {
		case "sudo":
			idx := 1
			for idx < len(cur) {
				tok := cur[idx].Literal
				if tok == "--" {
					idx++
					break
				}
				if len(tok) < 2 || tok[0] != '-' {
					break
				}
				if tok == "-D" || IsLongOptPrefixMin(tok, "--chdir", 4) {
					if idx+1 < len(cur) {
						if !cur[idx+1].HasParamExp && !cur[idx+1].HasDynamic {
							cwdOut = resolveCDTarget(cwdOut, cur[idx+1].Literal)
						} else {
							cwdOut = ""
						}
						idx += 2
					} else {
						idx++
					}
					continue
				}
				if eq := strings.IndexByte(tok, '='); eq > 0 && IsLongOptPrefixMin(tok[:eq], "--chdir", 4) {
					if !cur[idx].HasParamExp && !cur[idx].HasDynamic {
						cwdOut = resolveCDTarget(cwdOut, tok[eq+1:])
					} else {
						cwdOut = ""
					}
					idx++
					continue
				}
				if strings.HasPrefix(tok, "--") {
					if !strings.ContainsRune(tok, '=') {
						sudoLongVal := map[string]bool{
							"--user": true, "--group": true, "--close-from": true,
							"--host": true, "--prompt": true, "--role": true, "--type": true,
							"--command-timeout": true, "--other-user": true, "--chroot": true,
						}
						if MatchesLongValFlag(tok, sudoLongVal) {
							idx += 2
							continue
						}
					}
					idx++
					continue
				}
				// Single-token short option cluster for sudo.
				sudoShortVal := map[byte]bool{
					'u': true, 'g': true, 'C': true, 'h': true,
					'p': true, 'r': true, 't': true, 'T': true, 'U': true, 'R': true,
				}
				consumedNext := false
				for j := 1; j < len(tok); j++ {
					ch := tok[j]
					if ch == 'D' {
						if j+1 < len(tok) {
							if !cur[idx].HasParamExp && !cur[idx].HasDynamic {
								cwdOut = resolveCDTarget(cwdOut, tok[j+1:])
							} else {
								cwdOut = ""
							}
						} else if idx+1 < len(cur) {
							if !cur[idx+1].HasParamExp && !cur[idx+1].HasDynamic {
								cwdOut = resolveCDTarget(cwdOut, cur[idx+1].Literal)
							} else {
								cwdOut = ""
							}
							consumedNext = true
						}
						break
					}
					if sudoShortVal[ch] {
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
			for idx < len(cur) && isEnvAssignmentLiteral(cur[idx].Literal) {
				idx++
			}
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		case "env":
			idx := 1
			for idx < len(cur) {
				tok := cur[idx].Literal
				if tok == "--" {
					idx++
					break
				}
				if tok == "-" {
					idx++
					continue
				}
				if tok == "-S" || IsLongOptPrefixMin(tok, "--split-string", 4) {
					if idx+1 < len(cur) {
						extraScripts = append(extraScripts, cur[idx+1].ScriptText)
						idx += 2
					} else {
						idx++
					}
					continue
				}
				if eq := strings.IndexByte(cur[idx].StaticPrefix, '='); eq > 0 && IsLongOptPrefixMin(cur[idx].StaticPrefix[:eq], "--split-string", 4) {
					extraScripts = append(extraScripts, cur[idx].ScriptText[eq+1:])
					idx++
					continue
				}
				if strings.HasPrefix(cur[idx].StaticPrefix, "-S") && len(cur[idx].ScriptText) > 2 {
					extraScripts = append(extraScripts, cur[idx].ScriptText[2:])
					idx++
					continue
				}
				if tok == "-C" || IsLongOptPrefixMin(tok, "--chdir", 4) {
					if idx+1 < len(cur) {
						if !cur[idx+1].HasParamExp && !cur[idx+1].HasDynamic {
							cwdOut = resolveCDTarget(cwdOut, cur[idx+1].Literal)
						} else {
							cwdOut = ""
						}
						idx += 2
					} else {
						idx++
					}
					continue
				}
				if eq := strings.IndexByte(tok, '='); eq > 0 && IsLongOptPrefixMin(tok[:eq], "--chdir", 4) {
					if !cur[idx].HasParamExp && !cur[idx].HasDynamic {
						cwdOut = resolveCDTarget(cwdOut, tok[eq+1:])
					} else {
						cwdOut = ""
					}
					idx++
					continue
				}
				if strings.HasPrefix(tok, "-C") && len(tok) > 2 {
					if !cur[idx].HasParamExp && !cur[idx].HasDynamic {
						cwdOut = resolveCDTarget(cwdOut, tok[2:])
					} else {
						cwdOut = ""
					}
					idx++
					continue
				}
				if len(tok) >= 2 && tok[0] == '-' {
					if strings.HasPrefix(tok, "--") {
						if !strings.ContainsRune(tok, '=') && (IsLongOptPrefixMin(tok, "--unset", 4) || IsLongOptPrefixMin(tok, "--argv0", 4)) {
							idx += 2
						} else {
							idx++
						}
						continue
					}
					// Single-token short option cluster for env.
					consumedNext := false
					for j := 1; j < len(tok); j++ {
						ch := tok[j]
						if ch == 'S' {
							if j+1 < len(cur[idx].ScriptText) {
								extraScripts = append(extraScripts, cur[idx].ScriptText[j+1:])
							} else if idx+1 < len(cur) {
								extraScripts = append(extraScripts, cur[idx+1].ScriptText)
								consumedNext = true
							}
							break
						}
						if ch == 'C' {
							if j+1 < len(tok) {
								if !cur[idx].HasParamExp && !cur[idx].HasDynamic {
									cwdOut = resolveCDTarget(cwdOut, tok[j+1:])
								} else {
									cwdOut = ""
								}
							} else if idx+1 < len(cur) {
								if !cur[idx+1].HasParamExp && !cur[idx+1].HasDynamic {
									cwdOut = resolveCDTarget(cwdOut, cur[idx+1].Literal)
								} else {
									cwdOut = ""
								}
								consumedNext = true
							}
							break
						}
						if ch == 'u' || ch == 'a' {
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
				if isEnvAssignmentLiteral(tok) {
					idx++
					continue
				}
				break
			}
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		case "timeout":
			idx := consumeWrapperOptions(cur, 1,
				map[byte]bool{'k': true, 's': true},
				map[string]bool{"--kill-after": true, "--signal": true},
			)
			// Skip the mandatory DURATION positional argument.
			idx++
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		case "nice":
			idx := consumeWrapperOptions(cur, 1,
				map[byte]bool{'n': true},
				map[string]bool{"--adjustment": true},
			)
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		case "ionice":
			idx := consumeWrapperOptions(cur, 1,
				map[byte]bool{'c': true, 'n': true, 'p': true, 'P': true, 'u': true},
				map[string]bool{"--class": true, "--classdata": true, "--pid": true, "--pgid": true, "--uid": true},
			)
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		case "stdbuf":
			idx := consumeWrapperOptions(cur, 1,
				map[byte]bool{'i': true, 'o': true, 'e': true},
				map[string]bool{"--input": true, "--output": true, "--error": true},
			)
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		case "chroot":
			idx := consumeWrapperOptions(cur, 1,
				nil,
				map[string]bool{"--userspec": true, "--groups": true},
			)
			// Skip the mandatory NEWROOT positional argument.
			idx++
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		case "command":
			idx := consumeWrapperOptions(cur, 1, nil, nil)
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		case "builtin":
			idx := 1
			if idx < len(cur) && cur[idx].Literal == "--" {
				idx++
			}
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		case "exec":
			idx := consumeWrapperOptions(cur, 1, map[byte]bool{'a': true}, nil)
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		case "nohup", "setsid":
			idx := consumeWrapperOptions(cur, 1, nil, nil)
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		case "busybox":
			if len(cur) < 2 {
				return cur, extraScripts, cwdOut
			}
			cur = cur[1:]

		case "doas":
			idx := consumeWrapperOptions(cur, 1, map[byte]bool{'u': true, 'C': true}, nil)
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		case "pkexec":
			idx := consumeWrapperOptions(cur, 1, nil, map[string]bool{"--user": true})
			if idx >= len(cur) {
				return cur, extraScripts, cwdOut
			}
			cur = cur[idx:]

		default:
			return cur, extraScripts, cwdOut
		}
	}
	return cur, extraScripts, cwdOut
}

// resolveCDTarget updates a tracked POSIX working directory after `cd <target>`.
func resolveCDTarget(cwd, target string) string {
	if target == "" || target == "-" || target == "~" || strings.HasPrefix(target, "~/") {
		return ""
	}
	if path.IsAbs(target) {
		return path.Clean(target)
	}
	if cwd == "" {
		return ""
	}
	return path.Clean(path.Join(cwd, target))
}
