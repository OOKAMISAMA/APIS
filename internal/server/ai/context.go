package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// NodeContextInfo combines persisted node metadata with live Hub connectivity
// and heartbeat metrics for System Prompt injection.
type NodeContextInfo struct {
	ID             string
	Name           string
	Status         store.NodeStatus
	ConnectMode    protocol.ConnectMode
	ViaRelayNodeID string
	InternalIP     string
	PublicIP       string
	OSInfo         string
	Tags           []string
	NodeContext    string
	Metrics        *protocol.HeartbeatPayload
}

// LoadGlobalContext reads and decodes store.SettingKeyGlobalContext.
// If the setting does not exist yet, it returns "", nil.
func LoadGlobalContext(ctx context.Context, st store.Store) (string, error) {
	if st == nil {
		return "", fmt.Errorf("load global context: nil store: %w", ErrInvalidConfig)
	}
	setting, err := st.Settings().Get(ctx, store.SettingKeyGlobalContext)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		return "", fmt.Errorf("load global context: %w", err)
	}
	return decodeGlobalContextJSON(setting.ValueJSON), nil
}

func decodeGlobalContextJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var asString string
	if err := json.Unmarshal([]byte(trimmed), &asString); err == nil {
		return strings.TrimSpace(asString)
	}
	var asObj struct {
		Content       string `json:"content"`
		GlobalContext string `json:"global_context"`
		Text          string `json:"text"`
	}
	if err := json.Unmarshal([]byte(trimmed), &asObj); err == nil {
		switch {
		case strings.TrimSpace(asObj.Content) != "":
			return strings.TrimSpace(asObj.Content)
		case strings.TrimSpace(asObj.GlobalContext) != "":
			return strings.TrimSpace(asObj.GlobalContext)
		case strings.TrimSpace(asObj.Text) != "":
			return strings.TrimSpace(asObj.Text)
		}
	}
	return trimmed
}

// LoadSessionNodeContexts loads all nodes bound to sessionID and overlays live
// Hub state (status, relay topology, metrics) when available.
func LoadSessionNodeContexts(
	ctx context.Context,
	st store.Store,
	disp CommandDispatcher,
	sessionID string,
) ([]NodeContextInfo, error) {
	if st == nil {
		return nil, fmt.Errorf("load session node contexts: nil store: %w", ErrInvalidConfig)
	}
	sessionNodes, err := st.Sessions().ListNodes(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list session nodes for %q: %w", sessionID, err)
	}

	out := make([]NodeContextInfo, 0, len(sessionNodes))
	for _, sn := range sessionNodes {
		if sn == nil || sn.NodeID == "" {
			continue
		}
		node, err := st.Nodes().GetByID(ctx, sn.NodeID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("get node %q: %w", sn.NodeID, err)
		}

		info := NodeContextInfo{
			ID:          node.ID,
			Name:        node.Name,
			Status:      node.Status,
			ConnectMode: node.ConnectMode,
			InternalIP:  node.InternalIP,
			PublicIP:    node.PublicIP,
			OSInfo:      node.OSInfo,
			NodeContext: truncateRunes(strings.TrimSpace(node.NodeContext), MaxNodeContextRunes),
		}
		if node.ViaRelayNodeID != nil {
			info.ViaRelayNodeID = *node.ViaRelayNodeID
		}
		if strings.TrimSpace(node.TagsJSON) != "" {
			var tags []string
			if json.Unmarshal([]byte(node.TagsJSON), &tags) == nil {
				info.Tags = tags
			}
		}
		if strings.TrimSpace(node.MetricsJSON) != "" && strings.TrimSpace(node.MetricsJSON) != "{}" {
			var metrics protocol.HeartbeatPayload
			if json.Unmarshal([]byte(node.MetricsJSON), &metrics) == nil {
				info.Metrics = &metrics
			}
		}

		// Overlay live Hub state when available so mid-session offline/relay_lost
		// transitions are visible immediately to the LLM.
		if disp != nil {
			if live, ok := disp.GetNodeState(node.ID); ok {
				info.Status = live.Status
				if live.ConnectMode != "" {
					info.ConnectMode = live.ConnectMode
				}
				if live.ViaRelayNodeID != "" {
					info.ViaRelayNodeID = live.ViaRelayNodeID
				}
				if live.Metrics != nil {
					info.Metrics = live.Metrics
				}
			}
		}

		out = append(out, info)
	}
	return out, nil
}

// BuildSystemPrompt constructs the deterministic System Prompt injected into the
// LLM at the start of every reasoning step, combining safety/non-interactive
// instructions, Global Context, and all scoped Node Contexts.
func BuildSystemPrompt(globalContext string, nodes []NodeContextInfo) string {
	var b strings.Builder

	b.WriteString(`你是 APIS（轻量化 AI 交互式运维排障平台）的中心端运维排障专家。
请严格遵守以下执行约束：
1. 只能针对“当前会话作用域节点”列表中的 node_id 调用 execute_command 工具，严禁臆造或调用作用域之外的节点。
2. 所有命令必须是非交互式单行 Linux 命令（例如使用 top -bn1、tail -n 100、ping -c 4，严禁运行 vim、less、top、tail -f 等阻塞交互命令）。
3. 排查多台机器时，可以在同一轮推理中并发发起多个 execute_command 工具调用以提高排查效率。
4. 中心端安全风控网关会对命令进行确定性分级（L1 只读自动放行、L2 变更需人工审批、L3 毁灭性红线强制二次确认）。如果某条命令被用户拒绝，请认真阅读拒绝理由并调整排查或修复方案。
5. 如果命令返回 CONNECTION_LOST（节点在执行期间断联），无法确认命令是否已生效，切勿盲目重复执行非幂等写操作。
6. 优先汇总多机证据给出清晰的根因分析与分步修复建议。`)

	if gc := strings.TrimSpace(globalContext); gc != "" {
		b.WriteString("\n\n## 全局运维偏好 (Global Context)\n")
		b.WriteString(gc)
	}

	b.WriteString("\n\n## 当前会话作用域节点 (Session Nodes)\n")
	if len(nodes) == 0 {
		b.WriteString("当前会话尚未绑定任何节点，请提示用户先在工作台添加节点。")
		return b.String()
	}

	for i, n := range nodes {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "- node_id: `%s` | 名称: %s | 状态: %s", n.ID, fallbackText(n.Name, n.ID), fallbackText(string(n.Status), string(store.NodeStatusOffline)))
		if n.ConnectMode != "" {
			fmt.Fprintf(&b, " | 接入方式: %s", n.ConnectMode)
		}
		if n.ViaRelayNodeID != "" {
			fmt.Fprintf(&b, " (经由中继: %s)", n.ViaRelayNodeID)
		}
		if n.OSInfo != "" {
			fmt.Fprintf(&b, " | OS: %s", n.OSInfo)
		}
		if n.InternalIP != "" {
			fmt.Fprintf(&b, " | 内网IP: %s", n.InternalIP)
		}
		if n.PublicIP != "" {
			fmt.Fprintf(&b, " | 公网IP: %s", n.PublicIP)
		}
		if len(n.Tags) > 0 {
			fmt.Fprintf(&b, " | 标签: [%s]", strings.Join(n.Tags, ", "))
		}
		if n.Metrics != nil {
			fmt.Fprintf(&b, " | 实时指标: CPU %.1f%%, MEM %.1f%%, DISK %.1f%%, Load1m %.2f",
				n.Metrics.CPUPct, n.Metrics.MemPct, n.Metrics.DiskPct, n.Metrics.Load1m)
		}
		if n.NodeContext != "" {
			fmt.Fprintf(&b, "\n  环境备忘 (Node Context):\n  %s", indentLines(n.NodeContext, "  "))
		}
	}

	return b.String()
}

func fallbackText(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func indentLines(s, prefix string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	return strings.Join(lines, "\n"+prefix)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx]
		}
		count++
	}
	return s
}
