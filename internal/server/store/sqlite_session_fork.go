package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

const (
	defaultChildForksLimit = 20
	maxChildForksLimit     = 200
)

type forkSourceMessageMeta struct {
	id          string
	createdAtMS int64
}

// ForkSession atomically persists a forked session, its still-existing node
// bindings, renumbered message prefix (seq 1..N), and cloned attachment metadata
// inside a single SQLite write transaction.
//
// Invariants enforced unconditionally inside WithTx:
//   - Source session exists and has no active pending_approval command_executions.
//   - UpToMessageID still exists in the source session and the prefix ordered by
//     (created_at ASC, seq ASC, rowid ASC) matches ExpectedMessageCount /
//     ExpectedSourceMessageIDs / len(Messages).
//   - New session resets auto_mode_until = NULL, auto_mode_level = 'smart_readonly',
//     scope_generation = 0, affinity_epoch = 0, cache_stats_json = '{}',
//     title_source = 'manual', node_history_complete = 1, and records forked_from_* lineage.
//   - FTS5 (search_documents / search_documents_fts) and session_node_history are
//     maintained solely by existing SQLite AFTER INSERT triggers.
//   - No command_executions, external_executions, triage_runs, or triage_executions
//     records are ever copied or mutated.
func (r *sqliteSessionRepo) ForkSession(ctx context.Context, params ForkSessionParams) (*ForkSessionResult, error) {
	sourceID := strings.TrimSpace(params.SourceSessionID)
	upToMsgID := strings.TrimSpace(params.UpToMessageID)
	if sourceID == "" || upToMsgID == "" || params.NewSession == nil {
		return nil, fmt.Errorf("fork session: %w", ErrInvalidInput)
	}
	newSessID := strings.TrimSpace(params.NewSession.ID)
	newTitle := strings.TrimSpace(params.NewSession.Title)
	if newSessID == "" || newTitle == "" || newSessID == sourceID {
		return nil, fmt.Errorf("fork session: %w", ErrInvalidInput)
	}
	if len(params.Messages) == 0 && params.ExpectedMessageCount <= 0 && len(params.ExpectedSourceMessageIDs) == 0 {
		return nil, fmt.Errorf("fork session: empty cloned messages: %w", ErrInvalidInput)
	}

	var result *ForkSessionResult
	err := r.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var srcTitle string
		if err := tx.QueryRowContext(
			ctx,
			`SELECT title FROM sessions WHERE id = ?`,
			sourceID,
		).Scan(&srcTitle); err != nil {
			return mapSQLiteErr("fork session: load source session", err)
		}

		// Re-verify inside the write transaction that the source session has no
		// active pending_approval command executions.
		var pendingCount int
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COUNT(1) FROM command_executions WHERE session_id = ? AND status = 'pending_approval'`,
			sourceID,
		).Scan(&pendingCount); err != nil {
			return fmt.Errorf("fork session: check pending approvals: %w", err)
		}
		if pendingCount > 0 {
			return fmt.Errorf(
				"fork session: source session %q has %d pending_approval command(s): %w: %w",
				sourceID,
				pendingCount,
				ErrSessionPendingApproval,
				ErrConflict,
			)
		}

		// Read source messages strictly in canonical ListBySession order and
		// locate the boundary message.
		srcPrefix, err := loadForkSourcePrefixTx(ctx, tx, sourceID, upToMsgID)
		if err != nil {
			return err
		}

		expectedCount := params.ExpectedMessageCount
		if expectedCount <= 0 && len(params.ExpectedSourceMessageIDs) > 0 {
			expectedCount = len(params.ExpectedSourceMessageIDs)
		}
		if expectedCount > 0 && len(srcPrefix) != expectedCount {
			return fmt.Errorf(
				"fork session: source message prefix count drifted (got %d, want %d): %w",
				len(srcPrefix),
				expectedCount,
				ErrConflict,
			)
		}
		if len(params.ExpectedSourceMessageIDs) > 0 {
			if len(params.ExpectedSourceMessageIDs) != len(srcPrefix) {
				return fmt.Errorf(
					"fork session: source message prefix ids length drifted (got %d, want %d): %w",
					len(srcPrefix),
					len(params.ExpectedSourceMessageIDs),
					ErrConflict,
				)
			}
			for i, wantID := range params.ExpectedSourceMessageIDs {
				if strings.TrimSpace(wantID) != srcPrefix[i].id {
					return fmt.Errorf(
						"fork session: source message at index %d drifted (got %q, want %q): %w",
						i,
						srcPrefix[i].id,
						wantID,
						ErrConflict,
					)
				}
			}
		}
		if len(params.Messages) != len(srcPrefix) {
			return fmt.Errorf(
				"fork session: cloned messages length (%d) does not match source prefix (%d): %w",
				len(params.Messages),
				len(srcPrefix),
				ErrConflict,
			)
		}

		// Guard optional LLMProviderID against concurrent provider deletion.
		var llmProviderID *string
		if params.NewSession.LLMProviderID != nil {
			if pid := strings.TrimSpace(*params.NewSession.LLMProviderID); pid != "" {
				var exists int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM llm_providers WHERE id = ?`, pid).Scan(&exists); err != nil {
					return fmt.Errorf("fork session: verify llm provider: %w", err)
				}
				if exists > 0 {
					llmProviderID = &pid
				}
			}
		}

		forkedFromTitle := strings.TrimSpace(params.NewSession.ForkedFromTitle)
		if forkedFromTitle == "" {
			forkedFromTitle = srcTitle
		}

		createdMS := timeOrNowMillis(params.NewSession.CreatedAt)
		updatedMS := createdMS
		if !params.NewSession.UpdatedAt.IsZero() {
			updatedMS = params.NewSession.UpdatedAt.UTC().UnixMilli()
		}

		// Insert new session row with forced security/accounting invariants.
		// trg_sessions_search_ai automatically indexes the title into FTS5.
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO sessions (
				id, title, title_source, llm_provider_id, auto_mode_until, auto_mode_level,
				system_prompt_snapshot, prompt_snapshot_meta_json, affinity_epoch,
				cache_stats_json, rollup_anchor_message_id, rollup_summary_text,
				scope_generation, node_history_complete,
				forked_from_session_id, forked_from_message_id, forked_from_title,
				created_at, updated_at
			) VALUES (?, ?, ?, ?, NULL, 'smart_readonly', ?, ?, 0, '{}', ?, ?, 0, 1, ?, ?, ?, ?, ?)`,
			newSessID,
			newTitle,
			string(SessionTitleSourceManual),
			nullableStringToSQL(llmProviderID),
			params.NewSession.SystemPromptSnapshot,
			defaultIfEmpty(params.NewSession.PromptSnapshotMetaJSON, "{}"),
			params.NewSession.RollupAnchorMessageID,
			params.NewSession.RollupSummaryText,
			nullableNonEmptyStringToSQL(sourceID),
			upToMsgID,
			forkedFromTitle,
			createdMS,
			updatedMS,
		); err != nil {
			return mapSQLiteErr("fork session: insert session", err)
		}

		// Filter still-existing nodes and persist valid session_nodes bindings.
		// trg_session_nodes_history_ai automatically records session_node_history;
		// scope_generation intentionally remains 0 on the freshly forked session.
		retainedBindings, retainedNodeIDs, droppedNodeIDs, err := resolveForkNodesTx(ctx, tx, sourceID, params.SourceNodes)
		if err != nil {
			return err
		}
		for _, sn := range retainedBindings {
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO session_nodes (session_id, node_id, color_token, added_at) VALUES (?, ?, ?, ?)`,
				newSessID,
				sn.NodeID,
				sn.ColorToken,
				createdMS,
			); err != nil {
				return mapSQLiteErr("fork session: insert session node", err)
			}
		}

		// Insert cloned messages in order with monotonically contiguous seq 1..N,
		// preserving source created_at. trg_messages_search_ai automatically
		// populates search_documents / search_documents_fts.
		for i, msg := range params.Messages {
			if msg == nil || strings.TrimSpace(msg.ID) == "" || strings.TrimSpace(string(msg.Role)) == "" {
				return fmt.Errorf("fork session: invalid cloned message at index %d: %w", i, ErrInvalidInput)
			}
			seq := int64(i + 1)
			msgCreatedMS := srcPrefix[i].createdAtMS
			if !msg.CreatedAt.IsZero() {
				msgCreatedMS = msg.CreatedAt.UTC().UnixMilli()
			}
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO messages (id, session_id, role, content, tool_calls_json, blocks_json, seq, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				strings.TrimSpace(msg.ID),
				newSessID,
				string(msg.Role),
				msg.Content,
				defaultIfEmpty(msg.ToolCallsJSON, "[]"),
				msg.BlocksJSON,
				seq,
				msgCreatedMS,
			); err != nil {
				return mapSQLiteErr("fork session: insert cloned message", err)
			}
		}

		// Batch-insert cloned session_attachments rows pointing to independent
		// physical storage_key files copied outside this transaction, enforcing
		// per-session and global attachment quotas atomically inside the write tx (M-04).
		if len(params.Attachments) > 0 {
			if params.MaxAttachmentsPerSession > 0 && len(params.Attachments) > params.MaxAttachmentsPerSession {
				return fmt.Errorf(
					"fork session: cloned attachment count %d exceeds per-session quota %d: %w",
					len(params.Attachments),
					params.MaxAttachmentsPerSession,
					ErrSessionQuotaExceeded,
				)
			}
			if params.MaxAttachmentTotalBytes > 0 {
				var globalBytes int64
				if err := tx.QueryRowContext(
					ctx,
					`SELECT COALESCE(SUM(size_bytes), 0) FROM session_attachments`,
				).Scan(&globalBytes); err != nil {
					return fmt.Errorf("fork session: query global attachment bytes: %w", err)
				}
				var clonedBytes int64
				for _, att := range params.Attachments {
					if att != nil && att.SizeBytes > 0 {
						clonedBytes += att.SizeBytes
					}
				}
				if globalBytes+clonedBytes > params.MaxAttachmentTotalBytes {
					return fmt.Errorf(
						"fork session: global attachment storage quota exceeded (%d + %d > %d): %w",
						globalBytes,
						clonedBytes,
						params.MaxAttachmentTotalBytes,
						ErrStorageQuotaExceeded,
					)
				}
			}
		}

		for i, att := range params.Attachments {
			if err := validateAttachmentFields(att, false); err != nil {
				return fmt.Errorf("fork session: invalid cloned attachment at index %d: %w", i, err)
			}
			kind := att.Kind
			if kind == "" {
				kind = AttachmentKindImage
			}
			attCreatedMS := createdMS
			if !att.CreatedAt.IsZero() {
				attCreatedMS = att.CreatedAt.UTC().UnixMilli()
			}
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO session_attachments (
					id, session_id, message_id, kind, mime_type, original_filename,
					storage_key, size_bytes, width, height, encoding, line_count,
					redaction_count, summary_json, sha256, created_at, bound_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				strings.TrimSpace(att.ID),
				newSessID,
				nullableStringToSQL(att.MessageID),
				string(kind),
				att.MIMEType,
				att.OriginalFilename,
				att.StorageKey,
				att.SizeBytes,
				att.Width,
				att.Height,
				att.Encoding,
				att.LineCount,
				att.RedactionCount,
				att.SummaryJSON,
				att.SHA256,
				attCreatedMS,
				nullableTimeToSQL(att.BoundAt),
			); err != nil {
				return mapSQLiteErr("fork session: insert cloned attachment", err)
			}
		}

		row := tx.QueryRowContext(
			ctx,
			`SELECT `+sessionSelectColumns+` FROM sessions WHERE id = ?`,
			newSessID,
		)
		createdSession, err := scanSession(row)
		if err != nil {
			return mapSQLiteErr("fork session: reload created session", err)
		}

		result = &ForkSessionResult{
			Session:               createdSession,
			CopiedMessageCount:    len(params.Messages),
			CopiedAttachmentCount: len(params.Attachments),
			RetainedNodeIDs:       retainedNodeIDs,
			DroppedNodeIDs:        droppedNodeIDs,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func loadForkSourcePrefixTx(
	ctx context.Context,
	tx *sql.Tx,
	sourceSessionID string,
	upToMessageID string,
) ([]forkSourceMessageMeta, error) {
	rows, err := tx.QueryContext(
		ctx,
		`SELECT id, created_at
		FROM messages
		WHERE session_id = ?
		ORDER BY created_at ASC, seq ASC, rowid ASC`,
		sourceSessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("fork session: query source messages: %w", err)
	}
	defer rows.Close()

	var (
		prefix []forkSourceMessageMeta
		found  bool
	)
	for rows.Next() {
		var m forkSourceMessageMeta
		if scanErr := rows.Scan(&m.id, &m.createdAtMS); scanErr != nil {
			return nil, fmt.Errorf("fork session: scan source message: %w", scanErr)
		}
		prefix = append(prefix, m)
		if m.id == upToMessageID {
			found = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("fork session: iterate source messages: %w", err)
	}
	if !found {
		return nil, fmt.Errorf("fork session: boundary message %q: %w", upToMessageID, ErrNotFound)
	}
	return prefix, nil
}

func resolveForkNodesTx(
	ctx context.Context,
	tx *sql.Tx,
	sourceSessionID string,
	explicitSourceNodes []*SessionNode,
) (retainedBindings []*SessionNode, retainedIDs []string, droppedIDs []string, err error) {
	retainedIDs = make([]string, 0)
	droppedIDs = make([]string, 0)
	retainedSet := make(map[string]struct{})
	droppedSet := make(map[string]struct{})

	if len(explicitSourceNodes) > 0 {
		candidates := make([]*SessionNode, 0, len(explicitSourceNodes))
		seenCandidate := make(map[string]struct{}, len(explicitSourceNodes))
		for _, sn := range explicitSourceNodes {
			if sn == nil {
				continue
			}
			nid := strings.TrimSpace(sn.NodeID)
			if nid == "" {
				continue
			}
			if _, dup := seenCandidate[nid]; dup {
				continue
			}
			seenCandidate[nid] = struct{}{}
			candidates = append(candidates, &SessionNode{
				NodeID:     nid,
				ColorToken: sn.ColorToken,
			})
		}

		for _, cand := range candidates {
			var exists int
			if qErr := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM nodes WHERE id = ?`, cand.NodeID).Scan(&exists); qErr != nil {
				return nil, nil, nil, fmt.Errorf("fork session: check node %q existence: %w", cand.NodeID, qErr)
			}
			if exists > 0 {
				retainedBindings = append(retainedBindings, cand)
				retainedIDs = append(retainedIDs, cand.NodeID)
				retainedSet[cand.NodeID] = struct{}{}
			} else {
				droppedIDs = append(droppedIDs, cand.NodeID)
				droppedSet[cand.NodeID] = struct{}{}
			}
		}
		return retainedBindings, retainedIDs, droppedIDs, nil
	}

	// Default path: inspect active session_nodes on the source session joined
	// with nodes, then union any deleted historical nodes recorded in
	// session_node_history (since session_nodes cascades on node delete).
	rows, err := tx.QueryContext(
		ctx,
		`SELECT sn.node_id, sn.color_token, n.id
		FROM session_nodes sn
		LEFT JOIN nodes n ON n.id = sn.node_id
		WHERE sn.session_id = ?
		ORDER BY sn.added_at ASC, sn.node_id ASC`,
		sourceSessionID,
	)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("fork session: query source session nodes: %w", err)
	}
	for rows.Next() {
		var (
			nodeID     string
			colorToken string
			liveNodeID sql.NullString
		)
		if scanErr := rows.Scan(&nodeID, &colorToken, &liveNodeID); scanErr != nil {
			_ = rows.Close()
			return nil, nil, nil, fmt.Errorf("fork session: scan source session node: %w", scanErr)
		}
		nodeID = strings.TrimSpace(nodeID)
		if nodeID == "" {
			continue
		}
		if liveNodeID.Valid && strings.TrimSpace(liveNodeID.String) != "" {
			if _, dup := retainedSet[nodeID]; !dup {
				retainedSet[nodeID] = struct{}{}
				retainedBindings = append(retainedBindings, &SessionNode{
					NodeID:     nodeID,
					ColorToken: colorToken,
				})
				retainedIDs = append(retainedIDs, nodeID)
			}
		} else {
			if _, dup := droppedSet[nodeID]; !dup {
				droppedSet[nodeID] = struct{}{}
				droppedIDs = append(droppedIDs, nodeID)
			}
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		_ = rows.Close()
		return nil, nil, nil, fmt.Errorf("fork session: iterate source session nodes: %w", rowsErr)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return nil, nil, nil, fmt.Errorf("fork session: close source session nodes rows: %w", closeErr)
	}

	histRows, err := tx.QueryContext(
		ctx,
		`SELECT h.node_id
		FROM session_node_history h
		WHERE h.session_id = ?
		  AND h.node_id != ''
		  AND NOT EXISTS (SELECT 1 FROM nodes n WHERE n.id = h.node_id)
		ORDER BY h.first_bound_at ASC, h.node_id ASC`,
		sourceSessionID,
	)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("fork session: query deleted historical nodes: %w", err)
	}
	for histRows.Next() {
		var nodeID string
		if scanErr := histRows.Scan(&nodeID); scanErr != nil {
			_ = histRows.Close()
			return nil, nil, nil, fmt.Errorf("fork session: scan deleted historical node: %w", scanErr)
		}
		nodeID = strings.TrimSpace(nodeID)
		if nodeID == "" {
			continue
		}
		if _, isRetained := retainedSet[nodeID]; isRetained {
			continue
		}
		if _, dup := droppedSet[nodeID]; !dup {
			droppedSet[nodeID] = struct{}{}
			droppedIDs = append(droppedIDs, nodeID)
		}
	}
	if histErr := histRows.Err(); histErr != nil {
		_ = histRows.Close()
		return nil, nil, nil, fmt.Errorf("fork session: iterate deleted historical nodes: %w", histErr)
	}
	if closeErr := histRows.Close(); closeErr != nil {
		return nil, nil, nil, fmt.Errorf("fork session: close deleted historical nodes rows: %w", closeErr)
	}

	return retainedBindings, retainedIDs, droppedIDs, nil
}

// ListChildForks returns up to limit direct child fork summaries of parentSessionID
// ordered by created_at DESC, id DESC together with the total number of direct child forks.
func (r *sqliteSessionRepo) ListChildForks(ctx context.Context, parentSessionID string, limit int) ([]SessionForkSummary, int, error) {
	parentSessionID = strings.TrimSpace(parentSessionID)
	if parentSessionID == "" {
		return []SessionForkSummary{}, 0, fmt.Errorf("list child forks: %w", ErrInvalidInput)
	}
	return r.listChildForksWithQueryer(ctx, r.store.queryer(ctx), parentSessionID, limit)
}

func (r *sqliteSessionRepo) listChildForksWithQueryer(
	ctx context.Context,
	q dbQueryer,
	parentSessionID string,
	limit int,
) ([]SessionForkSummary, int, error) {
	if limit <= 0 {
		limit = defaultChildForksLimit
	}
	if limit > maxChildForksLimit {
		limit = maxChildForksLimit
	}

	var total int
	if err := q.QueryRowContext(
		ctx,
		`SELECT COUNT(1) FROM sessions WHERE forked_from_session_id = ?`,
		parentSessionID,
	).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count child forks: %w", err)
	}
	if total == 0 {
		return []SessionForkSummary{}, 0, nil
	}

	rows, err := q.QueryContext(
		ctx,
		`SELECT id, title, forked_from_message_id, created_at, updated_at
		FROM sessions
		WHERE forked_from_session_id = ?
		ORDER BY created_at DESC, id DESC
		LIMIT ?`,
		parentSessionID,
		limit,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list child forks: %w", err)
	}
	defer rows.Close()

	items := make([]SessionForkSummary, 0, minInt(limit, total))
	for rows.Next() {
		var (
			item      SessionForkSummary
			createdMS int64
			updatedMS int64
		)
		if scanErr := rows.Scan(
			&item.ID,
			&item.Title,
			&item.ForkedFromMessageID,
			&createdMS,
			&updatedMS,
		); scanErr != nil {
			return nil, 0, fmt.Errorf("scan child fork: %w", scanErr)
		}
		item.CreatedAt = time.UnixMilli(createdMS).UTC()
		item.UpdatedAt = time.UnixMilli(updatedMS).UTC()
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate child forks: %w", err)
	}
	return items, total, nil
}
