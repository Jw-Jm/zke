package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"yce/pkg/server/store"
)

// Direct role and binding writes are themselves `rbac.manage` actions.
//
// The router authorizes the request before the handler runs, but the write then
// queues on the authorization mutation lock. These tests hold that lock, revoke
// the actor's management permission (or let a short-lived binding expire) while
// the write is waiting, and prove the write rechecks its own authority instead
// of proceeding on the decision the router made earlier. Keeping an ordinary
// permission from the same role is deliberate: the escalation ceiling still
// passes, so only the management check can refuse.
func TestDirectAuthorizationWritesRecheckManagementAfterLockWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := openIsolatedDatabase(t, ctx, requireAuthTestDatabaseURL(t))
	applyMigrations(t, ctx, pool)
	accessStore := store.NewAccessManagementStore(pool)

	const (
		actorID          = "76000000-0000-4000-8000-000000000001"
		subjectID        = "76000000-0000-4000-8000-000000000002"
		managerRoleID    = "76000000-0000-4000-8000-000000000003"
		managerBindID    = "76000000-0000-4000-8000-000000000004"
		ordinaryRoleID   = "76000000-0000-4000-8000-000000000005"
		ordinaryBindID   = "76000000-0000-4000-8000-000000000006"
		deleteRoleID     = "76000000-0000-4000-8000-000000000007"
		createRoleID     = "76000000-0000-4000-8000-000000000008"
		grantRoleID      = "76000000-0000-4000-8000-000000000009"
		createGrantBind  = "76000000-0000-4000-8000-00000000000a"
		ordinaryRoleName = "lock-ordinary"
		deleteRoleName   = "lock-delete-target"
		grantRoleName    = "lock-grant-target"
		createRoleName   = "lock-created"
	)
	if _, err := pool.Exec(ctx, `
INSERT INTO users (
    id, username_normalized, display_name, password_hash, status,
    password_changed_at
) VALUES
    ($1, 'lock-manager-actor', 'Lock Manager Actor', 'not-used', 'active', now()),
    ($2, 'lock-manager-subject', 'Lock Manager Subject', 'not-used', 'active', now())
`, actorID, subjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO roles (id, name, display_name, builtin, permissions)
VALUES
    ($1, 'lock-manager', 'Lock Manager', false,
        ARRAY['rbac.manage', 'tenant.read']),
    ($2, $5, 'Lock Ordinary', false, ARRAY['tenant.read']),
    ($3, $6, 'Lock Delete Target', false, ARRAY['tenant.read']),
    ($4, $7, 'Lock Grant Target', false, ARRAY['tenant.read'])
`, managerRoleID, ordinaryRoleID, deleteRoleID, grantRoleID,
		ordinaryRoleName, deleteRoleName, grantRoleName); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO role_bindings (id, subject_id, role, scope_type)
VALUES
    ($1, $2, 'lock-manager', 'global'),
    ($3, $4, $5, 'global')
`, managerBindID, actorID, ordinaryBindID, subjectID, ordinaryRoleName); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	requestPrefix := "76000000-0000-4000-8000-0000000001"
	type directWrite struct {
		name    string
		run     func(string) error
		applied func(context.Context) (bool, error)
	}
	writes := []directWrite{
		{
			name: "create role",
			run: func(requestID string) error {
				_, err := accessStore.CreateRole(ctx, store.CreateManagedRoleParams{
					ID: createRoleID, Name: createRoleName, DisplayName: "Created",
					Permissions: []string{"tenant.read"},
					ActorUserID: actorID, RequestID: requestID, Now: now,
				})
				return err
			},
			applied: func(ctx context.Context) (bool, error) {
				var exists bool
				err := pool.QueryRow(ctx,
					"SELECT EXISTS (SELECT 1 FROM roles WHERE id = $1)", createRoleID,
				).Scan(&exists)
				return exists, err
			},
		},
		{
			name: "update role",
			run: func(requestID string) error {
				_, err := accessStore.UpdateRole(ctx, store.UpdateManagedRoleParams{
					RoleID: ordinaryRoleID, DisplayName: "Renamed",
					Permissions: []string{"tenant.read"},
					ActorUserID: actorID, RequestID: requestID, Now: now,
				})
				return err
			},
			applied: func(ctx context.Context) (bool, error) {
				var displayName string
				err := pool.QueryRow(ctx,
					"SELECT display_name FROM roles WHERE id = $1", ordinaryRoleID,
				).Scan(&displayName)
				return displayName == "Renamed", err
			},
		},
		{
			name: "delete role",
			run: func(requestID string) error {
				_, err := accessStore.DeleteRole(ctx, store.DeleteManagedRoleParams{
					RoleID: deleteRoleID, ActorUserID: actorID,
					RequestID: requestID, Now: now,
				})
				return err
			},
			applied: func(ctx context.Context) (bool, error) {
				var exists bool
				err := pool.QueryRow(ctx,
					"SELECT EXISTS (SELECT 1 FROM roles WHERE id = $1)", deleteRoleID,
				).Scan(&exists)
				return !exists, err
			},
		},
		{
			name: "create binding",
			run: func(requestID string) error {
				_, _, err := accessStore.CreateRoleBinding(
					ctx,
					store.CreateManagedRoleBindingParams{
						ID: createGrantBind, SubjectID: subjectID, Role: grantRoleName,
						ScopeType: "global", ActorUserID: actorID,
						RequestID: requestID, Now: now,
					},
				)
				return err
			},
			applied: func(ctx context.Context) (bool, error) {
				var exists bool
				err := pool.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM role_bindings WHERE id = $1)
`, createGrantBind).Scan(&exists)
				return exists, err
			},
		},
		{
			name: "delete binding",
			run: func(requestID string) error {
				_, err := accessStore.DeleteRoleBinding(
					ctx,
					store.DeleteManagedRoleBindingParams{
						BindingID: ordinaryBindID, ActorUserID: actorID,
						RequestID: requestID, Now: now,
					},
				)
				return err
			},
			applied: func(ctx context.Context) (bool, error) {
				var exists bool
				err := pool.QueryRow(ctx,
					"SELECT EXISTS (SELECT 1 FROM role_bindings WHERE id = $1)",
					ordinaryBindID,
				).Scan(&exists)
				return !exists, err
			},
		},
	}

	scenarios := []struct {
		name        string
		mutate      func(context.Context) error
		settle      time.Duration
		wantApplied bool
		reset       func(context.Context) error
	}{
		{
			name: "management revoked but ordinary permissions kept",
			mutate: func(ctx context.Context) error {
				_, err := pool.Exec(ctx, `
UPDATE roles SET permissions = ARRAY['tenant.read'] WHERE id = $1
`, managerRoleID)
				return err
			},
			wantApplied: false,
			reset: func(ctx context.Context) error {
				_, err := pool.Exec(ctx, `
UPDATE roles SET permissions = ARRAY['rbac.manage', 'tenant.read'] WHERE id = $1
`, managerRoleID)
				return err
			},
		},
		{
			name: "short-lived management binding expires while waiting",
			mutate: func(ctx context.Context) error {
				_, err := pool.Exec(ctx, `
UPDATE role_bindings
SET expires_at = clock_timestamp() + interval '150 milliseconds'
WHERE id = $1
`, managerBindID)
				return err
			},
			settle: 300 * time.Millisecond,
			reset: func(ctx context.Context) error {
				_, err := pool.Exec(ctx,
					"UPDATE role_bindings SET expires_at = NULL WHERE id = $1",
					managerBindID,
				)
				return err
			},
		},
		{
			name:        "management still valid after the wait",
			wantApplied: true,
		},
	}

	for scenarioIndex, scenario := range scenarios {
		for writeIndex, write := range writes {
			name := scenario.name + ": " + write.name
			t.Run(name, func(t *testing.T) {
				err := runWithAuthorizationLock(
					t, ctx, pool, write.run,
					requestPrefix+string(rune('a'+scenarioIndex))+string(rune('a'+writeIndex)),
					scenario.mutate, scenario.settle,
				)
				if scenario.wantApplied {
					if err != nil {
						t.Fatalf("write error = %v, want nil", err)
					}
				} else if !errors.Is(err, store.ErrManagerRequired) {
					t.Fatalf("write error = %v, want ErrManagerRequired", err)
				}
				applied, checkErr := write.applied(ctx)
				if checkErr != nil {
					t.Fatal(checkErr)
				}
				if applied != scenario.wantApplied {
					t.Fatalf("write applied = %v, want %v", applied, scenario.wantApplied)
				}
				var successAudits int
				if err := pool.QueryRow(ctx, `
SELECT count(*) FROM audit_events
WHERE result = 'succeeded'
  AND action IN ('role.create', 'role.update', 'role.delete',
                 'role_binding.create', 'role_binding.delete')
`).Scan(&successAudits); err != nil {
					t.Fatal(err)
				}
				if !scenario.wantApplied && successAudits != 0 {
					t.Fatalf("refused writes produced %d success audits", successAudits)
				}
				if scenario.reset != nil {
					if err := scenario.reset(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if scenario.wantApplied {
					// A successful write is the expected original behaviour, but
					// it also mutates the fixture. Later cases in this scenario
					// use the same account, so clean the audit counter is not
					// needed; only the revoked/expired scenarios assert zero.
					return
				}
			})
		}
	}
}

// runWithAuthorizationLock holds the same advisory lock the store takes, starts
// a write that must queue on it, verifies it is actually waiting, applies the
// concurrent change, and only then releases the lock.
func runWithAuthorizationLock(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	run func(string) error,
	requestID string,
	mutate func(context.Context) error,
	settle time.Duration,
) error {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(context.Background()) }()
	if _, err := transaction.Exec(
		ctx, "SELECT pg_advisory_xact_lock($1)", int64(0x5a4b45415554484f),
	); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		result <- run(requestID)
	}()
	waitForAuthorizationLockWaiter(t, ctx, pool)
	select {
	case err := <-result:
		t.Fatalf("write completed while the authorization lock was held: %v", err)
	default:
	}
	if mutate != nil {
		if err := mutate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if settle > 0 {
		time.Sleep(settle)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil
	}
}

// waitForAuthorizationLockWaiter polls pg_stat_activity until the write is
// visibly blocked on a lock. A fixed sleep would let a slow scheduler run the
// write after the concurrent change instead of waiting for it, which would pass
// the assertion for the wrong reason.
func waitForAuthorizationLockWaiter(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := pool.QueryRow(ctx, `
SELECT count(*)
FROM pg_stat_activity
WHERE application_name = current_setting('application_name')
  AND wait_event_type = 'Lock'
`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("write never queued on the authorization lock")
}
