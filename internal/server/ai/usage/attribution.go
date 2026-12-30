// Package usage provides cross-protocol LLM token usage normalization,
// context-based call attribution, RecordingClient wrapping, and bounded
// asynchronous batch persistence with H-03 ordered shutdown support.
package usage

import (
	"context"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// PurposeAutoReview identifies Layer 2 Smart Auto Mode semantic review calls.
const PurposeAutoReview store.UsagePurpose = store.UsagePurposeAutoReview

type attributionContextKey struct{}

// Attribution describes the business origin and actor identity of an upstream
// LLM invocation. Callers attach it to a context.Context via WithAttribution
// without coupling business logic to storage details.
type Attribution struct {
	Purpose     store.UsagePurpose
	SessionID   string
	TriageRunID string
	CronJobID   string
	ActorType   store.UsageActorType
	ActorID     string
}

func defaultAttribution() Attribution {
	return Attribution{
		Purpose:   store.UsagePurposeUnknown,
		ActorType: store.UsageActorSystem,
	}
}

func normalizeAttribution(attr Attribution) Attribution {
	purpose := store.UsagePurpose(strings.TrimSpace(string(attr.Purpose)))
	if !purpose.IsValid() {
		purpose = store.UsagePurposeUnknown
	}
	actorType := store.UsageActorType(strings.TrimSpace(string(attr.ActorType)))
	if !actorType.IsValid() {
		actorType = store.UsageActorSystem
	}
	return Attribution{
		Purpose:     purpose,
		SessionID:   strings.TrimSpace(attr.SessionID),
		TriageRunID: strings.TrimSpace(attr.TriageRunID),
		CronJobID:   strings.TrimSpace(attr.CronJobID),
		ActorType:   actorType,
		ActorID:     strings.TrimSpace(attr.ActorID),
	}
}

// WithAttribution returns a derived context carrying the normalized Attribution.
// If ctx is nil, context.Background() is used as the parent.
func WithAttribution(ctx context.Context, attr Attribution) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, attributionContextKey{}, normalizeAttribution(attr))
}

// WithAutoReviewAttribution returns a derived context attributed to auto_review
// (store.UsagePurposeAutoReview) for sessionID under ActorType = system so
// RecordingClient accounts for every upstream semantic review call without
// polluting primary chat statistics.
func WithAutoReviewAttribution(ctx context.Context, sessionID string) context.Context {
	return WithAttribution(ctx, Attribution{
		Purpose:   PurposeAutoReview,
		SessionID: sessionID,
		ActorType: store.UsageActorSystem,
	})
}

// AttributionFromContext extracts the normalized Attribution from ctx.
// When absent or invalid, Purpose defaults to store.UsagePurposeUnknown and
// ActorType defaults to store.UsageActorSystem.
func AttributionFromContext(ctx context.Context) Attribution {
	if ctx == nil {
		return defaultAttribution()
	}
	val, ok := ctx.Value(attributionContextKey{}).(Attribution)
	if !ok {
		return defaultAttribution()
	}
	return normalizeAttribution(val)
}
