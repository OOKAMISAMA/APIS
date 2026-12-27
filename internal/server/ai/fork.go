package ai

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// ErrInvalidForkBoundary is returned when a requested fork boundary message
// would sever an open assistant(tool_calls) <-> tool(tool_result) turn group
// or leave unresolved tool calls in the forked prefix.
var ErrInvalidForkBoundary = errors.New("ai: invalid fork boundary")

// ForkSlicePlan describes the validated canonical message prefix up to and
// including the requested fork boundary message.
type ForkSlicePlan struct {
	BoundaryIndex int
	BoundaryMsg   store.Message
	Slice         []store.Message
}

// ForkSnapshotState holds the L0 frozen system prompt snapshot, metadata JSON,
// and Rollup checkpoint fields computed for a forked session.
type ForkSnapshotState struct {
	SystemPromptSnapshot   string
	PromptSnapshotMetaJSON string
	RollupAnchorMessageID  string
	RollupSummaryText      string
	RollupPreserved        bool
}

// ValidateForkBoundary locates upToMessageID in messages ordered canonically by
// (created_at ASC, seq ASC, original order/rowid ASC) and verifies that no
// assistant tool_call_id declared in the prefix up to upToMessageID (inclusive)
// remains unclosed by a corresponding tool result message.
//
// Invariants enforced:
//   - Missing upToMessageID returns store.ErrNotFound.
//   - Selecting an assistant message that declares tool_calls directly returns
//     ErrInvalidForkBoundary.
//   - Selecting an intermediate tool result message in a multi-tool batch while
//     sibling tool_call_ids are still unclosed returns ErrInvalidForkBoundary.
//   - Selecting a corrupted/orphaned tool message that closes no declared
//     tool_call_id returns ErrInvalidForkBoundary.
//   - Valid boundaries include plain user messages, assistant messages without
//     unclosed tool_calls, the final closing tool result of a tool batch, and
//     system divider/handoff messages when no prior tool calls remain open.
func ValidateForkBoundary(messages []store.Message, upToMessageID string) (*ForkSlicePlan, error) {
	targetID := strings.TrimSpace(upToMessageID)
	if targetID == "" {
		return nil, fmt.Errorf("validate fork boundary: empty up_to_message_id: %w", store.ErrNotFound)
	}

	ordered := make([]store.Message, len(messages))
	copy(ordered, messages)
	slices.SortStableFunc(ordered, func(a, b store.Message) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.Seq, b.Seq)
	})

	boundaryIdx := -1
	for i := range ordered {
		if strings.TrimSpace(ordered[i].ID) == targetID {
			boundaryIdx = i
			break
		}
	}
	if boundaryIdx < 0 {
		return nil, fmt.Errorf("validate fork boundary: message %q: %w", targetID, store.ErrNotFound)
	}

	prefix := ordered[:boundaryIdx+1]
	declaredCalls := make(map[string]struct{})
	openToolCalls := make(map[string]int)

	for i := range prefix {
		msg := &prefix[i]
		switch msg.Role {
		case store.RoleAssistant:
			callIDs, err := extractForkAssistantToolCallIDs(msg)
			if err != nil {
				return nil, fmt.Errorf("validate fork boundary: message %q malformed tool_calls: %w", msg.ID, ErrInvalidForkBoundary)
			}
			for _, id := range callIDs {
				if _, dup := declaredCalls[id]; dup {
					return nil, fmt.Errorf("validate fork boundary: message %q declares duplicate tool_call_id %q: %w", msg.ID, id, ErrInvalidForkBoundary)
				}
				declaredCalls[id] = struct{}{}
				openToolCalls[id]++
			}
		case store.RoleTool:
			resIDs, err := extractForkToolResultCallIDs(msg)
			if err != nil {
				return nil, fmt.Errorf("validate fork boundary: message %q malformed tool result: %w", msg.ID, ErrInvalidForkBoundary)
			}
			if len(resIDs) == 0 {
				return nil, fmt.Errorf("validate fork boundary: tool message %q missing tool_call_id: %w", msg.ID, ErrInvalidForkBoundary)
			}
			for _, id := range resIDs {
				if openToolCalls[id] <= 0 {
					if _, declared := declaredCalls[id]; declared {
						return nil, fmt.Errorf("validate fork boundary: tool message %q duplicates already-closed tool_call_id %q: %w", msg.ID, id, ErrInvalidForkBoundary)
					}
					return nil, fmt.Errorf("validate fork boundary: tool message %q references undeclared tool_call_id %q: %w", msg.ID, id, ErrInvalidForkBoundary)
				}
				openToolCalls[id]--
				if openToolCalls[id] == 0 {
					delete(openToolCalls, id)
				}
			}
		}
	}

	if len(openToolCalls) > 0 {
		return nil, fmt.Errorf(
			"validate fork boundary: %d unclosed tool_call(s) at message %q: %w",
			len(openToolCalls),
			targetID,
			ErrInvalidForkBoundary,
		)
	}

	sliceCopy := make([]store.Message, len(prefix))
	copy(sliceCopy, prefix)
	return &ForkSlicePlan{
		BoundaryIndex: boundaryIdx,
		BoundaryMsg:   sliceCopy[boundaryIdx],
		Slice:         sliceCopy,
	}, nil
}

// ComputeForkSnapshotState calculates the L0 frozen system prompt snapshot,
// PromptSnapshotMetaJSON, and Rollup state for a forked session.
//
// Rules:
//   - If src has a Rollup anchor (src.RollupAnchorMessageID != "") AND that
//     anchor message is contained in slice with a valid mapping in oldToNewMsgID:
//     preserve SystemPromptSnapshot and RollupSummaryText, remap
//     RollupAnchorMessageID and PromptSnapshotMeta.RollupCutoffMessageID to new
//     message IDs (never leaving stale source message IDs), and set
//     RollupPreserved = true.
//   - If src has a Rollup anchor that is NOT contained in slice (backtracking
//     before the rollup anchor): keep L0 SystemPromptSnapshot and capability
//     flags in PromptSnapshotMeta, clear RollupAnchorMessageID,
//     RollupSummaryText, and PromptSnapshotMeta.RollupCutoffMessageID, and set
//     RollupPreserved = false.
//   - If src has no Rollup (src.RollupAnchorMessageID == ""): keep L0
//     SystemPromptSnapshot and capability flags, ensure Rollup fields and
//     RollupCutoffMessageID are empty, and set RollupPreserved = false.
func ComputeForkSnapshotState(
	src *store.Session,
	slice []store.Message,
	oldToNewMsgID map[string]string,
) ForkSnapshotState {
	if src == nil {
		return ForkSnapshotState{
			PromptSnapshotMetaJSON: "{}",
		}
	}

	rawMeta := strings.TrimSpace(src.PromptSnapshotMetaJSON)
	hasMeta := rawMeta != "" && rawMeta != "{}" && rawMeta != "null"
	meta := ParsePromptSnapshotMeta(src.PromptSnapshotMetaJSON)

	anchorOldID := strings.TrimSpace(src.RollupAnchorMessageID)
	anchorInSlice := false
	if anchorOldID != "" {
		for i := range slice {
			if strings.TrimSpace(slice[i].ID) == anchorOldID {
				anchorInSlice = true
				break
			}
		}
	}

	newAnchorID := ""
	if anchorInSlice && oldToNewMsgID != nil {
		newAnchorID = strings.TrimSpace(oldToNewMsgID[anchorOldID])
	}

	preserved := anchorOldID != "" && anchorInSlice && newAnchorID != ""

	state := ForkSnapshotState{
		SystemPromptSnapshot: src.SystemPromptSnapshot,
		RollupPreserved:      preserved,
	}

	if preserved {
		state.RollupAnchorMessageID = newAnchorID
		state.RollupSummaryText = src.RollupSummaryText
		if cutoffOld := strings.TrimSpace(meta.RollupCutoffMessageID); cutoffOld != "" {
			if mappedCutoff := strings.TrimSpace(oldToNewMsgID[cutoffOld]); mappedCutoff != "" {
				meta.RollupCutoffMessageID = mappedCutoff
			} else {
				// Never leak a stale source session message ID into the fork.
				meta.RollupCutoffMessageID = ""
			}
		}
	} else {
		state.RollupAnchorMessageID = ""
		state.RollupSummaryText = ""
		meta.RollupCutoffMessageID = ""
	}

	if hasMeta {
		state.PromptSnapshotMetaJSON = MarshalPromptSnapshotMeta(meta)
	} else {
		state.PromptSnapshotMetaJSON = "{}"
	}

	return state
}

func extractForkAssistantToolCallIDs(m *store.Message) ([]string, error) {
	if m == nil || m.Role != store.RoleAssistant {
		return nil, nil
	}

	var blockIDs []string
	parsedBlocks := false
	if rawBlocks := strings.TrimSpace(m.BlocksJSON); rawBlocks != "" {
		var env wire.MessageBlocksEnvelope
		if err := json.Unmarshal([]byte(rawBlocks), &env); err == nil && len(env.Blocks) > 0 {
			parsedBlocks = true
			for _, blk := range env.Blocks {
				if blk.Type != wire.BlockTypeToolCall {
					continue
				}
				id := strings.TrimSpace(blk.ToolCallID)
				if id == "" {
					return nil, errors.New("tool_call block missing tool_call_id")
				}
				blockIDs = append(blockIDs, id)
			}
		}
	}

	if parsedBlocks && len(blockIDs) > 0 {
		return blockIDs, nil
	}

	trimmedTC := strings.TrimSpace(m.ToolCallsJSON)
	if trimmedTC == "" || trimmedTC == "[]" || trimmedTC == "null" {
		return blockIDs, nil
	}

	var tcs []ToolCall
	if err := json.Unmarshal([]byte(trimmedTC), &tcs); err != nil {
		return nil, fmt.Errorf("decode tool_calls_json: %w", err)
	}
	if len(tcs) == 0 {
		return nil, nil
	}

	ids := make([]string, 0, len(tcs))
	for _, tc := range tcs {
		id := strings.TrimSpace(tc.ID)
		if id == "" {
			return nil, errors.New("tool_call entry missing id")
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func extractForkToolResultCallIDs(m *store.Message) ([]string, error) {
	if m == nil || m.Role != store.RoleTool {
		return nil, nil
	}

	var ids []string
	if rawBlocks := strings.TrimSpace(m.BlocksJSON); rawBlocks != "" {
		var env wire.MessageBlocksEnvelope
		if err := json.Unmarshal([]byte(rawBlocks), &env); err == nil && len(env.Blocks) > 0 {
			for _, blk := range env.Blocks {
				if blk.Type != wire.BlockTypeToolResult {
					continue
				}
				id := strings.TrimSpace(blk.ToolCallID)
				if id == "" {
					return nil, errors.New("tool_result block missing tool_call_id")
				}
				ids = append(ids, id)
			}
			if len(ids) > 0 {
				return ids, nil
			}
		}
	}

	trimmedMeta := strings.TrimSpace(m.ToolCallsJSON)
	if trimmedMeta == "" || trimmedMeta == "[]" || trimmedMeta == "{}" || trimmedMeta == "null" {
		return nil, nil
	}

	var meta toolMessageMeta
	if err := json.Unmarshal([]byte(trimmedMeta), &meta); err != nil {
		return nil, fmt.Errorf("decode tool_calls_json metadata: %w", err)
	}
	if id := strings.TrimSpace(meta.ToolCallID); id != "" {
		return []string{id}, nil
	}
	return nil, nil
}
