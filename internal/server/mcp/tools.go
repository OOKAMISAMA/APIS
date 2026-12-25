package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// Tool names exposed by the APIS MCP gateway.
const (
	ToolNameListNodes       = "apis_list_nodes"
	ToolNameExecReadonly    = "apis_exec_readonly"
	ToolNameExecMutate      = "apis_exec_mutate"
	ToolNameGetExecStatus   = "apis_get_exec_status"
	ToolNameCancelExec      = "apis_cancel_exec"
	ToolNameSearchHistory   = "apis_search_history"
	ToolNameListSkills      = "apis_list_skills"
	ToolNameGetSkill        = "apis_get_skill"
	ToolNameDelegateTriage  = "apis_delegate_triage"
	ToolNameGetTriageStatus = "apis_get_triage_status"
	ToolNameCancelTriage    = "apis_cancel_triage"
	ToolNameListCronJobs    = "apis_list_cron_jobs"
	ToolNameListCronRuns    = "apis_list_cron_runs"
)

var allToolDefinitions = []ToolDefinition{
	{
		Name:        ToolNameCancelExec,
		Description: "Cancel a pending_approval or running external command execution owned by the current service token (triggers remote PGID process-group termination when running).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"exec_id": map[string]any{
					"type":        "string",
					"description": "Execution ID (ext_...) owned by the current service token.",
				},
				"reason": map[string]any{
					"type":        "string",
					"description": "Optional cancellation reason for the audit log.",
				},
			},
			"required":             []string{"exec_id"},
			"additionalProperties": false,
		},
	},
	{
		Name:        ToolNameCancelTriage,
		Description: "Cancel a running autonomous L1 triage task owned by the current service token (cascades remote PGID process-group termination). Terminal runs return idempotently.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"triage_id": map[string]any{
					"type":        "string",
					"description": "Triage run ID (trg_...) owned by the current service token.",
				},
			},
			"required":             []string{"triage_id"},
			"additionalProperties": false,
		},
	},
	{
		Name:        ToolNameDelegateTriage,
		Description: "Delegate a multi-node autonomous L1 read-only troubleshooting investigation to APIS. Strictly read-only (L2/L3 commands are hard-blocked), returns structured diagnosis summary, evidence exec IDs, read-only suggested actions, and a Web audit link.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node_ids": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"minItems":    1,
					"maxItems":    5,
					"description": "Target managed node IDs (1..5), all within the token's node_scope_ids.",
				},
				"objective": map[string]any{
					"type":        "string",
					"minLength":   1,
					"maxLength":   500,
					"description": "Clear diagnostic objective (1..500 characters).",
				},
				"skill_slugs": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"maxItems":    3,
					"description": "Optional 0..3 enabled Ops Skill slugs to preload into the triage subagent.",
				},
				"idempotency_key": map[string]any{
					"type":        "string",
					"minLength":   16,
					"maxLength":   64,
					"description": "Optional 16..64 char ASCII idempotency key to prevent duplicate triage runs on retries.",
				},
				"max_steps": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     12,
					"description": "Optional maximum ReAct reasoning steps (1..12, default 8).",
				},
				"timeout_sec": map[string]any{
					"type":        "integer",
					"minimum":     15,
					"maximum":     180,
					"description": "Optional total triage timeout in seconds (15..180, default 120).",
				},
				"wait_ms": map[string]any{
					"type":        "integer",
					"minimum":     0,
					"maximum":     30000,
					"description": "Optional bounded wait in milliseconds for fast completion before returning (0..30000, default 15000).",
				},
			},
			"required":             []string{"node_ids", "objective"},
			"additionalProperties": false,
		},
	},
	{
		Name:        ToolNameExecMutate,
		Description: "Propose an L2 state-changing shell command on an authorized node (requires max_risk_level=L2). Subject to AST risk classification, L3 red-line blocking, idempotency protection, and the token's L2 approval policy.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node_id": map[string]any{
					"type":        "string",
					"description": "Target managed node ID within the token's node_scope_ids.",
				},
				"command": map[string]any{
					"type":        "string",
					"description": "Shell command to execute.",
				},
				"reason": map[string]any{
					"type":        "string",
					"description": "Human-readable operational reason recorded in the audit trail.",
				},
				"idempotency_key": map[string]any{
					"type":        "string",
					"minLength":   16,
					"maxLength":   64,
					"description": "Optional 16-64 char ASCII idempotency key to prevent duplicate execution on retries.",
				},
				"timeout_sec": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     120,
					"description": "Optional remote execution timeout in seconds (1..120, default 30).",
				},
				"wait_ms": map[string]any{
					"type":        "integer",
					"minimum":     0,
					"maximum":     30000,
					"description": "Optional bounded wait in milliseconds for immediate execution results (0..30000, default 15000).",
				},
			},
			"required":             []string{"node_id", "command", "reason"},
			"additionalProperties": false,
		},
	},
	{
		Name:        ToolNameExecReadonly,
		Description: "Execute an L1 read-only diagnostic shell command on an authorized node. Any L2 mutation or L3 red-line command is unconditionally rejected by the server AST guard.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node_id": map[string]any{
					"type":        "string",
					"description": "Target managed node ID within the token's node_scope_ids.",
				},
				"command": map[string]any{
					"type":        "string",
					"description": "Read-only L1 shell command to execute.",
				},
				"reason": map[string]any{
					"type":        "string",
					"description": "Human-readable diagnostic reason recorded in the audit trail.",
				},
				"timeout_sec": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     120,
					"description": "Optional remote execution timeout in seconds (1..120, default 30).",
				},
				"wait_ms": map[string]any{
					"type":        "integer",
					"minimum":     0,
					"maximum":     30000,
					"description": "Optional bounded wait in milliseconds for execution completion (0..30000, default 15000).",
				},
			},
			"required":             []string{"node_id", "command", "reason"},
			"additionalProperties": false,
		},
	},
	{
		Name:        ToolNameGetExecStatus,
		Description: "Fetch the latest status, exit code, and incremental output of an external execution owned by the current service token.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"exec_id": map[string]any{
					"type":        "string",
					"description": "Execution ID (ext_...) owned by the current service token.",
				},
				"output_offset": map[string]any{
					"type":        "integer",
					"minimum":     0,
					"description": "Optional non-negative UTF-8 byte offset for incremental output polling (default 0).",
				},
			},
			"required":             []string{"exec_id"},
			"additionalProperties": false,
		},
	},
	{
		Name:        ToolNameGetSkill,
		Description: "Fetch the full Markdown SOP body and metadata of an enabled Ops Skill by slug. Disabled or non-existent slugs uniformly return SKILL_NOT_FOUND.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"slug": map[string]any{
					"type":        "string",
					"description": "Unique lowercase kebab-case slug of an enabled Ops Skill.",
				},
			},
			"required":             []string{"slug"},
			"additionalProperties": false,
		},
	},
	{
		Name:        ToolNameGetTriageStatus,
		Description: "Fetch the latest status, step progress, token usage, diagnostic summary, evidence exec IDs, and suggested read-only actions of a delegated triage run owned by the current service token.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"triage_id": map[string]any{
					"type":        "string",
					"description": "Triage run ID (trg_...) owned by the current service token.",
				},
			},
			"required":             []string{"triage_id"},
			"additionalProperties": false,
		},
	},
	{
		Name:        ToolNameListCronJobs,
		Description: "List scheduled read-only cron triage jobs whose target nodes are strictly a subset of the current service token's node_scope_ids.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"enabled_only": map[string]any{
					"type":        "boolean",
					"description": "Optional flag to return only currently enabled cron triage jobs.",
				},
			},
			"additionalProperties": false,
		},
	},
	{
		Name:        ToolNameListCronRuns,
		Description: "List historical scheduled cron triage runs whose target nodes are strictly a subset of the current service token's node_scope_ids.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cron_job_id": map[string]any{
					"type":        "string",
					"description": "Optional cron job ID (crn_...) filter. Out-of-scope or unknown IDs uniformly return an empty list.",
				},
				"severity": map[string]any{
					"type":        "string",
					"enum":        []string{"healthy", "warning", "critical"},
					"description": "Optional severity filter (healthy, warning, or critical).",
				},
				"limit": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     20,
					"description": "Optional maximum number of runs to return (1..20, default 10).",
				},
			},
			"additionalProperties": false,
		},
	},
	{
		Name:        ToolNameListNodes,
		Description: "List managed nodes within the current service token's node_scope_ids along with live status, OS/Arch, tags, metrics, agent version, and last heartbeat.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"status_filter": map[string]any{
					"type":        "string",
					"enum":        []string{"all", "online", "offline"},
					"description": "Optional availability filter (default: all).",
				},
			},
			"additionalProperties": false,
		},
	},
	{
		Name:        ToolNameListSkills,
		Description: "List enabled Ops Skills metadata (slug, name, description, tags, updated_at) without Markdown bodies. Supports optional tag and query filtering.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tag": map[string]any{
					"type":        "string",
					"description": "Optional case-insensitive exact tag filter.",
				},
				"query": map[string]any{
					"type":        "string",
					"description": "Optional case-insensitive substring filter over slug, name, description, and tags.",
				},
			},
			"additionalProperties": false,
		},
	},
	{
		Name:        ToolNameSearchHistory,
		Description: "Search historical troubleshooting sessions strictly scoped to nodes within the current service token's node_scope_ids.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "Search query keywords (1..200 chars, max 8 terms).",
				},
				"node_id": map[string]any{
					"type":        "string",
					"description": "Optional node ID filter (must be inside the token's node_scope_ids).",
				},
				"limit": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     20,
					"description": "Optional maximum number of sessions to return (1..20, default 10).",
				},
			},
			"required":             []string{"query"},
			"additionalProperties": false,
		},
	},
}

// VisibleToolsForToken dynamically prunes the tool catalog according to tok's
// capabilities and max_risk_level, returning results sorted in deterministic
// ASCII ascending order by tool name.
func VisibleToolsForToken(tok *store.ServiceToken) []ToolDefinition {
	if tok == nil {
		return []ToolDefinition{}
	}

	hasNodesRead := tok.HasCapability(store.ServiceTokenCapNodesRead)
	hasExecPropose := tok.HasCapability(store.ServiceTokenCapExecPropose)
	hasAuditRead := tok.HasCapability(store.ServiceTokenCapAuditRead)
	hasHistorySearch := tok.HasCapability(store.ServiceTokenCapHistorySearch)
	hasSkillsRead := tok.HasCapability(store.ServiceTokenCapSkillsRead)
	hasTriageDelegate := tok.HasCapability(store.ServiceTokenCapTriageDelegate)
	hasCronRead := tok.HasCapability(store.ServiceTokenCapCronRead)
	allowMutate := hasExecPropose && tok.MaxRiskLevel == store.RiskLevelL2

	out := make([]ToolDefinition, 0, len(allToolDefinitions))
	for _, def := range allToolDefinitions {
		switch def.Name {
		case ToolNameListNodes:
			if !hasNodesRead {
				continue
			}
		case ToolNameExecReadonly, ToolNameCancelExec:
			if !hasExecPropose {
				continue
			}
		case ToolNameExecMutate:
			if !allowMutate {
				continue
			}
		case ToolNameGetExecStatus:
			if !hasExecPropose && !hasAuditRead {
				continue
			}
		case ToolNameSearchHistory:
			if !hasHistorySearch {
				continue
			}
		case ToolNameListSkills, ToolNameGetSkill:
			if !hasSkillsRead {
				continue
			}
		case ToolNameDelegateTriage, ToolNameCancelTriage:
			if !hasTriageDelegate {
				continue
			}
		case ToolNameGetTriageStatus:
			if !hasTriageDelegate && !hasAuditRead {
				continue
			}
		case ToolNameListCronJobs, ToolNameListCronRuns:
			if !hasCronRead && !hasAuditRead {
				continue
			}
		default:
			continue
		}
		out = append(out, def)
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

type listNodesArgs struct {
	StatusFilter string `json:"status_filter,omitempty"`
}

type getExecStatusArgs struct {
	ExecID       string `json:"exec_id"`
	OutputOffset int    `json:"output_offset,omitempty"`
}

type cancelExecArgs struct {
	ExecID string `json:"exec_id"`
	Reason string `json:"reason,omitempty"`
}

type getSkillArgs struct {
	Slug string `json:"slug"`
}

type triageIDArgs struct {
	TriageID string `json:"triage_id"`
}

func isKnownToolName(name string) bool {
	switch name {
	case ToolNameListNodes,
		ToolNameExecReadonly,
		ToolNameExecMutate,
		ToolNameGetExecStatus,
		ToolNameCancelExec,
		ToolNameSearchHistory,
		ToolNameListSkills,
		ToolNameGetSkill,
		ToolNameDelegateTriage,
		ToolNameGetTriageStatus,
		ToolNameCancelTriage,
		ToolNameListCronJobs,
		ToolNameListCronRuns:
		return true
	default:
		return false
	}
}

// decodeToolArgs decodes raw JSON tool arguments into dst, treating omitted or
// null arguments as an empty JSON object "{}" and rejecting non-objects or
// unknown fields.
func decodeToolArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = []byte("{}")
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("arguments must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("unexpected trailing content in arguments")
	}
	return nil
}

func requireToolCapability(tok *store.ServiceToken, toolName string) error {
	switch toolName {
	case ToolNameListNodes:
		return requireTokenCapability(tok, store.ServiceTokenCapNodesRead)
	case ToolNameExecReadonly, ToolNameExecMutate, ToolNameCancelExec:
		return requireTokenCapability(tok, store.ServiceTokenCapExecPropose)
	case ToolNameGetExecStatus:
		if tok == nil || (!tok.HasCapability(store.ServiceTokenCapExecPropose) && !tok.HasCapability(store.ServiceTokenCapAuditRead)) {
			return &ServiceError{
				HTTPStatus: http.StatusForbidden,
				Code:       CodeCapabilityForbidden,
				Message:    "service token lacks required capability (exec:propose or audit:read)",
				Hint:       "Grant exec:propose or audit:read to this service token.",
			}
		}
		return nil
	case ToolNameSearchHistory:
		return requireTokenCapability(tok, store.ServiceTokenCapHistorySearch)
	case ToolNameListSkills, ToolNameGetSkill:
		return requireTokenCapability(tok, store.ServiceTokenCapSkillsRead)
	case ToolNameDelegateTriage, ToolNameCancelTriage:
		return requireTokenCapability(tok, store.ServiceTokenCapTriageDelegate)
	case ToolNameGetTriageStatus:
		if tok == nil || (!tok.HasCapability(store.ServiceTokenCapTriageDelegate) && !tok.HasCapability(store.ServiceTokenCapAuditRead)) {
			return &ServiceError{
				HTTPStatus: http.StatusForbidden,
				Code:       CodeCapabilityForbidden,
				Message:    "service token lacks required capability (triage:delegate or audit:read)",
				Hint:       "Grant triage:delegate or audit:read to this service token.",
			}
		}
		return nil
	case ToolNameListCronJobs, ToolNameListCronRuns:
		if tok == nil || (!tok.HasCapability(store.ServiceTokenCapCronRead) && !tok.HasCapability(store.ServiceTokenCapAuditRead)) {
			return &ServiceError{
				HTTPStatus: http.StatusForbidden,
				Code:       CodeCapabilityForbidden,
				Message:    "service token lacks required capability (cron:read or audit:read)",
				Hint:       "Grant cron:read or audit:read to this service token.",
			}
		}
		return nil
	default:
		return nil
	}
}

func (h *Handler) invokeTool(
	ctx context.Context,
	tok *store.ServiceToken,
	toolName string,
	rawArgs json.RawMessage,
) (result any, invalidParams bool, err error) {
	name := strings.TrimSpace(toolName)
	if !isKnownToolName(name) {
		return nil, true, fmt.Errorf("unknown tool %q", toolName)
	}
	// Check token capability BEFORE decoding JSON arguments so callers lacking
	// required permissions uniformly receive CAPABILITY_FORBIDDEN even with
	// malformed arguments (preventing parameter-oracle responses).
	if capErr := requireToolCapability(tok, name); capErr != nil {
		return nil, false, capErr
	}

	switch name {
	case ToolNameListNodes:
		var args listNodesArgs
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.ListNodes(ctx, tok, args.StatusFilter)
		return res, false, serr

	case ToolNameExecReadonly:
		var args ExecReadonlyInput
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.ExecReadonly(ctx, tok, store.ExternalOriginMCP, args)
		return res, false, serr

	case ToolNameExecMutate:
		var args ExecMutateInput
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.ExecMutate(ctx, tok, store.ExternalOriginMCP, args)
		return res, false, serr

	case ToolNameGetExecStatus:
		var args getExecStatusArgs
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.GetExecStatus(ctx, tok, args.ExecID, args.OutputOffset)
		return res, false, serr

	case ToolNameCancelExec:
		var args cancelExecArgs
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.CancelExec(ctx, tok, args.ExecID, args.Reason)
		return res, false, serr

	case ToolNameSearchHistory:
		var args SearchHistoryInput
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.SearchHistory(ctx, tok, args)
		return res, false, serr

	case ToolNameListSkills:
		var args ListSkillsInput
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.ListSkills(ctx, tok, args)
		return res, false, serr

	case ToolNameGetSkill:
		var args getSkillArgs
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.GetSkill(ctx, tok, args.Slug)
		return res, false, serr

	case ToolNameDelegateTriage:
		var args DelegateTriageInput
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.DelegateTriage(ctx, tok, store.TriageOriginExternalMCP, args)
		return res, false, serr

	case ToolNameGetTriageStatus:
		var args triageIDArgs
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.GetTriageStatus(ctx, tok, args.TriageID)
		return res, false, serr

	case ToolNameCancelTriage:
		var args triageIDArgs
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.CancelTriage(ctx, tok, args.TriageID)
		return res, false, serr

	case ToolNameListCronJobs:
		var args ListCronJobsInput
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.ListCronJobs(ctx, tok, args)
		return res, false, serr

	case ToolNameListCronRuns:
		var args ListCronRunsInput
		if derr := decodeToolArgs(rawArgs, &args); derr != nil {
			return nil, true, derr
		}
		res, serr := h.service.ListCronRuns(ctx, tok, args)
		return res, false, serr

	default:
		return nil, true, fmt.Errorf("unknown tool %q", toolName)
	}
}
