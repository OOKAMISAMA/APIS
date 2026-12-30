package guard

import (
	"path"
	"strings"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
	"mvdan.cc/sh/v3/syntax"
)

const astSummaryDynamicMarker = "<dynamic>"

// extractASTSummary deterministically derives a bounded structural summary from
// already-parsed Bash AST statements without using regular expressions.
func extractASTSummary(command string, stmts []*syntax.Stmt) *ASTSummary {
	summary := &ASTSummary{
		HasComments: l3.HasASTComments(command),
		Redirects:   []ASTRedirect{},
		Commands:    []ASTCommand{},
	}

	if len(stmts) > 1 {
		summary.HasLogicalChain = true
	}

	for _, stmt := range stmts {
		summary.StmtCount += countChainStatements(stmt)
		walkSummaryNode(stmt, summary)
	}

	return summary
}

func countChainStatements(stmt *syntax.Stmt) int {
	if stmt == nil {
		return 0
	}
	if bin, ok := stmt.Cmd.(*syntax.BinaryCmd); ok {
		if bin.Op == syntax.AndStmt || bin.Op == syntax.OrStmt {
			return countChainStatements(bin.X) + countChainStatements(bin.Y)
		}
	}
	return 1
}

func walkSummaryNode(node syntax.Node, summary *ASTSummary) {
	if node == nil {
		return
	}
	syntax.Walk(node, func(n syntax.Node) bool {
		if n == nil {
			return false
		}
		switch v := n.(type) {
		case *syntax.BinaryCmd:
			switch v.Op {
			case syntax.Pipe, syntax.PipeAll:
				summary.HasPipe = true
			case syntax.AndStmt, syntax.OrStmt:
				summary.HasLogicalChain = true
			}
		case *syntax.Redirect:
			if len(summary.Redirects) < MaxASTSummaryRedirects {
				redir, trunc := summarizeRedirect(v)
				if trunc {
					summary.Truncated = true
				}
				summary.Redirects = append(summary.Redirects, redir)
			} else {
				summary.Truncated = true
				summary.OmittedRedirects++
			}
		case *syntax.CallExpr:
			if len(v.Args) > 0 {
				cmd, omittedArgs, argTrunc := summarizeCallExpr(v)
				if cmd.Name != astSummaryDynamicMarker && path.Base(cmd.Name) == "sudo" {
					summary.HasSudo = true
				}
				if len(summary.Commands) < MaxASTSummaryCommands {
					if omittedArgs > 0 {
						summary.Truncated = true
						summary.OmittedArgs += omittedArgs
					}
					if argTrunc {
						summary.Truncated = true
					}
					summary.Commands = append(summary.Commands, cmd)
				} else {
					summary.Truncated = true
					summary.OmittedCommands++
				}
			}
		}
		return true
	})
}

func summarizeRedirect(r *syntax.Redirect) (ASTRedirect, bool) {
	out := ASTRedirect{
		Op: r.Op.String(),
	}
	if r.N != nil {
		out.FD = r.N.Value
	}
	truncated := false
	switch r.Op {
	case syntax.Hdoc, syntax.DashHdoc:
		if r.Hdoc != nil {
			hw := l3.ResolveWord(r.Hdoc)
			if hw.HasParamExp || hw.HasDynamic {
				out.Target = astSummaryDynamicMarker
				return out, false
			}
		}
		if r.Word != nil {
			out.Target, truncated = summarizeWord(r.Word)
		} else {
			out.Target = "<heredoc>"
		}
	default:
		if r.Word != nil {
			out.Target, truncated = summarizeWord(r.Word)
		}
	}
	return out, truncated
}

func summarizeCallExpr(call *syntax.CallExpr) (ASTCommand, int, bool) {
	name, nameTrunc := summarizeWord(call.Args[0])
	totalArgs := len(call.Args) - 1
	argLimit := totalArgs
	omittedArgs := 0
	if argLimit > MaxASTSummaryArgsPerCommand {
		omittedArgs = totalArgs - MaxASTSummaryArgsPerCommand
		argLimit = MaxASTSummaryArgsPerCommand
	}
	args := make([]string, 0, argLimit)
	anyTrunc := nameTrunc
	for i := 1; i <= argLimit; i++ {
		s, trunc := summarizeWord(call.Args[i])
		if trunc {
			anyTrunc = true
		}
		args = append(args, s)
	}
	return ASTCommand{
		Name: name,
		Args: args,
	}, omittedArgs, anyTrunc
}

func summarizeWord(w *syntax.Word) (string, bool) {
	if w == nil {
		return "", false
	}
	rw := l3.ResolveWord(w)
	if rw.HasParamExp || rw.HasDynamic {
		return astSummaryDynamicMarker, false
	}
	return truncateUTF8Bytes(rw.Literal, MaxASTSummaryArgBytes)
}

func truncateUTF8Bytes(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	// Trim at a valid UTF-8 rune boundary without exceeding maxBytes.
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return strings.Clone(s[:end]), true
}
