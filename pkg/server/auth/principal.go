package auth

import (
	"errors"
	"strings"
	"time"
)

// PrincipalKind names what is asking. The list is deliberately closed: a
// request is authorized as one of these kinds or not at all, never as "a
// credential that might belong to somebody".
type PrincipalKind string

const (
	PrincipalUser PrincipalKind = "user"
	// The Agent is the QUIC/mTLS identity bound to one Cluster, not a human
	// session. Its scope and validity come from the certificate and the row that
	// issued it.
	PrincipalAgent PrincipalKind = "agent"
	// The kinds below are named so that a future source has a place to land and
	// so tests can prove every one of them is refused today. No route accepts
	// them yet.
	PrincipalDelegated PrincipalKind = "delegated"
	PrincipalAlgorithm PrincipalKind = "algorithm"
	PrincipalAPIToken  PrincipalKind = "api_token"
	PrincipalMCP       PrincipalKind = "mcp"
)

var (
	ErrPrincipalKindMismatch  = errors.New("principal kind is not accepted here")
	ErrPrincipalUnsupported   = errors.New("principal source is not implemented")
	ErrPrincipalInvalid       = errors.New("principal is missing required attributes")
	ErrPrincipalExpired       = errors.New("principal has expired")
	ErrPrincipalScopeMismatch = errors.New("principal scope does not match the target")
)

// Principal is the minimum authorization identity: who, what kind, which fixed
// scope, until when, and which version of the grant it was issued from.
// Natural persons leave the scope fields empty because their effective
// Tenant/Project/Cluster is resolved from current bindings on every check; a
// service identity carries the scope it was issued for.
type Principal struct {
	Kind      PrincipalKind
	SubjectID string
	TenantID  string
	ProjectID string
	ClusterID string
	// Zero is invalid. Every accepted principal must carry a deadline; an
	// open-ended credential is not one this model can reason about.
	ExpiresAt time.Time
	// A verifiable version of the credential or its issuing grant. A password
	// change, certificate rotation or grant revision invalidates a principal
	// that still carries the old version.
	AuthorizationVersion string
}

// Principal projects an authenticated browser session into the authorization
// model. The password-change timestamp is the version: sessions created before
// the current password are already rejected by the session query, and this
// makes the same rule visible to callers of the principal model.
func (identity Identity) Principal() Principal {
	version := ""
	if !identity.PasswordChangedAt.IsZero() {
		version = identity.PasswordChangedAt.UTC().Format(time.RFC3339Nano)
	}
	return Principal{
		Kind:                 PrincipalUser,
		SubjectID:            identity.User.ID,
		ExpiresAt:            identity.ExpiresAt,
		AuthorizationVersion: version,
	}
}

// AgentPrincipal describes an accepted Agent mTLS identity. Its authorization
// version is the certificate serial, and its scope is the single Cluster the
// certificate names.
func AgentPrincipal(
	tenantID string,
	projectID string,
	clusterID string,
	agentID string,
	expiresAt time.Time,
	certificateSerial string,
) Principal {
	return Principal{
		Kind:                 PrincipalAgent,
		SubjectID:            agentID,
		TenantID:             tenantID,
		ProjectID:            projectID,
		ClusterID:            clusterID,
		ExpiresAt:            expiresAt,
		AuthorizationVersion: certificateSerial,
	}
}

// Authorize enforces the kind and the attributes that kind requires. Kinds
// without an implemented authentication path are refused even when their
// struct is complete: a future feature has to add an explicit case, not rely
// on a well-shaped value.
func (principal Principal) Authorize(
	expected PrincipalKind,
	now time.Time,
) error {
	if principal.SubjectID == "" ||
		strings.TrimSpace(principal.AuthorizationVersion) == "" ||
		principal.ExpiresAt.IsZero() ||
		now.IsZero() {
		return ErrPrincipalInvalid
	}
	if !now.Before(principal.ExpiresAt) {
		return ErrPrincipalExpired
	}
	if principal.Kind != expected {
		return ErrPrincipalKindMismatch
	}
	switch principal.Kind {
	case PrincipalUser:
		if principal.TenantID != "" ||
			principal.ProjectID != "" ||
			principal.ClusterID != "" {
			return ErrPrincipalInvalid
		}
		return nil
	case PrincipalAgent:
		if principal.TenantID == "" ||
			principal.ProjectID == "" ||
			principal.ClusterID == "" {
			return ErrPrincipalInvalid
		}
		return nil
	default:
		return ErrPrincipalUnsupported
	}
}

// AuthorizeCluster is the Agent-shaped check: the certificate identity must
// match the target Cluster the work names. A Cluster moved to another Project,
// or a request aimed at a different Cluster than the certificate, fails here.
func (principal Principal) AuthorizeCluster(
	now time.Time,
	tenantID string,
	projectID string,
	clusterID string,
) error {
	if err := principal.Authorize(PrincipalAgent, now); err != nil {
		return err
	}
	if principal.TenantID != tenantID ||
		principal.ProjectID != projectID ||
		principal.ClusterID != clusterID {
		return ErrPrincipalScopeMismatch
	}
	return nil
}
