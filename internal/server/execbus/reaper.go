package execbus

import (
	"context"
	"fmt"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// ReapOnce expires all pending_approval records whose approval_expires_at <= now,
// prunes expired in-memory pending timeout entries and stale cancel tombstones,
// and triggers OnApprovalChanged outside all locks when any records expired.
func (b *Bus) ReapOnce(ctx context.Context) (int64, error) {
	if ctx == nil {
		return 0, fmt.Errorf("reap external approvals: nil context: %w", ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	b.reapMu.Lock()
	defer b.reapMu.Unlock()

	now := b.now()

	var expiringCandidates []*store.ExternalExecution
	if b.toolUsage != nil {
		if pending, _, listErr := b.store.ExternalExecutions().List(ctx, store.ExternalExecutionFilter{
			Status: store.ExternalExecStatusPendingApproval,
			Limit:  500,
		}); listErr == nil {
			for _, rec := range pending {
				if rec != nil && rec.ApprovalExpiresAt != nil && !rec.ApprovalExpiresAt.After(now) {
					expiringCandidates = append(expiringCandidates, rec)
				}
			}
		}
	}

	expired, err := b.store.ExternalExecutions().ExpirePendingBefore(ctx, now)
	if err != nil {
		return 0, fmt.Errorf("reap external approvals: %w", err)
	}

	b.pruneInMemoryCaches(now)

	if expired > 0 {
		if b.toolUsage != nil && len(expiringCandidates) > 0 {
			for _, cand := range expiringCandidates {
				cur, getErr := b.store.ExternalExecutions().GetByID(ctx, cand.ID)
				if getErr != nil || cur == nil || cur.Status != store.ExternalExecStatusExpired {
					continue
				}
				finishedAt := now
				if cur.FinishedAt != nil && !cur.FinishedAt.IsZero() {
					finishedAt = cur.FinishedAt.UTC()
				}
				b.recordToolUsage(buildToolUsageEvent(
					cur,
					finishedAt,
					store.ToolDecisionExpired,
					store.ToolStatusBlocked,
					store.ToolErrorCodeApprovalExpired,
					nil,
					0,
					clampNonNegativeMS(finishedAt.Sub(cur.CreatedAt).Milliseconds()),
				))
			}
		}
		b.logger.Info("expired pending external approvals",
			"audit_event", "external_approvals_expired",
			"count", expired,
		)
		b.notifyApprovalChanged(ctx, "")
	}
	return expired, nil
}

// StartReaper starts the background approval TTL sweeper goroutine.
// Calling StartReaper more than once or after Close is a safe no-op.
// The goroutine exits cleanly when either ctx or Bus.Close() is canceled.
func (b *Bus) StartReaper(ctx context.Context) {
	if ctx == nil {
		ctx = b.baseCtx
	}

	b.mu.Lock()
	if b.closed || b.reaperStarted {
		b.mu.Unlock()
		return
	}
	b.reaperStarted = true
	b.bgWG.Add(1)
	b.mu.Unlock()

	go b.runReaper(ctx)
}

func (b *Bus) runReaper(ctx context.Context) {
	defer b.bgWG.Done()

	ticker := time.NewTicker(b.reaperInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-b.baseCtx.Done():
			return
		case <-ticker.C:
			reapCtx, cancel := context.WithTimeout(ctx, persistResultTimeout)
			_, err := b.ReapOnce(reapCtx)
			cancel()
			if err != nil && ctx.Err() == nil && b.baseCtx.Err() == nil {
				b.logger.Warn("external approval reaper sweep failed", "err", err)
			}
		}
	}
}
