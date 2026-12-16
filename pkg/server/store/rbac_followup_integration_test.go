package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"yce/pkg/server/accessmanagement"
	"yce/pkg/server/auth"
	"yce/pkg/server/store"
	"yce/pkg/shared/pagination"
)

// The administrator account of last resort is not just "at least one active
// binding": a temporary binding leaves a date after which the install has no
// administrator and cannot reopen setup. These are the mutations that used to
// let the last permanent administrator go while a temporary one remained.
func TestPermanentGlobalAdministratorSurvivesRemovalAndLockout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := openIsolatedDatabase(t, ctx, requireAuthTestDatabaseURL(t))
	applyMigrations(t, ctx, pool)
	accessStore := store.NewAccessManagementStore(pool)
	authStore := store.NewAuthStore(pool)
	now := time.Now().UTC().Truncate(time.Microsecond)

	const (
		permanentID      = "75000000-0000-4000-8000-000000000001"
		temporaryID      = "75000000-0000-4000-8000-000000000002"
		secondID         = "75000000-0000-4000-8000-000000000003"
		permanentBind    = "75000000-0000-4000-8000-000000000004"
		temporaryBind    = "75000000-0000-4000-8000-000000000005"
		secondBind       = "75000000-0000-4000-8000-000000000006"
		expiredBind      = "75000000-0000-4000-8000-000000000007"
		expiredAdminID   = "75000000-0000-4000-8000-000000000008"
		expiredAdminBind = "75000000-0000-4000-8000-000000000009"
	)
	if _, err := pool.Exec(ctx, `
INSERT INTO users (
    id, username_normalized, display_name, password_hash, status,
    failed_login_count, password_changed_at
) VALUES
    ($1, 'durable-admin', 'Durable Admin', 'not-used', 'active', 0, $4),
    ($2, 'temporary-admin', 'Temporary Admin', 'not-used', 'active', 0, $4),
    ($3, 'second-admin', 'Second Admin', 'not-used', 'active', 0, $4),
    ($5, 'expired-admin', 'Expired Admin', 'not-used', 'active', 0, $4)
`, permanentID, temporaryID, secondID, now, expiredAdminID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO role_bindings (id, subject_id, role, scope_type, created_at, expires_at)
VALUES
    ($1, $2, 'admin', 'global', $4, NULL),
    ($3, $5, 'admin', 'global', $4, $4::timestamptz + interval '1 hour'),
    ($6, $7, 'admin', 'global', $4 - interval '2 hours', $4 - interval '1 hour')
`,
		permanentBind, permanentID, temporaryBind, now, temporaryID,
		expiredAdminBind, expiredAdminID,
	); err != nil {
		t.Fatal(err)
	}

	// Deleting, disabling and unbinding the permanent administrator while the
	// only other live administrator is temporary must not be allowed.
	if _, err := accessStore.DeleteRoleBinding(ctx, store.DeleteManagedRoleBindingParams{
		BindingID: permanentBind, ActorUserID: temporaryID,
		RequestID: "75000000-0000-4000-8000-000000000010", Now: now,
	}); !errors.Is(err, store.ErrLastGlobalAdmin) {
		t.Fatalf("DeleteRoleBinding() error = %v, want ErrLastGlobalAdmin", err)
	}
	if _, err := accessStore.SetUserStatus(ctx, store.SetManagedUserStatusParams{
		UserID: permanentID, Status: "disabled", ActorUserID: temporaryID,
		RequestID: "75000000-0000-4000-8000-000000000011", Now: now,
	}); !errors.Is(err, store.ErrLastGlobalAdmin) {
		t.Fatalf("SetUserStatus(disable) error = %v, want ErrLastGlobalAdmin", err)
	}
	if _, err := accessStore.DeleteUser(ctx, store.DeleteManagedUserParams{
		UserID: permanentID, ActorUserID: temporaryID,
		RequestID: "75000000-0000-4000-8000-000000000012", Now: now,
	}); !errors.Is(err, store.ErrLastGlobalAdmin) {
		t.Fatalf("DeleteUser() error = %v, want ErrLastGlobalAdmin", err)
	}

	// Lockout is the same removal. The expired admin binding must not count as
	// another administrator, and the temporary one is not durable either.
	permanentUserID := permanentID
	if err := authStore.RecordLoginFailure(ctx, store.RecordLoginFailureParams{
		UserID: &permanentUserID, RequestID: "75000000-0000-4000-8000-000000000013",
		Now: now, MaxFailures: 1, LockDuration: time.Hour,
	}); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := pool.QueryRow(ctx,
		"SELECT status FROM users WHERE id = $1", permanentID,
	).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "active" {
		t.Fatalf("the last permanent administrator was locked: %s", status)
	}
	var withheld int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM audit_events
WHERE action = 'auth.account.lock_withheld' AND target_id = $1
`, permanentID).Scan(&withheld); err != nil {
		t.Fatal(err)
	}
	if withheld != 1 {
		t.Fatalf("withheld lock audit count = %d, want 1", withheld)
	}

	// A second permanent administrator makes the ordinary policy apply again.
	if _, err := pool.Exec(ctx, `
INSERT INTO role_bindings (id, subject_id, role, scope_type, created_at)
VALUES ($1, $2, 'admin', 'global', $3)
`, secondBind, secondID, now); err != nil {
		t.Fatal(err)
	}
	if err := authStore.RecordLoginFailure(ctx, store.RecordLoginFailureParams{
		UserID: &permanentUserID, RequestID: "75000000-0000-4000-8000-000000000014",
		Now: now, MaxFailures: 1, LockDuration: time.Hour,
	}); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		"SELECT status FROM users WHERE id = $1", permanentID,
	).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "locked" {
		t.Fatalf("status with two permanent administrators = %q, want locked", status)
	}
}

func TestExpiredAdministratorBindingKeepsSetupClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := openIsolatedDatabase(t, ctx, requireAuthTestDatabaseURL(t))
	applyMigrations(t, ctx, pool)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const adminID = "75000000-0000-4000-8000-000000000020"
	if _, err := pool.Exec(ctx, `
INSERT INTO users (
    id, username_normalized, display_name, password_hash, status,
    password_changed_at
) VALUES ($1, 'expired-setup-admin', 'Expired Setup Admin', 'not-used', 'active', $2)
`, adminID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO role_bindings (id, subject_id, role, scope_type, created_at, expires_at)
VALUES (
    '75000000-0000-4000-8000-000000000021', $1, 'admin', 'global',
    $2::timestamptz - interval '2 hours', $2::timestamptz - interval '1 hour'
)
`, adminID, now); err != nil {
		t.Fatal(err)
	}
	authStore := store.NewAuthStore(pool)
	exists, err := authStore.HasGlobalAdministrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Fatal("an expired administrator binding reopened setup")
	}
	if _, err := auth.CreateFirstGlobalAdministrator(
		ctx,
		authStore,
		auth.FirstGlobalAdministratorInput{
			Username:    "takeover",
			DisplayName: "Takeover",
			Password:    []byte("a sufficiently long takeover password"),
		},
	); !errors.Is(err, auth.ErrSetupAlreadyCompleted) {
		t.Fatalf("CreateFirstGlobalAdministrator() error = %v, want ErrSetupAlreadyCompleted", err)
	}
}

func TestPrivilegedGrantExemptionNeedsASingleAdministratorAccount(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := openIsolatedDatabase(t, ctx, requireAuthTestDatabaseURL(t))
	applyMigrations(t, ctx, pool)
	accessStore := store.NewAccessManagementStore(pool)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		adminOneID   = "75000000-0000-4000-8000-000000000030"
		adminTwoID   = "75000000-0000-4000-8000-000000000031"
		targetID     = "75000000-0000-4000-8000-000000000032"
		adminTwoBind = "75000000-0000-4000-8000-000000000033"
		targetBind   = "75000000-0000-4000-8000-000000000034"
		expiredID    = "75000000-0000-4000-8000-000000000038"
		expiredBind  = "75000000-0000-4000-8000-000000000039"
	)
	if _, err := pool.Exec(ctx, `
INSERT INTO users (
    id, username_normalized, display_name, password_hash, status,
    locked_at, lock_expires_at, password_changed_at
) VALUES
    ($1, 'single-admin', 'Single Admin', 'not-used', 'active', NULL, NULL, $4),
    ($2, 'locked-admin', 'Locked Admin', 'not-used', 'locked', $4, $4 + interval '1 hour', $4),
    ($3, 'grant-target', 'Grant Target', 'not-used', 'active', NULL, NULL, $4),
    ($5, 'expired-admin', 'Expired Admin', 'not-used', 'active', NULL, NULL, $4)
`, adminOneID, adminTwoID, targetID, now, expiredID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO role_bindings (id, subject_id, role, scope_type, created_at, expires_at)
VALUES
    (gen_random_uuid(), $1, 'admin', 'global', $3, NULL),
    ($2, $4, 'admin', 'global', $3, NULL),
    ($5, $6, 'admin', 'global', $3 - interval '2 hours', $3 - interval '1 hour')
`, adminOneID, adminTwoBind, now, adminTwoID, expiredBind, expiredID); err != nil {
		t.Fatal(err)
	}

	// A locked second administrator is still a person to ask. The exemption is
	// for an install with nobody else, not for one whose second account happens
	// to be temporarily unavailable.
	if _, _, err := accessStore.CreateRoleBinding(ctx, store.CreateManagedRoleBindingParams{
		ID: targetBind, SubjectID: targetID, Role: "admin", ScopeType: "global",
		ActorUserID: adminOneID,
		RequestID:   "75000000-0000-4000-8000-000000000035", Now: now,
	}); !errors.Is(err, store.ErrApprovalRequired) {
		t.Fatalf("direct grant with a locked second admin error = %v, want ErrApprovalRequired", err)
	}

	// Removing the locked account's binding leaves an expired admin binding.
	// Expiry does not erase the fact that a second administrator account was
	// created, so the exemption is still not available.
	if _, err := accessStore.DeleteRoleBinding(ctx, store.DeleteManagedRoleBindingParams{
		BindingID: adminTwoBind, ActorUserID: adminOneID,
		RequestID: "75000000-0000-4000-8000-000000000036", Now: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := accessStore.CreateRoleBinding(ctx, store.CreateManagedRoleBindingParams{
		ID: targetBind, SubjectID: targetID, Role: "admin", ScopeType: "global",
		ActorUserID: adminOneID,
		RequestID:   "75000000-0000-4000-8000-00000000003a", Now: now,
	}); !errors.Is(err, store.ErrApprovalRequired) {
		t.Fatalf("direct grant with an expired admin account error = %v, want ErrApprovalRequired", err)
	}

	// Deleting the stale binding returns the install to a single-administrator
	// account set, and recovery is then the ordinary bootstrap grant.
	if _, err := accessStore.DeleteRoleBinding(ctx, store.DeleteManagedRoleBindingParams{
		BindingID: expiredBind, ActorUserID: adminOneID,
		RequestID: "75000000-0000-4000-8000-00000000003b", Now: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := accessStore.CreateRoleBinding(ctx, store.CreateManagedRoleBindingParams{
		ID: targetBind, SubjectID: targetID, Role: "admin", ScopeType: "global",
		ActorUserID: adminOneID,
		RequestID:   "75000000-0000-4000-8000-000000000037", Now: now,
	}); err != nil {
		t.Fatalf("direct grant as the only administrator error = %v", err)
	}
}

func TestApprovalRevalidatesRequesterRoleAndTarget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := openIsolatedDatabase(t, ctx, requireAuthTestDatabaseURL(t))
	applyMigrations(t, ctx, pool)
	accessStore := store.NewAccessManagementStore(pool)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		requesterID = "75000000-0000-4000-8000-000000000040"
		approverID  = "75000000-0000-4000-8000-000000000041"
		targetID    = "75000000-0000-4000-8000-000000000042"
		operatorID  = "75000000-0000-4000-8000-000000000043"
		privRoleID  = "75000000-0000-4000-8000-000000000044"
		opRoleID    = "75000000-0000-4000-8000-000000000045"
		opBindID    = "75000000-0000-4000-8000-000000000046"
	)
	if _, err := pool.Exec(ctx, `
INSERT INTO users (
    id, username_normalized, display_name, password_hash, status,
    password_changed_at
) VALUES
    ($1, 'approval-requester', 'Approval Requester', 'not-used', 'active', $5),
    ($2, 'approval-approver', 'Approval Approver', 'not-used', 'active', $5),
    ($3, 'approval-target', 'Approval Target', 'not-used', 'active', $5),
    ($4, 'approval-operator', 'Approval Operator', 'not-used', 'active', $5)
`, requesterID, approverID, targetID, operatorID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO role_bindings (id, subject_id, role, scope_type, created_at)
VALUES
    (gen_random_uuid(), $1, 'admin', 'global', $3),
    (gen_random_uuid(), $2, 'admin', 'global', $3)
`, requesterID, approverID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO roles (id, name, display_name, permissions, created_at, updated_at)
VALUES
    ($1, 'priv-role', 'Privileged Role',
        ARRAY['rbac.manage', 'user.manage']::text[], $3, $3),
    ($2, 'operator-role', 'Operator Role',
        ARRAY['rbac.manage', 'user.manage']::text[], $3, $3)
`, privRoleID, opRoleID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO role_bindings (id, subject_id, role, scope_type, created_at)
VALUES ($1, $2, 'operator-role', 'global', $3)
`, opBindID, operatorID, now); err != nil {
		t.Fatal(err)
	}

	request, _, err := accessStore.RequestRoleBindingApproval(
		ctx,
		store.RequestRoleBindingApprovalParams{
			ID:        "75000000-0000-4000-8000-000000000047",
			SubjectID: targetID, Role: "priv-role", ScopeType: "global",
			GrantExpiresAt:   timePointer(now.Add(2 * time.Hour)),
			RequestExpiresAt: now.Add(time.Hour),
			RequestedBy:      requesterID, Reason: "incident cover",
			RequestID: "75000000-0000-4000-8000-000000000048", Now: now,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if request.RolePermissions == nil ||
		len(request.RolePermissions) != 2 {
		t.Fatalf("approval did not capture role permissions: %+v", request.RolePermissions)
	}

	// Requester disabled after the request: the approval cannot still act as
	// the source of that grant.
	if _, err := pool.Exec(ctx,
		"UPDATE users SET status = 'disabled' WHERE id = $1", requesterID,
	); err != nil {
		t.Fatal(err)
	}
	if _, _, err := accessStore.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: request.ID,
			BindingID:  "75000000-0000-4000-8000-000000000049",
			ApprovedBy: approverID,
			RequestID:  "75000000-0000-4000-8000-000000000050",
			Now:        now.Add(time.Minute),
		},
	); !errors.Is(err, store.ErrRoleBindingApprovalRequesterInvalid) {
		t.Fatalf("approval with a disabled requester error = %v", err)
	}
	if _, err := pool.Exec(ctx,
		"UPDATE users SET status = 'active' WHERE id = $1", requesterID,
	); err != nil {
		t.Fatal(err)
	}

	// The role changed after the request: the approver would be deciding a
	// different permission set than the one displayed when it was raised.
	if _, err := pool.Exec(ctx, `
UPDATE roles SET permissions = ARRAY['rbac.manage']::text[], updated_at = $2
WHERE id = $1
`, privRoleID, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := accessStore.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: request.ID,
			BindingID:  "75000000-0000-4000-8000-000000000051",
			ApprovedBy: approverID,
			RequestID:  "75000000-0000-4000-8000-000000000052",
			Now:        now.Add(2 * time.Minute),
		},
	); !errors.Is(err, store.ErrRoleBindingApprovalRoleChanged) {
		t.Fatalf("approval after a role change error = %v", err)
	}

	// Restore the role and make a fresh request for the target-self checks.
	if _, err := pool.Exec(ctx, `
UPDATE roles SET permissions = ARRAY['rbac.manage', 'user.manage']::text[]
WHERE id = $1
`, privRoleID); err != nil {
		t.Fatal(err)
	}
	second, _, err := accessStore.RequestRoleBindingApproval(
		ctx,
		store.RequestRoleBindingApprovalParams{
			ID:        "75000000-0000-4000-8000-000000000053",
			SubjectID: targetID, Role: "priv-role", ScopeType: "global",
			GrantExpiresAt:   timePointer(now.Add(2 * time.Hour)),
			RequestExpiresAt: now.Add(time.Hour),
			RequestedBy:      requesterID, Reason: "target self check",
			RequestID: "75000000-0000-4000-8000-000000000054", Now: now.Add(3 * time.Minute),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := accessStore.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: second.ID,
			BindingID:  "75000000-0000-4000-8000-000000000055",
			ApprovedBy: targetID,
			RequestID:  "75000000-0000-4000-8000-000000000056",
			Now:        now.Add(4 * time.Minute),
		},
	); !errors.Is(err, store.ErrRoleBindingApprovalSelfDecision) {
		t.Fatalf("target self-approval error = %v", err)
	}
	if _, err := accessStore.RejectRoleBindingApproval(
		ctx,
		store.RejectRoleBindingApprovalParams{
			ApprovalID: second.ID,
			RejectedBy: targetID,
			RequestID:  "75000000-0000-4000-8000-000000000057",
			Now:        now.Add(4 * time.Minute),
		},
	); !errors.Is(err, store.ErrRoleBindingApprovalSelfDecision) {
		t.Fatalf("target self-rejection error = %v", err)
	}

	// The operator can request the same grant, but losing the binding that
	// authorizes them before approval means the request has no valid requester
	// any more.
	operatorRequest, _, err := accessStore.RequestRoleBindingApproval(
		ctx,
		store.RequestRoleBindingApprovalParams{
			ID:        "75000000-0000-4000-8000-000000000059",
			SubjectID: targetID, Role: "priv-role", ScopeType: "global",
			GrantExpiresAt:   timePointer(now.Add(2 * time.Hour)),
			RequestExpiresAt: now.Add(time.Hour),
			RequestedBy:      operatorID, Reason: "operator request",
			RequestID: "75000000-0000-4000-8000-00000000005a", Now: now.Add(5 * time.Minute),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accessStore.DeleteRoleBinding(ctx, store.DeleteManagedRoleBindingParams{
		BindingID: opBindID, ActorUserID: requesterID,
		RequestID: "75000000-0000-4000-8000-000000000058", Now: now.Add(6 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := accessStore.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: operatorRequest.ID,
			BindingID:  "75000000-0000-4000-8000-00000000005b",
			ApprovedBy: approverID,
			RequestID:  "75000000-0000-4000-8000-00000000005c",
			Now:        now.Add(7 * time.Minute),
		},
	); !errors.Is(err, store.ErrRoleBindingApprovalRequesterInvalid) {
		t.Fatalf("approval after requester revocation error = %v", err)
	}
}

func TestApprovalRequestReplayAndBindingConflictRequireExactSemantics(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := openIsolatedDatabase(t, ctx, requireAuthTestDatabaseURL(t))
	applyMigrations(t, ctx, pool)
	accessStore := store.NewAccessManagementStore(pool)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		adminID  = "75000000-0000-4000-8000-000000000060"
		adminTwo = "75000000-0000-4000-8000-000000000061"
		targetID = "75000000-0000-4000-8000-000000000062"
	)
	if _, err := pool.Exec(ctx, `
INSERT INTO users (
    id, username_normalized, display_name, password_hash, status,
    password_changed_at
) VALUES
    ($1, 'replay-admin', 'Replay Admin', 'not-used', 'active', $4),
    ($2, 'replay-admin-two', 'Replay Admin Two', 'not-used', 'active', $4),
    ($3, 'replay-target', 'Replay Target', 'not-used', 'active', $4)
`, adminID, adminTwo, targetID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO role_bindings (id, subject_id, role, scope_type, created_at)
VALUES
    (gen_random_uuid(), $1, 'admin', 'global', $3),
    (gen_random_uuid(), $2, 'admin', 'global', $3)
`, adminID, adminTwo, now); err != nil {
		t.Fatal(err)
	}

	base := store.RequestRoleBindingApprovalParams{
		ID:        "75000000-0000-4000-8000-000000000063",
		SubjectID: targetID, Role: "admin", ScopeType: "global",
		GrantExpiresAt:   timePointer(now.Add(2 * time.Hour)),
		RequestExpiresAt: now.Add(time.Hour),
		RequestedBy:      adminID, Reason: "replay reason",
		RequestID: "75000000-0000-4000-8000-000000000064", Now: now,
	}
	first, replayed, err := accessStore.RequestRoleBindingApproval(ctx, base)
	if err != nil || replayed {
		t.Fatalf("first request = %+v, %t, %v", first, replayed, err)
	}
	same := base
	same.ID = "75000000-0000-4000-8000-000000000065"
	same.RequestExpiresAt = now.Add(30 * time.Minute)
	again, replayed, err := accessStore.RequestRoleBindingApproval(ctx, same)
	if err != nil || !replayed || again.ID != first.ID {
		t.Fatalf("same request replay = %+v, %t, %v", again, replayed, err)
	}

	for name, mutate := range map[string]func(*store.RequestRoleBindingApprovalParams){
		"requester": func(input *store.RequestRoleBindingApprovalParams) {
			input.RequestedBy = adminTwo
		},
		"subject": func(input *store.RequestRoleBindingApprovalParams) {
			input.SubjectID = adminTwo
		},
		"role": func(input *store.RequestRoleBindingApprovalParams) {
			input.Role = "viewer"
		},
		"scope": func(input *store.RequestRoleBindingApprovalParams) {
			input.ScopeType = "tenant"
		},
		"expiry": func(input *store.RequestRoleBindingApprovalParams) {
			input.GrantExpiresAt = timePointer(now.Add(3 * time.Hour))
		},
		"reason": func(input *store.RequestRoleBindingApprovalParams) {
			input.Reason = "different reason"
		},
	} {
		t.Run("replay "+name, func(t *testing.T) {
			input := base
			mutate(&input)
			if _, _, err := accessStore.RequestRoleBindingApproval(
				ctx, input,
			); !errors.Is(err, store.ErrRoleBindingApprovalConflict) {
				t.Fatalf("replay with changed %s error = %v", name, err)
			}
		})
	}

	created, replayed, err := accessStore.CreateRoleBinding(
		ctx,
		store.CreateManagedRoleBindingParams{
			ID:        "75000000-0000-4000-8000-000000000066",
			SubjectID: targetID, Role: "viewer", ScopeType: "global",
			ExpiresAt:   timePointer(now.Add(time.Hour)),
			ActorUserID: adminID,
			RequestID:   "75000000-0000-4000-8000-000000000067", Now: now,
		},
	)
	if err != nil || replayed {
		t.Fatalf("first binding = %+v, %t, %v", created, replayed, err)
	}
	if _, _, err := accessStore.CreateRoleBinding(
		ctx,
		store.CreateManagedRoleBindingParams{
			ID:        "75000000-0000-4000-8000-000000000068",
			SubjectID: targetID, Role: "viewer", ScopeType: "global",
			ExpiresAt:   timePointer(now.Add(2 * time.Hour)),
			ActorUserID: adminID,
			RequestID:   "75000000-0000-4000-8000-000000000069", Now: now,
		},
	); !errors.Is(err, store.ErrRoleBindingConflict) {
		t.Fatalf("different expiry conflict error = %v", err)
	}
	replayedBinding, replayed, err := accessStore.CreateRoleBinding(
		ctx,
		store.CreateManagedRoleBindingParams{
			ID:        "75000000-0000-4000-8000-000000000070",
			SubjectID: targetID, Role: "viewer", ScopeType: "global",
			ExpiresAt:   timePointer(now.Add(time.Hour)),
			ActorUserID: adminID,
			RequestID:   "75000000-0000-4000-8000-000000000071", Now: now,
		},
	)
	if err != nil || !replayed || replayedBinding.ID != created.ID {
		t.Fatalf("exact binding replay = %+v, %t, %v", replayedBinding, replayed, err)
	}
}

func TestApprovalListingUsesOneClockAndExpiryDoesNotBlockDeletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := openIsolatedDatabase(t, ctx, requireAuthTestDatabaseURL(t))
	applyMigrations(t, ctx, pool)
	accessStore := store.NewAccessManagementStore(pool)
	service := accessmanagement.NewService(accessStore, accessmanagement.Config{
		MaxConcurrentPasswordHashes: 1,
	})
	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		adminID           = "75000000-0000-4000-8000-000000000080"
		targetID          = "75000000-0000-4000-8000-000000000081"
		roleID            = "75000000-0000-4000-8000-000000000082"
		tenantID          = "75000000-0000-4000-8000-000000000083"
		projectID         = "75000000-0000-4000-8000-000000000084"
		approvalID        = "75000000-0000-4000-8000-000000000085"
		projectApprovalID = "75000000-0000-4000-8000-000000000086"
	)
	if _, err := pool.Exec(ctx, `
INSERT INTO users (
    id, username_normalized, display_name, password_hash, status,
    password_changed_at
) VALUES
    ($1, 'clock-admin', 'Clock Admin', 'not-used', 'active', $3),
    ($2, 'clock-target', 'Clock Target', 'not-used', 'active', $3)
`, adminID, targetID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO role_bindings (id, subject_id, role, scope_type, created_at)
VALUES (gen_random_uuid(), $1, 'admin', 'global', $2)
`, adminID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO roles (id, name, display_name, permissions, created_at, updated_at)
VALUES ($1, 'clock-role', 'Clock Role', ARRAY['application.manage']::text[], $2, $2)
`, roleID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO tenants (id, name, status) VALUES ($1, 'Clock Tenant', 'active')
`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO projects (id, tenant_id, name, status)
VALUES ($1, $2, 'Clock Project', 'active')
`, projectID, tenantID); err != nil {
		t.Fatal(err)
	}

	request, _, err := accessStore.RequestRoleBindingApproval(
		ctx,
		store.RequestRoleBindingApprovalParams{
			ID: approvalID, SubjectID: targetID, Role: "clock-role",
			ScopeType:        "global",
			GrantExpiresAt:   timePointer(now.Add(2 * time.Minute)),
			RequestExpiresAt: now.Add(24 * time.Hour),
			RequestedBy:      adminID, Reason: "clock check",
			RequestID: "75000000-0000-4000-8000-000000000087", Now: now,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	// The request may not outlive its grant.
	if request.RequestExpiresAt.After(now.Add(2 * time.Minute)) {
		t.Fatalf("request expiry = %s, want no later than the grant expiry",
			request.RequestExpiresAt)
	}

	pending, err := service.ListRoleBindingApprovals(
		ctx,
		accessmanagement.ListRoleBindingApprovalsInput{
			Status: "pending", Now: now, Page: testPageRequest(t),
		},
	)
	if err != nil || len(pending.Approvals) != 1 || pending.Page.Total != 1 {
		t.Fatalf("pending at request time = %+v / %d, %v",
			pending.Approvals, pending.Page.Total, err)
	}
	// A row written before requests were capped by their grant can have a
	// request deadline later than the grant's own expiry. It is already expired
	// for every read, not only once something tries to approve it.
	if _, err := pool.Exec(ctx, `
INSERT INTO role_binding_approvals (
    id, subject_id, role, scope_type, role_permissions, grant_expires_at,
    request_expires_at, requested_by, reason, request_id, created_at
) VALUES (
    '75000000-0000-4000-8000-000000000098', $1, 'clock-role', 'global',
    ARRAY['application.manage']::text[], $2::timestamptz - interval '1 hour',
    $2::timestamptz + interval '1 hour', $3, 'legacy grant expiry',
    '75000000-0000-4000-8000-000000000099', $2::timestamptz - interval '3 hours'
)
`, targetID, now, adminID); err != nil {
		t.Fatal(err)
	}
	later := now.Add(3 * time.Minute)
	expired, err := service.ListRoleBindingApprovals(
		ctx,
		accessmanagement.ListRoleBindingApprovalsInput{
			Status: "expired", Now: later, Page: testPageRequest(t),
		},
	)
	if err != nil || len(expired.Approvals) != 2 ||
		expired.Page.Total != 2 {
		t.Fatalf("expired at later clock = %+v / %d, %v",
			expired.Approvals, expired.Page.Total, err)
	}
	for _, item := range expired.Approvals {
		if item.Status != "expired" {
			t.Fatalf("expired list item status = %q", item.Status)
		}
	}
	pendingLater, err := service.ListRoleBindingApprovals(
		ctx,
		accessmanagement.ListRoleBindingApprovalsInput{
			Status: "pending", Now: later, Page: testPageRequest(t),
		},
	)
	if err != nil || len(pendingLater.Approvals) != 0 ||
		pendingLater.Page.Total != 0 {
		t.Fatalf("pending at later clock = %+v / %d, %v",
			pendingLater.Approvals, pendingLater.Page.Total, err)
	}
	detail, err := service.GetRoleBindingApproval(ctx, approvalID, later)
	if err != nil || detail.Status != "expired" {
		t.Fatalf("detail after expiry = %+v, %v", detail, err)
	}

	if _, _, err := accessStore.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: approvalID,
			BindingID:  "75000000-0000-4000-8000-000000000088",
			ApprovedBy: adminID,
			RequestID:  "75000000-0000-4000-8000-000000000089",
			Now:        later,
		},
	); !errors.Is(err, store.ErrRoleBindingApprovalExpired) {
		t.Fatalf("late approval error = %v", err)
	}
	if _, _, err := accessStore.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: approvalID,
			BindingID:  "75000000-0000-4000-8000-000000000090",
			ApprovedBy: adminID,
			RequestID:  "75000000-0000-4000-8000-000000000091",
			Now:        later,
		},
	); !errors.Is(err, store.ErrRoleBindingApprovalConflict) {
		t.Fatalf("repeated late approval error = %v", err)
	}
	var decisionAudits int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM audit_events
WHERE action IN ('role_binding_approval.approve', 'role_binding_approval.reject')
`).Scan(&decisionAudits); err != nil {
		t.Fatal(err)
	}
	if decisionAudits != 0 {
		t.Fatalf("expired request produced %d decision audits", decisionAudits)
	}

	// Rejection follows the same clock and writes no decision audit either.
	rejectApproval, _, err := accessStore.RequestRoleBindingApproval(
		ctx,
		store.RequestRoleBindingApprovalParams{
			ID: "75000000-0000-4000-8000-000000000095", SubjectID: targetID,
			Role: "clock-role", ScopeType: "global",
			GrantExpiresAt:   timePointer(now.Add(2 * time.Minute)),
			RequestExpiresAt: now.Add(time.Hour),
			RequestedBy:      adminID, Reason: "reject clock check",
			RequestID: "75000000-0000-4000-8000-000000000096", Now: now,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accessStore.RejectRoleBindingApproval(
		ctx,
		store.RejectRoleBindingApprovalParams{
			ApprovalID: rejectApproval.ID,
			RejectedBy: adminID,
			RequestID:  "75000000-0000-4000-8000-000000000097",
			Now:        later,
		},
	); !errors.Is(err, store.ErrRoleBindingApprovalExpired) {
		t.Fatalf("late rejection error = %v", err)
	}
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM audit_events
WHERE action = 'role_binding_approval.reject'
`).Scan(&decisionAudits); err != nil {
		t.Fatal(err)
	}
	if decisionAudits != 0 {
		t.Fatalf("expired rejection produced %d decision audits", decisionAudits)
	}

	// History must not make the role undeletable. A pending request that names
	// it survives as evidence; approval then reports the role as changed.
	if _, err := accessStore.DeleteRole(ctx, store.DeleteManagedRoleParams{
		RoleID: roleID, ActorUserID: adminID,
		RequestID: "75000000-0000-4000-8000-000000000092", Now: now,
	}); err != nil {
		t.Fatalf("DeleteRole() with approval history error = %v", err)
	}
	// Same for a Project. The approval row is kept, but no longer holds the
	// Project open.
	projectApproval, _, err := accessStore.RequestRoleBindingApproval(
		ctx,
		store.RequestRoleBindingApprovalParams{
			ID: projectApprovalID, SubjectID: targetID, Role: "viewer",
			ScopeType: "project", TenantID: tenantID, ProjectID: projectID,
			RequestExpiresAt: now.Add(time.Hour), RequestedBy: adminID,
			Reason:    "project deletion history",
			RequestID: "75000000-0000-4000-8000-000000000093", Now: now,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewResourceManagementStore(pool).DeleteProject(
		ctx,
		store.DeleteProjectParams{
			ProjectID: projectID, ActorUserID: adminID,
			RequestID: "75000000-0000-4000-8000-000000000094", Now: now,
		},
	); err != nil {
		t.Fatalf("DeleteProject() with approval history error = %v", err)
	}
	var approvalRows int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM role_binding_approvals WHERE id IN ($1, $2)",
		approvalID, projectApproval.ID,
	).Scan(&approvalRows); err != nil {
		t.Fatal(err)
	}
	if approvalRows != 2 {
		t.Fatalf("approval history rows = %d, want 2", approvalRows)
	}
}

func TestConcurrentApprovalHasOneDecisionAndOneAudit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := openIsolatedDatabase(t, ctx, requireAuthTestDatabaseURL(t))
	applyMigrations(t, ctx, pool)
	accessStore := store.NewAccessManagementStore(pool)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		requesterID = "75000000-0000-4000-8000-0000000000a0"
		approverOne = "75000000-0000-4000-8000-0000000000a1"
		approverTwo = "75000000-0000-4000-8000-0000000000a2"
		targetID    = "75000000-0000-4000-8000-0000000000a3"
	)
	if _, err := pool.Exec(ctx, `
INSERT INTO users (
    id, username_normalized, display_name, password_hash, status,
    password_changed_at
) VALUES
    ($1, 'concurrent-requester', 'Concurrent Requester', 'not-used', 'active', $5),
    ($2, 'concurrent-approver-one', 'Concurrent Approver One', 'not-used', 'active', $5),
    ($3, 'concurrent-approver-two', 'Concurrent Approver Two', 'not-used', 'active', $5),
    ($4, 'concurrent-target', 'Concurrent Target', 'not-used', 'active', $5)
`, requesterID, approverOne, approverTwo, targetID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO role_bindings (id, subject_id, role, scope_type, created_at)
VALUES
    (gen_random_uuid(), $1, 'admin', 'global', $4),
    (gen_random_uuid(), $2, 'admin', 'global', $4),
    (gen_random_uuid(), $3, 'admin', 'global', $4)
`, requesterID, approverOne, approverTwo, now); err != nil {
		t.Fatal(err)
	}
	approval, _, err := accessStore.RequestRoleBindingApproval(
		ctx,
		store.RequestRoleBindingApprovalParams{
			ID:        "75000000-0000-4000-8000-0000000000a4",
			SubjectID: targetID, Role: "admin", ScopeType: "global",
			GrantExpiresAt:   timePointer(now.Add(2 * time.Hour)),
			RequestExpiresAt: now.Add(time.Hour),
			RequestedBy:      requesterID, Reason: "concurrent decision",
			RequestID: "75000000-0000-4000-8000-0000000000a5", Now: now,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	var wait sync.WaitGroup
	results := make(chan error, 2)
	decisions := []struct {
		approver  string
		bindingID string
		requestID string
	}{
		{approverOne, "75000000-0000-4000-8000-0000000000b0", "75000000-0000-4000-8000-0000000000c0"},
		{approverTwo, "75000000-0000-4000-8000-0000000000b1", "75000000-0000-4000-8000-0000000000c1"},
	}
	for _, decision := range decisions {
		decision := decision
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, _, err := accessStore.ApproveRoleBindingApproval(
				ctx,
				store.ApproveRoleBindingApprovalParams{
					ApprovalID: approval.ID,
					BindingID:  decision.bindingID,
					ApprovedBy: decision.approver,
					RequestID:  decision.requestID,
					Now:        now.Add(time.Minute),
				},
			)
			results <- err
		}()
	}
	wait.Wait()
	close(results)
	successes := 0
	conflicts := 0
	for err := range results {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, store.ErrRoleBindingApprovalConflict):
			conflicts++
		default:
			t.Fatalf("concurrent approval error = %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent decisions = %d success / %d conflict", successes, conflicts)
	}
	var audits int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM audit_events
WHERE action = 'role_binding_approval.approve' AND target_id = $1
`, approval.ID).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("approval audit count = %d, want 1", audits)
	}
}

func TestApprovalRequiresManagementPermissionAtRequestAndDecision(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := openIsolatedDatabase(t, ctx, requireAuthTestDatabaseURL(t))
	applyMigrations(t, ctx, pool)
	accessStore := store.NewAccessManagementStore(pool)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		adminOneID      = "75000000-0000-4000-8000-000000000070"
		adminTwoID      = "75000000-0000-4000-8000-000000000071"
		requesterID     = "75000000-0000-4000-8000-000000000072"
		approverID      = "75000000-0000-4000-8000-000000000073"
		targetID        = "75000000-0000-4000-8000-000000000074"
		onlyUserID      = "75000000-0000-4000-8000-000000000075"
		requesterRoleID = "75000000-0000-4000-8000-000000000076"
		approverRoleID  = "75000000-0000-4000-8000-000000000077"
		managedRoleID   = "75000000-0000-4000-8000-000000000078"
		onlyUserRoleID  = "75000000-0000-4000-8000-000000000079"
		firstRequestID  = "75000000-0000-4000-8000-00000000007a"
		secondRequestID = "75000000-0000-4000-8000-00000000007b"
	)
	if _, err := pool.Exec(ctx, `
INSERT INTO users (
    id, username_normalized, display_name, password_hash, status,
    password_changed_at
) VALUES
    ($1, 'manager-admin-one', 'Manager Admin One', 'not-used', 'active', $6),
    ($2, 'manager-admin-two', 'Manager Admin Two', 'not-used', 'active', $6),
    ($3, 'manager-requester', 'Manager Requester', 'not-used', 'active', $6),
    ($4, 'manager-approver', 'Manager Approver', 'not-used', 'active', $6),
    ($5, 'manager-target', 'Manager Target', 'not-used', 'active', $6),
    ($7, 'manager-only-user', 'Manager Only User', 'not-used', 'active', $6)
`, adminOneID, adminTwoID, requesterID, approverID, targetID, now, onlyUserID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO roles (id, name, display_name, permissions, created_at, updated_at)
VALUES
    ($1, 'requester-role', 'Requester Role',
        ARRAY['rbac.manage', 'user.manage']::text[], $4, $4),
    ($2, 'approver-role', 'Approver Role',
        ARRAY['rbac.manage', 'user.manage']::text[], $4, $4),
    ($3, 'managed-role', 'Managed Role',
        ARRAY['user.manage']::text[], $4, $4),
    ($5, 'only-user-role', 'Only User Role',
        ARRAY['user.manage']::text[], $4, $4)
`, requesterRoleID, approverRoleID, managedRoleID, now, onlyUserRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO role_bindings (id, subject_id, role, scope_type, created_at)
VALUES
    (gen_random_uuid(), $1, 'admin', 'global', $6),
    (gen_random_uuid(), $2, 'admin', 'global', $6),
    (gen_random_uuid(), $3, 'requester-role', 'global', $6),
    (gen_random_uuid(), $4, 'approver-role', 'global', $6),
    (gen_random_uuid(), $5, 'only-user-role', 'global', $6)
`, adminOneID, adminTwoID, requesterID, approverID, onlyUserID, now); err != nil {
		t.Fatal(err)
	}

	request := func(requestedBy, id, requestID string) (store.RoleBindingApproval, error) {
		t.Helper()
		approval, _, err := accessStore.RequestRoleBindingApproval(
			ctx,
			store.RequestRoleBindingApprovalParams{
				ID: id, SubjectID: targetID, Role: "managed-role",
				ScopeType:        "global",
				GrantExpiresAt:   timePointer(now.Add(2 * time.Hour)),
				RequestExpiresAt: now.Add(time.Hour),
				RequestedBy:      requestedBy, Reason: "management check",
				RequestID: requestID, Now: now,
			},
		)
		return approval, err
	}

	// Requesting is itself a `rbac.manage` action. Holding every permission the
	// role carries (`user.manage`) is not enough.
	if _, err := request(
		onlyUserID, "75000000-0000-4000-8000-00000000007c",
		"75000000-0000-4000-8000-00000000007d",
	); !errors.Is(err, store.ErrApprovalManagerRequired) {
		t.Fatalf("request without rbac.manage error = %v, want ErrApprovalManagerRequired", err)
	}

	first, err := request(
		requesterID, firstRequestID, "75000000-0000-4000-8000-00000000007e",
	)
	if err != nil {
		t.Fatal(err)
	}

	// The counterexample this rule exists for: the requester keeps `user.manage`
	// but loses `rbac.manage`. The role snapshot still matches and the grant is
	// still within what they hold, yet the request must not survive the loss of
	// the permission that authorized making it.
	if _, err := accessStore.UpdateRole(ctx, store.UpdateManagedRoleParams{
		RoleID:      requesterRoleID,
		DisplayName: "Requester Role",
		Permissions: []string{"user.manage"},
		ActorUserID: adminOneID,
		RequestID:   "75000000-0000-4000-8000-00000000007f",
		Now:         now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := accessStore.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: first.ID,
			BindingID:  "75000000-0000-4000-8000-000000000080",
			ApprovedBy: approverID,
			RequestID:  "75000000-0000-4000-8000-000000000081",
			Now:        now.Add(time.Minute),
		},
	); !errors.Is(err, store.ErrRoleBindingApprovalRequesterInvalid) {
		t.Fatalf("approval after requester lost rbac.manage error = %v", err)
	}

	// Now the approver/rejecter loses it too. A fresh request made by an
	// administrator is valid, but neither decision may proceed.
	second, err := request(
		adminOneID, secondRequestID, "75000000-0000-4000-8000-000000000082",
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accessStore.UpdateRole(ctx, store.UpdateManagedRoleParams{
		RoleID:      approverRoleID,
		DisplayName: "Approver Role",
		Permissions: []string{"user.manage"},
		ActorUserID: adminOneID,
		RequestID:   "75000000-0000-4000-8000-000000000083",
		Now:         now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := accessStore.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: second.ID,
			BindingID:  "75000000-0000-4000-8000-000000000084",
			ApprovedBy: approverID,
			RequestID:  "75000000-0000-4000-8000-000000000085",
			Now:        now.Add(2 * time.Minute),
		},
	); !errors.Is(err, store.ErrApprovalManagerRequired) {
		t.Fatalf("approval without rbac.manage error = %v", err)
	}
	if _, err := accessStore.RejectRoleBindingApproval(
		ctx,
		store.RejectRoleBindingApprovalParams{
			ApprovalID: second.ID,
			RejectedBy: approverID,
			RequestID:  "75000000-0000-4000-8000-000000000086",
			Now:        now.Add(2 * time.Minute),
		},
	); !errors.Is(err, store.ErrApprovalManagerRequired) {
		t.Fatalf("rejection without rbac.manage error = %v", err)
	}

	var bindings, approvals, approveAudits, rejectAudits int
	if err := pool.QueryRow(ctx, `
SELECT
    (SELECT count(*) FROM role_bindings WHERE role = 'managed-role'),
    (SELECT count(*) FROM role_binding_approvals WHERE role = 'managed-role'),
    (SELECT count(*) FROM audit_events WHERE action = 'role_binding_approval.approve'),
    (SELECT count(*) FROM audit_events WHERE action = 'role_binding_approval.reject')
`).Scan(&bindings, &approvals, &approveAudits, &rejectAudits); err != nil {
		t.Fatal(err)
	}
	if bindings != 0 {
		t.Fatalf("refused decisions wrote %d bindings", bindings)
	}
	if approvals != 2 {
		t.Fatalf("approval rows = %d, want the two requests only", approvals)
	}
	if approveAudits != 0 || rejectAudits != 0 {
		t.Fatalf("refused decisions wrote audits: approve=%d reject=%d", approveAudits, rejectAudits)
	}
}

func testPageRequest(t *testing.T) pagination.Request {
	t.Helper()
	return pagination.Request{Limit: 20, Offset: 0}
}
