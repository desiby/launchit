package reconciler

import (
	"context"
	"log/slog"

	"github.com/launchit/launchit/internal/natsx"
	"github.com/launchit/launchit/internal/store"
)

// Bus records events in Postgres (the durable audit log shown in the
// dashboard) and publishes them on NATS (for agents, the event stream API
// and external consumers). Subjects follow the design doc: app.created,
// container.failed, node.joined, node.left, ...
type Bus struct {
	Store *store.Store
	NC    *natsx.Conn
	Log   *slog.Logger
}

// Emit stores and publishes an event. projectID may be "".
func (b *Bus) Emit(ctx context.Context, kind, projectID, subject, message string, data map[string]any) {
	e := &store.Event{Kind: kind, Subject: subject, Message: message, Data: data}
	if projectID != "" {
		e.ProjectID = &projectID
	}
	if err := b.Store.AddEvent(ctx, e); err != nil {
		b.Log.Warn("store event", "kind", kind, "err", err)
	}
	if b.NC != nil {
		b.NC.PublishJSON(kind, e)
	}
	b.Log.Info(message, "event", kind, "subject", subject)
}

// Hint publishes a non-durable nudge, e.g. "reconcile" or "node.<id>.sync".
func (b *Bus) Hint(subject string) {
	if b.NC != nil {
		b.NC.Publish(subject, nil)
	}
}
