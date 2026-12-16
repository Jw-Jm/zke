package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"yce/pkg/server/rbac"
	"yce/pkg/server/store"
)

// TestRBACHardening exercises the controls added by migration 000010: a grant
// that has expired authorizes nothing, revocation takes effect on the next
// decision, privileged global grants need a second administrator, and audit
// rows cannot be rewritten.
func TestRBACHardening(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)

	const (
		adminOneID   = "73000000-0000-4000-8000-000000000001"
		adminTwoID   = "73000000-0000-4000-8000-000000000002"
		targetID     = "73000000-0000-4000-8000-000000000003"
		adminOneBind = "73000000-0000-4000-8000-000000000004"
		adminTwoBind = "73000000-0000-4000-8000-000000000005"
		targetBind   = "73000000-0000-4000-8000-000000000006"
		expiredBind  = "73000000-0000-4000-8000-000000000007"
	)
	now := time.Now().UTC().Truncate(time.Microsecond)
	batch := &pgx.Batch{}
	batch.Queue(`
INSERT INTO users (
    id, username_normalized, display_name, password_hash, status,
    password_changed_at
) VALUES
    ($1, 'hardening-admin-one', 'Hardening Admin One', 'not-used', 'active', $4),
    ($2, 'hardening-admin-two', 'Hardening Admin Two', 'not-used', 'active', $4),
    ($3, 'hardening-target', 'Hardening Target', 'not-used', 'active', $4)
`, adminOneID, adminTwoID, targetID, now)
	batch.Queue(`
INSERT INTO role_bindings (id, subject_id, role, scope_type, created_at)
VALUES
    ($1, $2, 'admin', 'global', $4),
    ($3, $5, 'admin', 'global', $4)
`, adminOneBind, adminOneID, adminTwoBind, now.Add(-time.Hour), adminTwoID)
	batch.Queue(`
INSERT INTO roles (id, name, display_name, permissions, created_at, updated_at)
VALUES (
    '73000000-0000-4000-8000-000000000010', 'timed-reader', 'Timed Reader',
    ARRAY['application.manage']::text[], $1, $1
)
`, now.Add(-2*time.Hour))
	batch.Queue(`
INSERT INTO role_bindings (
    id, subject_id, role, scope_type, created_at, expires_at
) VALUES
    ($1, $2, 'timed-reader', 'global', $3, $4)
`, expiredBind, targetID, now.Add(-2*time.Hour), now.Add(-time.Hour))
	// The third statement references the role inserted by the second, so the
	// batch order is load-bearing.
	if err := pool.SendBatch(ctx, batch).Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO role_bindings (id, subject_id, role, scope_type, created_at, expires_at)
VALUES ($1, $2, 'viewer', 'global', $3, $4)
`, targetBind, targetID, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	rbacService := rbac.NewService(store.NewRBACStore(pool))
	bindings, err := store.NewRBACStore(pool).ListRoleBindings(ctx, targetID)
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 1 || bindings[0].Role != "viewer" {
		t.Fatalf("expired binding still resolved for authorization: %+v", bindings)
	}
	if err := rbacService.AuthorizeGlobal(
		ctx, targetID, rbac.PermissionApplicationManage,
	); !errors.Is(err, rbac.ErrDenied) {
		t.Fatalf("expired grant authorized application.manage: %v", err)
	}

	// Revocation is not a cache: the next decision sees the row gone. A
	// request-scoped memo is allowed to serve the rest of that one request, but
	// a long-lived caller revalidating with WithoutBindingCache must see the
	// revocation immediately.
	cachedRequest := rbac.WithBindingCache(ctx)
	if err := rbacService.AuthorizeGlobal(
		cachedRequest, targetID, rbac.PermissionTenantRead,
	); err != nil {
		t.Fatalf("cached grant before revocation: %v", err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM role_bindings WHERE id = $1", targetBind); err != nil {
		t.Fatal(err)
	}
	if err := rbacService.AuthorizeGlobal(
		rbac.WithoutBindingCache(cachedRequest), targetID, rbac.PermissionTenantRead,
	); !errors.Is(err, rbac.ErrDenied) {
		t.Fatalf("revoked grant still authorized after revalidation: %v", err)
	}
	if err := rbacService.AuthorizeGlobal(
		ctx, targetID, rbac.PermissionTenantRead,
	); !errors.Is(err, rbac.ErrDenied) {
		t.Fatalf("revoked grant still authorized: %v", err)
	}

	accessStore := store.NewAccessManagementStore(pool)
	if count, err := accessStore.CountActiveGlobalAdmins(ctx); err != nil || count != 2 {
		t.Fatalf("active administrators = %d, %v", count, err)
	}

	// With two administrators, granting global admin directly is refused and
	// must go through a second person.
	_, _, err = accessStore.CreateRoleBinding(ctx, store.CreateManagedRoleBindingParams{
		ID:          "73000000-0000-4000-8000-000000000020",
		SubjectID:   targetID,
		Role:        rbac.RoleAdmin,
		ScopeType:   "global",
		ActorUserID: adminOneID,
		RequestID:   "request-hardening-direct-admin",
		Now:         now,
	})
	if !errors.Is(err, store.ErrApprovalRequired) {
		t.Fatalf("direct privileged grant error = %v, want approval required", err)
	}

	approval, _, err := accessStore.RequestRoleBindingApproval(
		ctx,
		store.RequestRoleBindingApprovalParams{
			ID:               "73000000-0000-4000-8000-000000000021",
			SubjectID:        targetID,
			Role:             rbac.RoleAdmin,
			ScopeType:        "global",
			GrantExpiresAt:   timePointer(now.Add(2 * time.Hour)),
			RequestExpiresAt: now.Add(time.Hour),
			RequestedBy:      adminOneID,
			Reason:           "incident cover",
			RequestID:        "request-hardening-approval",
			Now:              now,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if approval.Status != "pending" {
		t.Fatalf("approval status = %q", approval.Status)
	}
	if _, _, err := accessStore.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: approval.ID,
			BindingID:  "73000000-0000-4000-8000-000000000022",
			ApprovedBy: adminOneID,
			RequestID:  "request-hardening-self-approval",
			Now:        now.Add(time.Minute),
		},
	); !errors.Is(err, store.ErrRoleBindingApprovalSelfDecision) {
		t.Fatalf("self approval error = %v", err)
	}
	binding, decided, err := accessStore.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: approval.ID,
			BindingID:  "73000000-0000-4000-8000-000000000023",
			ApprovedBy: adminTwoID,
			RequestID:  "request-hardening-approved",
			Now:        now.Add(2 * time.Minute),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if binding.Role != rbac.RoleAdmin || binding.ScopeType != "global" ||
		binding.ExpiresAt == nil || decided.Status != "approved" {
		t.Fatalf("approved grant = %+v, decision = %+v", binding, decided)
	}
	if _, _, err := accessStore.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: approval.ID,
			BindingID:  "73000000-0000-4000-8000-000000000024",
			ApprovedBy: adminTwoID,
			RequestID:  "request-hardening-approved-again",
			Now:        now.Add(3 * time.Minute),
		},
	); !errors.Is(err, store.ErrRoleBindingApprovalConflict) {
		t.Fatalf("second approval error = %v", err)
	}

	// An expired request cannot be approved.
	expiredApproval, _, err := accessStore.RequestRoleBindingApproval(
		ctx,
		store.RequestRoleBindingApprovalParams{
			ID:               "73000000-0000-4000-8000-000000000025",
			SubjectID:        targetID,
			Role:             rbac.RoleAdmin,
			ScopeType:        "global",
			RequestExpiresAt: now.Add(time.Minute),
			RequestedBy:      adminOneID,
			RequestID:        "request-hardening-expired-request",
			Now:              now,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
UPDATE role_binding_approvals SET request_expires_at = $2 WHERE id = $1
`, expiredApproval.ID, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := accessStore.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: expiredApproval.ID,
			BindingID:  "73000000-0000-4000-8000-000000000026",
			ApprovedBy: adminTwoID,
			RequestID:  "request-hardening-expired-approval",
			Now:        now,
		},
	); !errors.Is(err, store.ErrRoleBindingApprovalExpired) {
		t.Fatalf("expired approval error = %v", err)
	}

	// Audit records are append-only at the database boundary too.
	if _, err := pool.Exec(ctx, "UPDATE audit_events SET target_name = 'rewritten'"); err == nil {
		t.Fatal("audit UPDATE succeeded")
	}
	if _, err := pool.Exec(ctx, "DELETE FROM audit_events"); err == nil {
		t.Fatal("audit DELETE succeeded")
	}
}

func timePointer(value time.Time) *time.Time {
	return &value
}
