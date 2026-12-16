package audit

import (
	"context"

	"yce/pkg/server/store"
)

// Store is the persistence surface the audit service needs.
type Store interface {
	ListRecords(ctx context.Context, input store.ListAuditRecordsParams) ([]store.AuditRecord, int, error)
	RecordGlobalEvent(ctx context.Context, input store.GlobalAuditEvent) error
	RecordTenantEvent(ctx context.Context, input store.TenantAuditEvent) error
	RecordProjectEvent(ctx context.Context, input store.ProjectAuditEvent) error
	RecordClusterEvent(ctx context.Context, input store.ClusterAuditEvent) error
	RecordAgentEvent(ctx context.Context, input store.AgentAuditEvent) error
	SystemStore
}

// SystemStore is the additional surface the archive, retention and export
// paths need. Split from Store so the many existing fakes that only record
// user events keep compiling; the concrete store implements both.
type SystemStore interface {
	RecordSystemGlobalEvent(ctx context.Context, input store.SystemAuditEvent) error
	ListAuditRecordsForExport(
		ctx context.Context,
		input store.ListAuditRecordsParams,
		limit int,
	) ([]store.AuditRecord, error)
}
