package auth

import (
	"errors"
	"testing"
	"time"
)

func TestUserPrincipalAuthorizesOnlyACompleteLiveSession(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	identity := Identity{
		User:              User{ID: "73000000-0000-4000-8000-000000000001"},
		ExpiresAt:         now.Add(time.Hour),
		PasswordChangedAt: now.Add(-time.Hour),
	}
	if err := identity.Principal().Authorize(PrincipalUser, now); err != nil {
		t.Fatalf("valid user principal error = %v", err)
	}
	if err := identity.Principal().Authorize(PrincipalAgent, now); !errors.Is(
		err, ErrPrincipalKindMismatch,
	) {
		t.Fatalf("user-as-agent error = %v", err)
	}

	for name, mutate := range map[string]func(*Identity){
		"no user":    func(item *Identity) { item.User.ID = "" },
		"no version": func(item *Identity) { item.PasswordChangedAt = time.Time{} },
		"no expiry":  func(item *Identity) { item.ExpiresAt = time.Time{} },
		"expired":    func(item *Identity) { item.ExpiresAt = now.Add(-time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			item := identity
			mutate(&item)
			if err := item.Principal().Authorize(PrincipalUser, now); err == nil {
				t.Fatal("incomplete or expired user principal was authorized")
			}
		})
	}
}

func TestAgentPrincipalIsBoundToItsClusterVersionAndExpiry(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	clusterID := "73000000-0000-4000-8000-000000000002"
	principal := AgentPrincipal(
		"73000000-0000-4000-8000-000000000003",
		"73000000-0000-4000-8000-000000000004",
		clusterID,
		"73000000-0000-4000-8000-000000000005",
		now.Add(time.Hour),
		"serial-1",
	)
	if err := principal.AuthorizeCluster(
		now,
		"73000000-0000-4000-8000-000000000003",
		"73000000-0000-4000-8000-000000000004",
		clusterID,
	); err != nil {
		t.Fatalf("valid Agent principal error = %v", err)
	}
	if err := principal.AuthorizeCluster(
		now,
		"73000000-0000-4000-8000-000000000003",
		"73000000-0000-4000-8000-000000000004",
		"73000000-0000-4000-8000-000000000006",
	); !errors.Is(err, ErrPrincipalScopeMismatch) {
		t.Fatalf("Agent principal for another Cluster error = %v", err)
	}
	expired := principal
	expired.ExpiresAt = now.Add(-time.Second)
	if err := expired.Authorize(PrincipalAgent, now); !errors.Is(err, ErrPrincipalExpired) {
		t.Fatalf("expired Agent principal error = %v", err)
	}
	revoked := principal
	revoked.AuthorizationVersion = ""
	if err := revoked.Authorize(PrincipalAgent, now); !errors.Is(err, ErrPrincipalInvalid) {
		t.Fatalf("Agent principal without a certificate serial error = %v", err)
	}
}

// Delegated tasks, the algorithm service, API tokens and MCP clients do not
// have an authentication path. A complete-looking struct must still be refused,
// so adding one of those products requires an explicit case rather than
// inheriting whatever this test happens to accept.
func TestUnimplementedPrincipalKindsAreDefaultDenied(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	for _, kind := range []PrincipalKind{
		PrincipalDelegated,
		PrincipalAlgorithm,
		PrincipalAPIToken,
		PrincipalMCP,
	} {
		for _, principal := range []Principal{
			{
				Kind:                 kind,
				SubjectID:            "73000000-0000-4000-8000-000000000010",
				ExpiresAt:            now.Add(time.Hour),
				AuthorizationVersion: "grant-v1",
			},
			{
				Kind:                 kind,
				SubjectID:            "73000000-0000-4000-8000-000000000010",
				TenantID:             "73000000-0000-4000-8000-000000000011",
				ProjectID:            "73000000-0000-4000-8000-000000000012",
				ClusterID:            "73000000-0000-4000-8000-000000000013",
				ExpiresAt:            now.Add(time.Hour),
				AuthorizationVersion: "grant-v1",
			},
		} {
			if err := principal.Authorize(kind, now); !errors.Is(
				err, ErrPrincipalUnsupported,
			) {
				t.Fatalf("%s principal error = %v, want unsupported", kind, err)
			}
		}
	}
}

func TestUserPrincipalRejectsServiceScope(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	principal := Principal{
		Kind:                 PrincipalUser,
		SubjectID:            "73000000-0000-4000-8000-000000000020",
		ClusterID:            "73000000-0000-4000-8000-000000000021",
		ExpiresAt:            now.Add(time.Hour),
		AuthorizationVersion: "password-v1",
	}
	if err := principal.Authorize(PrincipalUser, now); !errors.Is(
		err, ErrPrincipalInvalid,
	) {
		t.Fatalf("user principal carrying a service scope error = %v", err)
	}
}
