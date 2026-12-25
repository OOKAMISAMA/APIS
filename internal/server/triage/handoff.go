package triage

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// HandoffMetaKind is the structured metadata kind persisted on the system
// handoff context message, isomorphic with Web Handoff in internal/server/api.
const HandoffMetaKind = "triage_handoff"

// DefaultMaxHandoffSessionNodes matches the Web Workbench session node ceiling.
const DefaultMaxHandoffSessionNodes = 10

var handoffColorTokens = []string{
	"blue",
	"purple",
	"cyan",
	"emerald",
	"amber",
	"rose",
	"indigo",
	"teal",
	"orange",
	"pink",
}

// HandoffContextMeta is the structured metadata JSON stored on a pre-populated
// system handoff message (ToolCallsJSON) for Workbench rendering without
// triggering automatic LLM inference.
type HandoffContextMeta struct {
	Kind             string                 `json:"kind"`
	TriageID         string                 `json:"triage_id"`
	OriginKind       store.TriageOriginKind `json:"origin_kind"`
	ActorLabel       string                 `json:"actor_label,omitempty"`
	Status           store.TriageRunStatus  `json:"status"`
	Objective        string                 `json:"objective"`
	NodeIDs          []string               `json:"node_ids"`
	BoundNodeIDs     []string               `json:"bound_node_ids"`
	MissingNodeIDs   []string               `json:"missing_node_ids,omitempty"`
	SummaryMarkdown  string                 `json:"summary_markdown"`
	EvidenceExecIDs  []string               `json:"evidence_exec_ids"`
	SuggestedActions []SuggestedAction      `json:"suggested_actions"`
	StepsUsed        int                    `json:"steps_used"`
	MaxSteps         int                    `json:"max_steps"`
	DurationMS       int64                  `json:"duration_ms"`
}

// NewHandoffPayloadBuilder returns a pure in-memory store.TriageHandoffBuildPayload
// callback that builds a Workbench session, deterministic color-coded node
// bindings, and a kind:"triage_handoff" system message strictly isomorphic with
// the Web Handoff endpoint (0 AI inference, no DB/network I/O inside callback).
func NewHandoffPayloadBuilder(now time.Time) store.TriageHandoffBuildPayload {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	return func(
		run *store.TriageRun,
		origNodeIDs []string,
		validNodeIDs []string,
		missingNodeIDs []string,
		evidenceExecIDs []string,
	) (*store.Session, []*store.SessionNode, *store.Message, error) {
		sessID, err := newPrefixedRandomID("sess_")
		if err != nil {
			return nil, nil, nil, fmt.Errorf("generate handoff session id: %w", err)
		}
		msgID, err := newPrefixedRandomID("msg_")
		if err != nil {
			return nil, nil, nil, fmt.Errorf("generate handoff message id: %w", err)
		}

		sess := &store.Session{
			ID:          sessID,
			Title:       buildHandoffSessionTitle(run.Objective, run.ID),
			TitleSource: store.SessionTitleSourceManual,
			CreatedAt:   now,
			UpdatedAt:   now,
		}

		var bindings []*store.SessionNode
		if len(validNodeIDs) > 0 {
			usedColors := make(map[string]bool, len(validNodeIDs))
			bindings = make([]*store.SessionNode, 0, len(validNodeIDs))
			for _, nid := range validNodeIDs {
				bindings = append(bindings, &store.SessionNode{
					SessionID:  sessID,
					NodeID:     nid,
					ColorToken: pickNextHandoffColor(usedColors),
					AddedAt:    now,
				})
			}
		}

		var actions []SuggestedAction
		if raw := strings.TrimSpace(run.SuggestedActionsJSON); raw != "" && raw != "[]" && raw != "null" {
			if unmarshalErr := json.Unmarshal([]byte(raw), &actions); unmarshalErr != nil {
				actions = []SuggestedAction{}
			}
		}
		if actions == nil {
			actions = []SuggestedAction{}
		}
		if origNodeIDs == nil {
			origNodeIDs = []string{}
		}
		if validNodeIDs == nil {
			validNodeIDs = []string{}
		}
		if evidenceExecIDs == nil {
			evidenceExecIDs = []string{}
		}

		handoffMeta := HandoffContextMeta{
			Kind:             HandoffMetaKind,
			TriageID:         run.ID,
			OriginKind:       run.OriginKind,
			ActorLabel:       run.ActorLabel,
			Status:           run.Status,
			Objective:        run.Objective,
			NodeIDs:          origNodeIDs,
			BoundNodeIDs:     validNodeIDs,
			MissingNodeIDs:   missingNodeIDs,
			SummaryMarkdown:  run.SummaryMarkdown,
			EvidenceExecIDs:  evidenceExecIDs,
			SuggestedActions: actions,
			StepsUsed:        run.StepsUsed,
			MaxSteps:         run.MaxSteps,
			DurationMS:       run.DurationMS,
		}
		metaRaw, err := json.Marshal(handoffMeta)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("encode handoff metadata: %w", err)
		}

		content := formatHandoffContextMarkdown(handoffMeta)
		blocksRaw, err := json.Marshal(wire.MessageBlocksEnvelope{
			Version: 1,
			Blocks: []wire.ContentBlock{
				{Type: wire.BlockTypeText, Text: content},
			},
		})
		if err != nil {
			return nil, nil, nil, fmt.Errorf("encode handoff message blocks: %w", err)
		}

		msg := &store.Message{
			ID:            msgID,
			SessionID:     sessID,
			Role:          store.RoleSystem,
			Content:       content,
			ToolCallsJSON: string(metaRaw),
			BlocksJSON:    string(blocksRaw),
			CreatedAt:     now,
		}
		return sess, bindings, msg, nil
	}
}

func pickNextHandoffColor(used map[string]bool) string {
	for _, token := range handoffColorTokens {
		if !used[token] {
			used[token] = true
			return token
		}
	}
	return handoffColorTokens[len(used)%len(handoffColorTokens)]
}

func buildHandoffSessionTitle(objective, triageID string) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(objective)), " ")
	if clean == "" {
		return "排障交接: " + triageID
	}
	runes := []rune(clean)
	if len(runes) > 48 {
		clean = string(runes[:48]) + "…"
	}
	return "排障交接: " + clean
}

func formatHandoffContextMarkdown(meta HandoffContextMeta) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### 来源：自主排障 `%s`（%s）\n\n", meta.TriageID, meta.Status)
	fmt.Fprintf(&b, "**排障目标**：%s\n", meta.Objective)
	if len(meta.BoundNodeIDs) > 0 {
		fmt.Fprintf(&b, "**已绑定节点**：%s\n", strings.Join(meta.BoundNodeIDs, ", "))
	} else {
		b.WriteString("**已绑定节点**：无（原节点已删除，请手动添加节点）\n")
	}
	if len(meta.MissingNodeIDs) > 0 {
		fmt.Fprintf(&b, "**已跳过不存在节点**：%s\n", strings.Join(meta.MissingNodeIDs, ", "))
	}

	summary := strings.TrimSpace(meta.SummaryMarkdown)
	if summary != "" {
		b.WriteString("\n#### 根因诊断摘要\n")
		b.WriteString(summary)
		b.WriteByte('\n')
	}

	if len(meta.EvidenceExecIDs) > 0 {
		b.WriteString("\n#### 只读证据索引 (`evidence_exec_ids`)\n")
		for _, id := range meta.EvidenceExecIDs {
			fmt.Fprintf(&b, "- `%s`\n", id)
		}
	}

	if len(meta.SuggestedActions) > 0 {
		b.WriteString("\n#### 建议修复操作清单（只读参考，未自动执行）\n")
		for _, act := range meta.SuggestedActions {
			fmt.Fprintf(&b, "- 节点 `%s`：`%s`", act.NodeID, act.Command)
			if strings.TrimSpace(act.RiskHint) != "" {
				fmt.Fprintf(&b, " [%s]", strings.TrimSpace(act.RiskHint))
			}
			if strings.TrimSpace(act.Reason) != "" {
				fmt.Fprintf(&b, " — %s", strings.TrimSpace(act.Reason))
			}
			b.WriteByte('\n')
		}
	}

	b.WriteString("\n> 以上为自主排障交接的只读上下文。请审阅后按需发出修复指令，所有 L2/L3 变更均需经人工审批。")
	return strings.TrimSpace(b.String())
}
