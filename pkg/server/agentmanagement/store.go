package agentmanagement

import (
	"context"

	"yce/pkg/server/store"
)

// Store is the persistence surface Cluster connection management needs.
type Store interface {
	Revoke(ctx context.Context, params store.RevokeAgentParams) (store.RevokeAgentResult, error)
}
