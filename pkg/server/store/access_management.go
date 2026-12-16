package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"yce/pkg/server/auditaction"
)

// userFilterSQL matches the Console's case-insensitive substring search over
// the identifiers an operator can see. position() is used rather than LIKE so
// that a search term containing % or _ needs no escaping.
//
// A lock is expired lazily: the row keeps `status = 'locked'` and its elapsed
// `lock_expires_at` until the next login attempt rewrites them. Filtering on the
// stored column would therefore answer "which accounts are locked" with accounts
// the login path already admits, so the filter compares against the effective
// status instead — the same condition `auth.Service.Login` evaluates.
const userFilterSQL = `
FROM users
WHERE (
    $1 = ''
    OR $1 = CASE
        WHEN status = 'locked' AND (lock_expires_at IS NULL OR lock_expires_at <= $3)
            THEN 'active'
        ELSE status
    END
  )
  AND (
    $2 = ''
    OR position($2 IN username_normalized) > 0
    OR position($2 IN lower(display_name)) > 0
    OR position($2 IN id::text) > 0
  )
`

func (store *AccessManagementStore) ListUsers(
	ctx context.Context,
	params ListManagedUsersParams,
) ([]ManagedUser, int, error) {
	return queryPage(
		ctx,
		store.pool,
		"SELECT count(*) "+userFilterSQL,
		`
SELECT
    id::text, username_normalized, display_name, status,
    failed_login_count, locked_at, lock_expires_at,
    password_changed_at, created_at, updated_at
`+userFilterSQL+`
ORDER BY username_normalized, id
LIMIT $4 OFFSET $5
`,
		[]any{params.Status, params.Search, params.Now},
		params.Page,
		func(rows pgx.Rows) (ManagedUser, error) {
			return scanManagedUser(rows)
		},
		"managed users",
	)
}

func (store *AccessManagementStore) GetUser(
	ctx context.Context,
	userID string,
) (ManagedUser, error) {
	item, err := scanManagedUser(store.pool.QueryRow(ctx, `
SELECT
    id::text, username_normalized, display_name, status,
    failed_login_count, locked_at, lock_expires_at,
    password_changed_at, created_at, updated_at
FROM users
WHERE id = $1
`, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ManagedUser{}, ErrAccessUserNotFound
	}
	if err != nil {
		return ManagedUser{}, fmt.Errorf("get managed user: %w", err)
	}
	return item, nil
}

func (store *AccessManagementStore) UpdateUser(
	ctx context.Context,
	input UpdateManagedUserParams,
) (ManagedUser, error) {
	transaction, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ManagedUser{}, fmt.Errorf("begin managed user update: %w", err)
	}
	defer rollbackTransaction(transaction)
	// Locked before the guard for the same reason the other write paths do it:
	// the row must not change identity between being judged and being written.
	if _, err := transaction.Exec(
		ctx,
		"SELECT 1 FROM users WHERE id = $1 FOR UPDATE",
		input.UserID,
	); err != nil {
		return ManagedUser{}, fmt.Errorf("lock managed user for update: %w", err)
	}
	// A display name is not access, and this guard is not about the field. It is
	// about the account: a global administrator's is not one that anybody outside
	// the group gets to act on, and carving out the operations that happen to be
	// harmless leaves the rule to be re-derived per operation, by whoever adds
	// the next one. Renaming is the cheapest possible test of that rule, which is
	// why it is the one that was missing.
	if err := ensureGlobalAdminTargetAllowed(
		ctx, transaction, input.ActorUserID, input.UserID,
	); err != nil {
		return ManagedUser{}, err
	}
	item, err := scanManagedUser(transaction.QueryRow(ctx, `
UPDATE users
SET display_name = $2, updated_at = GREATEST(updated_at, $4)
WHERE id = $1
  AND EXISTS (SELECT 1 FROM users WHERE id = $3 AND status = 'active')
RETURNING
    id::text, username_normalized, display_name, status,
    failed_login_count, locked_at, lock_expires_at,
    password_changed_at, created_at, updated_at
`, input.UserID, input.DisplayName, input.ActorUserID, input.Now))
	if errors.Is(err, pgx.ErrNoRows) {
		return ManagedUser{}, ErrAccessUserNotFound
	}
	if err != nil {
		return ManagedUser{}, fmt.Errorf("update managed user: %w", err)
	}
	if err := insertGlobalAccessAudit(
		ctx, transaction, input.ActorUserID, auditaction.UserUpdate, auditaction.TargetUser,
		input.UserID, "succeeded", input.RequestID, input.Now,
	); err != nil {
		return ManagedUser{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return ManagedUser{}, fmt.Errorf("commit managed user update: %w", err)
	}
	return item, nil
}

func (store *AccessManagementStore) DeleteUser(
	ctx context.Context,
	input DeleteManagedUserParams,
) (ManagedUser, error) {
	transaction, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ManagedUser{}, fmt.Errorf("begin managed user deletion: %w", err)
	}
	defer rollbackTransaction(transaction)
	if err := lockAuthorizationMutation(ctx, transaction); err != nil {
		return ManagedUser{}, err
	}
	item, err := scanManagedUser(transaction.QueryRow(ctx, `
SELECT
    id::text, username_normalized, display_name, status,
    failed_login_count, locked_at, lock_expires_at,
    password_changed_at, created_at, updated_at
FROM users
WHERE id = $1
  AND EXISTS (SELECT 1 FROM users WHERE id = $2 AND status = 'active')
FOR UPDATE
`, input.UserID, input.ActorUserID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ManagedUser{}, ErrAccessUserNotFound
	}
	if err != nil {
		return ManagedUser{}, fmt.Errorf("lock managed user deletion: %w", err)
	}
	// DeleteRoleBinding locks a binding row before checking the last-admin
	// invariant. Lock this user's bindings in the same order so concurrent
	// user and binding deletion cannot deadlock.
	rows, err := transaction.Query(ctx, `
SELECT id
FROM role_bindings
WHERE subject_id = $1
ORDER BY id
FOR UPDATE
`, input.UserID)
	if err != nil {
		return ManagedUser{}, fmt.Errorf("lock managed user role bindings: %w", err)
	}
	for rows.Next() {
		var bindingID string
		if err := rows.Scan(&bindingID); err != nil {
			rows.Close()
			return ManagedUser{}, fmt.Errorf("scan managed user role binding lock: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return ManagedUser{}, fmt.Errorf("iterate managed user role binding locks: %w", err)
	}
	rows.Close()
	if err := ensureNotLastGlobalAdmin(ctx, transaction, input.ActorUserID, input.UserID); err != nil {
		return ManagedUser{}, err
	}
	if err := ensureTargetAuthorityWithinActor(
		ctx, transaction, input.ActorUserID, input.UserID,
	); err != nil {
		return ManagedUser{}, err
	}
	// Audit before removing the target so fill_audit_event_names can snapshot
	// the username. Audit rows have no user foreign key and intentionally
	// outlive both the target and the actor they describe.
	if err := insertGlobalAccessAudit(
		ctx, transaction, input.ActorUserID, auditaction.UserDelete, auditaction.TargetUser,
		input.UserID, "succeeded", input.RequestID, input.Now,
	); err != nil {
		return ManagedUser{}, err
	}
	for _, statement := range []struct {
		sql         string
		description string
	}{
		{"DELETE FROM user_sessions WHERE user_id = $1", "managed user sessions"},
		{"DELETE FROM role_bindings WHERE subject_id = $1", "managed user role bindings"},
		// Only the private ones. A saved metrics query shared into a Project
		// belongs to that Project's library from the moment it was shared, and
		// its foreign key sets the owner to null so it survives its author;
		// one nobody else could ever see has nothing to survive for.
		{`DELETE FROM metrics_saved_queries
WHERE owner_user_id = $1 AND visibility = 'private'`, "managed user saved metrics queries"},
		{"DELETE FROM users WHERE id = $1", "managed user"},
	} {
		if _, err := transaction.Exec(ctx, statement.sql, input.UserID); err != nil {
			return ManagedUser{}, fmt.Errorf("delete %s: %w", statement.description, err)
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return ManagedUser{}, fmt.Errorf("commit managed user deletion: %w", err)
	}
	return item, nil
}

func (store *AccessManagementStore) CreateUser(
	ctx context.Context,
	input CreateManagedUserParams,
) (ManagedUser, error) {
	transaction, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ManagedUser{}, fmt.Errorf("begin managed user creation: %w", err)
	}
	defer rollbackTransaction(transaction)
	item, err := scanManagedUser(transaction.QueryRow(ctx, `
INSERT INTO users (
    id, username_normalized, display_name, password_hash, status,
    failed_login_count, password_changed_at, created_at, updated_at
)
SELECT
    $1, $2, $3, $4, 'active', 0, $6, $6, $6
FROM users
WHERE id = $5 AND status = 'active'
RETURNING
    id::text, username_normalized, display_name, status,
    failed_login_count, locked_at, lock_expires_at,
    password_changed_at, created_at, updated_at
`,
		input.ID,
		input.Username,
		input.DisplayName,
		input.PasswordHash,
		input.ActorUserID,
		input.Now,
	))
	if err != nil {
		var databaseError *pgconn.PgError
		if errors.As(err, &databaseError) && databaseError.Code == "23505" {
			return ManagedUser{}, ErrAccessUserConflict
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return ManagedUser{}, ErrAccessStateConflict
		}
		return ManagedUser{}, fmt.Errorf("insert managed user: %w", err)
	}
	if err := insertGlobalAccessAudit(
		ctx, transaction, input.ActorUserID, auditaction.UserCreate, auditaction.TargetUser,
		item.ID, "succeeded", input.RequestID, input.Now,
	); err != nil {
		return ManagedUser{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return ManagedUser{}, fmt.Errorf("commit managed user creation: %w", err)
	}
	return item, nil
}

func (store *AccessManagementStore) SetUserStatus(
	ctx context.Context,
	input SetManagedUserStatusParams,
) (ManagedUser, error) {
	transaction, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ManagedUser{}, fmt.Errorf("begin managed user status update: %w", err)
	}
	defer rollbackTransaction(transaction)
	if err := lockAuthorizationMutation(ctx, transaction); err != nil {
		return ManagedUser{}, err
	}
	var currentStatus string
	if err := transaction.QueryRow(
		ctx,
		"SELECT status FROM users WHERE id = $1 FOR UPDATE",
		input.UserID,
	).Scan(&currentStatus); errors.Is(err, pgx.ErrNoRows) {
		return ManagedUser{}, ErrAccessUserNotFound
	} else if err != nil {
		return ManagedUser{}, fmt.Errorf("lock managed user status: %w", err)
	}
	if currentStatus == "locked" && input.Status == "active" {
		return ManagedUser{}, ErrAccessStateConflict
	}
	if currentStatus == "active" && input.Status == "disabled" {
		if err := ensureNotLastGlobalAdmin(ctx, transaction, input.ActorUserID, input.UserID); err != nil {
			return ManagedUser{}, err
		}
	}
	if currentStatus != input.Status {
		if err := ensureTargetAuthorityWithinActor(
			ctx, transaction, input.ActorUserID, input.UserID,
		); err != nil {
			return ManagedUser{}, err
		}
	}
	item, err := scanManagedUser(transaction.QueryRow(ctx, `
UPDATE users
SET
    status = $2,
    failed_login_count = CASE WHEN $2 = 'active' THEN 0 ELSE failed_login_count END,
    locked_at = NULL,
    lock_expires_at = NULL,
    updated_at = GREATEST(updated_at, $3)
WHERE id = $1
RETURNING
    id::text, username_normalized, display_name, status,
    failed_login_count, locked_at, lock_expires_at,
    password_changed_at, created_at, updated_at
`, input.UserID, input.Status, input.Now))
	if err != nil {
		return ManagedUser{}, fmt.Errorf("update managed user status: %w", err)
	}
	if input.Status == "disabled" {
		if err := revokeUserSessions(ctx, transaction, input.UserID, input.Now); err != nil {
			return ManagedUser{}, err
		}
	}
	if err := insertGlobalAccessAudit(
		ctx, transaction, input.ActorUserID, auditaction.UserStatusUpdate, auditaction.TargetUser,
		input.UserID, "succeeded", input.RequestID, input.Now,
	); err != nil {
		return ManagedUser{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return ManagedUser{}, fmt.Errorf("commit managed user status update: %w", err)
	}
	return item, nil
}

func (store *AccessManagementStore) UnlockUser(
	ctx context.Context,
	input UnlockManagedUserParams,
) (ManagedUser, error) {
	transaction, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ManagedUser{}, fmt.Errorf("begin managed user unlock: %w", err)
	}
	defer rollbackTransaction(transaction)
	if err := lockAuthorizationMutation(ctx, transaction); err != nil {
		return ManagedUser{}, err
	}
	var status string
	if err := transaction.QueryRow(
		ctx,
		"SELECT status FROM users WHERE id = $1 FOR UPDATE",
		input.UserID,
	).Scan(&status); errors.Is(err, pgx.ErrNoRows) {
		return ManagedUser{}, ErrAccessUserNotFound
	} else if err != nil {
		return ManagedUser{}, fmt.Errorf("lock managed user for unlock: %w", err)
	}
	// Unlocking is a recovery action, and on an administrator's account it is
	// also the way to keep guessing: lockout is what ends a run of password
	// attempts, and clearing it from outside the group hands that run back. The
	// per-account rate limit still applies either way; this is the barrier it
	// sits behind, not a replacement for it.
	if err := ensureGlobalAdminTargetAllowed(
		ctx, transaction, input.ActorUserID, input.UserID,
	); err != nil {
		return ManagedUser{}, err
	}
	if err := ensureTargetAuthorityWithinActor(
		ctx, transaction, input.ActorUserID, input.UserID,
	); err != nil {
		return ManagedUser{}, err
	}
	if status != "locked" {
		return ManagedUser{}, ErrAccessStateConflict
	}
	item, err := scanManagedUser(transaction.QueryRow(ctx, `
UPDATE users
SET
    status = 'active',
    failed_login_count = 0,
    locked_at = NULL,
    lock_expires_at = NULL,
    updated_at = GREATEST(updated_at, $2)
WHERE id = $1
RETURNING
    id::text, username_normalized, display_name, status,
    failed_login_count, locked_at, lock_expires_at,
    password_changed_at, created_at, updated_at
`, input.UserID, input.Now))
	if err != nil {
		return ManagedUser{}, fmt.Errorf("unlock managed user: %w", err)
	}
	if err := insertGlobalAccessAudit(
		ctx, transaction, input.ActorUserID, auditaction.UserUnlock, auditaction.TargetUser,
		input.UserID, "succeeded", input.RequestID, input.Now,
	); err != nil {
		return ManagedUser{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return ManagedUser{}, fmt.Errorf("commit managed user unlock: %w", err)
	}
	return item, nil
}

func (store *AccessManagementStore) ResetUserPassword(
	ctx context.Context,
	input ResetManagedUserPasswordParams,
) (ManagedUser, error) {
	transaction, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ManagedUser{}, fmt.Errorf("begin managed password reset: %w", err)
	}
	defer rollbackTransaction(transaction)
	if err := lockAuthorizationMutation(ctx, transaction); err != nil {
		return ManagedUser{}, err
	}
	var status string
	if err := transaction.QueryRow(
		ctx,
		"SELECT status FROM users WHERE id = $1 FOR UPDATE",
		input.UserID,
	).Scan(&status); errors.Is(err, pgx.ErrNoRows) {
		return ManagedUser{}, ErrAccessUserNotFound
	} else if err != nil {
		return ManagedUser{}, fmt.Errorf("lock managed user for password reset: %w", err)
	}
	// Before the state check, not after: who may act on this account is settled
	// ahead of what state the account happens to be in.
	if err := ensureGlobalAdminTargetAllowed(
		ctx, transaction, input.ActorUserID, input.UserID,
	); err != nil {
		return ManagedUser{}, err
	}
	if err := ensureTargetAuthorityWithinActor(
		ctx, transaction, input.ActorUserID, input.UserID,
	); err != nil {
		return ManagedUser{}, err
	}
	if status == "disabled" {
		return ManagedUser{}, ErrAccessStateConflict
	}
	item, err := scanManagedUser(transaction.QueryRow(ctx, `
UPDATE users
SET
    password_hash = $2,
    password_changed_at = $3,
    status = 'active',
    failed_login_count = 0,
    locked_at = NULL,
    lock_expires_at = NULL,
    updated_at = GREATEST(updated_at, $3)
WHERE id = $1
RETURNING
    id::text, username_normalized, display_name, status,
    failed_login_count, locked_at, lock_expires_at,
    password_changed_at, created_at, updated_at
`, input.UserID, input.PasswordHash, input.Now))
	if err != nil {
		return ManagedUser{}, fmt.Errorf("reset managed user password: %w", err)
	}
	if err := revokeUserSessions(ctx, transaction, input.UserID, input.Now); err != nil {
		return ManagedUser{}, err
	}
	if err := insertGlobalAccessAudit(
		ctx, transaction, input.ActorUserID, auditaction.UserPasswordReset, auditaction.TargetUser,
		input.UserID, "succeeded", input.RequestID, input.Now,
	); err != nil {
		return ManagedUser{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return ManagedUser{}, fmt.Errorf("commit managed password reset: %w", err)
	}
	return item, nil
}

// roleBindingColumnsSQL and roleBindingSourceSQL keep every read of a binding
// carrying the subject it is about. A binding stores a user id, which is the
// right thing to store and the wrong thing to read on its own: resolving the
// name is a join the database does once per page, and any caller left to do it
// for itself has to page the whole user table and still gives up past the page
// limit.
const roleBindingColumnsSQL = `
    role_bindings.id::text, role_bindings.subject_id::text,
    role_bindings.role, role_bindings.scope_type,
    COALESCE(role_bindings.tenant_id::text, ''),
    COALESCE(role_bindings.project_id::text, ''),
    role_bindings.created_at,
    role_bindings.expires_at,
    COALESCE(subjects.username_normalized, ''),
    COALESCE(subjects.display_name, '')
`

// LEFT JOIN, not INNER: a binding whose subject row has gone must still be
// listed, so that it can be seen and removed.
const roleBindingSourceSQL = `
FROM role_bindings
LEFT JOIN users AS subjects ON subjects.id = role_bindings.subject_id
`

const roleBindingFilterSQL = roleBindingSourceSQL + `
WHERE ($1 = '' OR role_bindings.role = $1)
  AND ($2 = '' OR role_bindings.scope_type = $2)
  AND (
    $3 = ''
    OR position($3 IN role_bindings.id::text) > 0
    OR position($3 IN role_bindings.subject_id::text) > 0
    OR position($3 IN COALESCE(role_bindings.tenant_id::text, '')) > 0
    OR position($3 IN COALESCE(role_bindings.project_id::text, '')) > 0
    OR position($3 IN subjects.username_normalized) > 0
    OR position($3 IN lower(subjects.display_name)) > 0
  )
`

func (store *AccessManagementStore) ListRoleBindings(
	ctx context.Context,
	params ListManagedRoleBindingsParams,
) ([]ManagedRoleBinding, int, error) {
	return queryPage(
		ctx,
		store.pool,
		"SELECT count(*) "+roleBindingFilterSQL,
		"SELECT"+roleBindingColumnsSQL+roleBindingFilterSQL+`
ORDER BY role_bindings.created_at, role_bindings.id
LIMIT $4 OFFSET $5
`,
		[]any{params.Role, params.ScopeType, params.Search},
		params.Page,
		func(rows pgx.Rows) (ManagedRoleBinding, error) {
			return scanManagedRoleBinding(rows)
		},
		"managed role bindings",
	)
}

func (store *AccessManagementStore) GetRoleBinding(
	ctx context.Context,
	bindingID string,
) (ManagedRoleBinding, error) {
	item, err := scanManagedRoleBinding(store.pool.QueryRow(ctx,
		"SELECT"+roleBindingColumnsSQL+roleBindingSourceSQL+`
WHERE role_bindings.id = $1
`, bindingID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ManagedRoleBinding{}, ErrRoleBindingNotFound
	}
	if err != nil {
		return ManagedRoleBinding{}, fmt.Errorf("get managed role binding: %w", err)
	}
	return item, nil
}

func (store *AccessManagementStore) CreateRoleBinding(
	ctx context.Context,
	input CreateManagedRoleBindingParams,
) (ManagedRoleBinding, bool, error) {
	transaction, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ManagedRoleBinding{}, false, fmt.Errorf("begin role binding creation: %w", err)
	}
	defer rollbackTransaction(transaction)
	if err := lockAuthorizationMutation(ctx, transaction); err != nil {
		return ManagedRoleBinding{}, false, err
	}
	if err := ensureAuthorizationManager(ctx, transaction, input.ActorUserID); err != nil {
		return ManagedRoleBinding{}, false, err
	}
	item, replayed, err := createRoleBindingLocked(ctx, transaction, input, false)
	if err != nil {
		return ManagedRoleBinding{}, false, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return ManagedRoleBinding{}, false, fmt.Errorf("commit role binding creation: %w", err)
	}
	return item, replayed, nil
}

// createRoleBindingLocked makes the grant inside a transaction that already
// holds the authorization mutation lock. The direct path and the approval path
// share it so that both apply exactly the same ceiling, administrator and
// expiry rules; two copies of this would be one copy too many.
func createRoleBindingLocked(
	ctx context.Context,
	transaction pgx.Tx,
	input CreateManagedRoleBindingParams,
	approved bool,
) (ManagedRoleBinding, bool, error) {
	// Membership of the group that guards the account of last resort is granted
	// from inside it. Checked before the insert, in the same transaction, so a
	// concurrent removal of the actor's own binding cannot slip between them.
	if err := ensureGlobalAdminGrantAllowed(
		ctx, transaction, input.ActorUserID, input.Role, input.ScopeType,
	); err != nil {
		return ManagedRoleBinding{}, false, err
	}
	if err := ensureGlobalAdminGrantPermanent(
		ctx, transaction, input.SubjectID, input.Role, input.ScopeType, input.ExpiresAt,
	); err != nil {
		return ManagedRoleBinding{}, false, err
	}
	var rolePermissions []string
	if err := transaction.QueryRow(
		ctx,
		"SELECT permissions FROM roles WHERE name = $1 FOR SHARE",
		input.Role,
	).Scan(&rolePermissions); errors.Is(err, pgx.ErrNoRows) {
		return ManagedRoleBinding{}, false, ErrRoleNotFound
	} else if err != nil {
		return ManagedRoleBinding{}, false, fmt.Errorf("lock role for binding creation: %w", err)
	}
	actorPermissions, err := readActorGlobalPermissions(ctx, transaction, input.ActorUserID)
	if err != nil {
		return ManagedRoleBinding{}, false, err
	}
	if err := ensureActorMayGrant(rolePermissions, actorPermissions); err != nil {
		return ManagedRoleBinding{}, false, err
	}
	if !approved && requiresSecondApproval(input.Role, input.ScopeType, rolePermissions) {
		// Count accounts, not available approvers. The sole-administrator
		// exemption exists for a fresh install that has nobody else to ask, not
		// as a bypass that opens whenever the other administrator is locked,
		// disabled or holding an expired binding. Those states are recoverable
		// (unlock, re-enable, delete the stale binding), so the second person
		// still exists as an account and must approve.
		var administratorAccounts int
		if err := transaction.QueryRow(ctx,
			"SELECT count(DISTINCT users.id) "+
				"FROM users JOIN role_bindings ON role_bindings.subject_id = users.id "+
				"WHERE role_bindings.scope_type = 'global' "+
				"AND role_bindings.role = $1",
			globalAdminRoleName,
		).Scan(&administratorAccounts); err != nil {
			return ManagedRoleBinding{}, false, fmt.Errorf(
				"count administrator accounts for privileged grant: %w", err,
			)
		}
		if administratorAccounts > 1 {
			return ManagedRoleBinding{}, false, ErrApprovalRequired
		}
	}
	// Wrapped in a CTE because RETURNING can only see the inserted row, and the
	// created binding has to come back in the same shape as a listed one. The CTE
	// is named `created` rather than `role_bindings` so that it cannot be read as
	// shadowing the table its own INSERT targets.
	item, err := scanManagedRoleBinding(transaction.QueryRow(ctx, `
WITH created AS (
    INSERT INTO role_bindings (
        id, subject_id, role, scope_type, tenant_id, project_id,
        expires_at, created_at
    )
    SELECT
        $1, users.id, $3, $4, NULLIF($5, '')::uuid,
        NULLIF($6, '')::uuid, $7, $8
    FROM users
    WHERE users.id = $2
    ON CONFLICT DO NOTHING
    RETURNING
        id, subject_id, role, scope_type, tenant_id, project_id,
        expires_at, created_at
)
SELECT
    created.id::text, created.subject_id::text,
    created.role, created.scope_type,
    COALESCE(created.tenant_id::text, ''),
    COALESCE(created.project_id::text, ''),
    created.created_at,
    created.expires_at,
    COALESCE(subjects.username_normalized, ''),
    COALESCE(subjects.display_name, '')
FROM created
LEFT JOIN users AS subjects ON subjects.id = created.subject_id
`,
		input.ID,
		input.SubjectID,
		input.Role,
		input.ScopeType,
		input.TenantID,
		input.ProjectID,
		input.ExpiresAt,
		input.Now,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		var exists bool
		if queryErr := transaction.QueryRow(
			ctx,
			"SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)",
			input.SubjectID,
		).Scan(&exists); queryErr != nil {
			return ManagedRoleBinding{}, false, fmt.Errorf("check role binding subject: %w", queryErr)
		}
		if !exists {
			return ManagedRoleBinding{}, false, ErrAccessUserNotFound
		}
		// The unique indexes do not include `expires_at`, so an insert can
		// conflict with a binding that grants the same thing for a different
		// period — or with one that already expired. Returning that row as a
		// replay would tell the caller their grant is in force when it is not.
		// Only the complete semantics replay; anything else is a conflict.
		item, err = scanManagedRoleBinding(transaction.QueryRow(ctx,
			"SELECT"+roleBindingColumnsSQL+roleBindingSourceSQL+`
WHERE role_bindings.subject_id = $1
  AND role_bindings.role = $2
  AND role_bindings.scope_type = $3
  AND role_bindings.tenant_id IS NOT DISTINCT FROM NULLIF($4, '')::uuid
  AND role_bindings.project_id IS NOT DISTINCT FROM NULLIF($5, '')::uuid
  AND role_bindings.expires_at IS NOT DISTINCT FROM $6
`, input.SubjectID, input.Role, input.ScopeType, input.TenantID, input.ProjectID,
			input.ExpiresAt))
		if err != nil {
			return ManagedRoleBinding{}, false, ErrRoleBindingConflict
		}
		return item, true, nil
	}
	if err != nil {
		var databaseError *pgconn.PgError
		if errors.As(err, &databaseError) &&
			(databaseError.Code == "23503" || databaseError.Code == "23514") {
			return ManagedRoleBinding{}, false, ErrAccessStateConflict
		}
		return ManagedRoleBinding{}, false, fmt.Errorf("insert role binding: %w", err)
	}
	if err := insertRoleBindingAudit(
		ctx, transaction, input.ActorUserID, auditaction.RoleBindingCreate,
		item, "succeeded", input.RequestID, input.Now,
	); err != nil {
		return ManagedRoleBinding{}, false, err
	}
	return item, false, nil
}

// CountActiveGlobalAdmins reports how many active accounts hold the builtin
// administrator role at global scope. Access management uses it to decide
// whether a privileged grant has a second administrator available to approve
// it; with only one, requiring approval would lock the install out of growing
// its own administrator group.
func (store *AccessManagementStore) CountActiveGlobalAdmins(
	ctx context.Context,
) (int, error) {
	var count int
	if err := store.pool.QueryRow(ctx,
		"WITH administrators AS ("+globalAdministratorsSQL+") SELECT count(*) FROM administrators",
		globalAdminRoleName,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count active global administrators: %w", err)
	}
	return count, nil
}

func (store *AccessManagementStore) DeleteRoleBinding(
	ctx context.Context,
	input DeleteManagedRoleBindingParams,
) (ManagedRoleBinding, error) {
	transaction, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ManagedRoleBinding{}, fmt.Errorf("begin role binding deletion: %w", err)
	}
	defer rollbackTransaction(transaction)
	if err := lockAuthorizationMutation(ctx, transaction); err != nil {
		return ManagedRoleBinding{}, err
	}
	if err := ensureAuthorizationManager(ctx, transaction, input.ActorUserID); err != nil {
		return ManagedRoleBinding{}, err
	}
	// `FOR UPDATE OF role_bindings`, not a bare `FOR UPDATE`: only the binding
	// row is being changed, and the database refuses to lock the nullable side of
	// an outer join at all.
	item, err := scanManagedRoleBinding(transaction.QueryRow(ctx,
		"SELECT"+roleBindingColumnsSQL+roleBindingSourceSQL+`
WHERE role_bindings.id = $1
FOR UPDATE OF role_bindings
`, input.BindingID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ManagedRoleBinding{}, ErrRoleBindingNotFound
	}
	if err != nil {
		return ManagedRoleBinding{}, fmt.Errorf("lock role binding deletion: %w", err)
	}
	// The administrator rule runs first, and the order is the whole point.
	//
	// `administrators <= 1` can only hold when the actor and the subject are the
	// same person: both have to be in that set for the rule to be reached, and a
	// set of one has one member. So the last global administrator unbinding
	// themselves is the only way ErrLastGlobalAdmin is ever produced on this
	// path — checking self-deletion first does not merely reorder two refusals,
	// it retires that one entirely.
	//
	// It is also the worse answer for the person who hit it. "Have another
	// administrator do it" is what the self rule says, and there is no other
	// administrator; "one must remain" is the fact they need. Below two
	// administrators the self rule is the accurate one, and that is where it
	// applies.
	if item.Role == "admin" && item.ScopeType == "global" {
		if err := ensureNotLastGlobalAdmin(ctx, transaction, input.ActorUserID, item.SubjectID); err != nil {
			return ManagedRoleBinding{}, err
		}
	}
	if item.SubjectID == input.ActorUserID {
		return ManagedRoleBinding{}, ErrSelfUnbind
	}
	// Deleting a binding revokes everything its role grants, so it answers to the
	// same rule as editing that role: an actor may only take away authority they
	// hold themselves.
	//
	// Without it the rule on the role path is only half a rule. Removing
	// `tenant.create` from a role is refused; deleting the binding that grants
	// somebody a role carrying `tenant.create` is the same revocation, reaches
	// the same person, and was the shorter way round. Global `admin` was already
	// covered — by the administrator rules above — but a custom role carrying
	// every permission was not, and the platform explicitly allows one to exist.
	//
	// Ordered after the self rule so that unbinding yourself still reports the
	// specific refusal. The two never disagree: a binding granting you something
	// grants nothing you do not hold, so this check passes on that path anyway.
	if err := ensureActorMayRevokeRole(
		ctx, transaction, input.ActorUserID, item.Role,
	); err != nil {
		return ManagedRoleBinding{}, err
	}
	if _, err := transaction.Exec(
		ctx,
		"DELETE FROM role_bindings WHERE id = $1",
		input.BindingID,
	); err != nil {
		return ManagedRoleBinding{}, fmt.Errorf("delete role binding: %w", err)
	}
	if err := insertRoleBindingAudit(
		ctx, transaction, input.ActorUserID, auditaction.RoleBindingDelete,
		item, "succeeded", input.RequestID, input.Now,
	); err != nil {
		return ManagedRoleBinding{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return ManagedRoleBinding{}, fmt.Errorf("commit role binding deletion: %w", err)
	}
	return item, nil
}

const roleBindingApprovalColumnsSQL = `
    approval.id::text, approval.subject_id::text, approval.role,
    approval.scope_type,
    COALESCE(approval.tenant_id::text, ''),
    COALESCE(approval.project_id::text, ''),
    approval.role_permissions,
    approval.grant_expires_at, approval.request_expires_at, approval.status,
    approval.requested_by::text,
    COALESCE(requesters.display_name, ''),
    approval.reason,
    COALESCE(approval.decided_by::text, ''),
    COALESCE(deciders.display_name, ''),
    approval.decided_at,
    COALESCE(approval.role_binding_id::text, ''),
    approval.created_at
`

const roleBindingApprovalSourceSQL = `
FROM role_binding_approvals AS approval
LEFT JOIN users AS requesters ON requesters.id = approval.requested_by
LEFT JOIN users AS deciders ON deciders.id = approval.decided_by
`

func scanManagedRoleBindingApproval(row rowScannerAccess) (RoleBindingApproval, error) {
	var item RoleBindingApproval
	err := row.Scan(
		&item.ID,
		&item.SubjectID,
		&item.Role,
		&item.ScopeType,
		&item.TenantID,
		&item.ProjectID,
		&item.RolePermissions,
		&item.GrantExpiresAt,
		&item.RequestExpiresAt,
		&item.Status,
		&item.RequestedBy,
		&item.RequestedByName,
		&item.Reason,
		&item.DecidedBy,
		&item.DecidedByName,
		&item.DecidedAt,
		&item.RoleBindingID,
		&item.CreatedAt,
	)
	return item, err
}

func (store *AccessManagementStore) RequestRoleBindingApproval(
	ctx context.Context,
	input RequestRoleBindingApprovalParams,
) (RoleBindingApproval, bool, error) {
	if strings.TrimSpace(input.RequestID) == "" || input.Now.IsZero() {
		return RoleBindingApproval{}, false, ErrAccessStateConflict
	}
	transaction, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return RoleBindingApproval{}, false, fmt.Errorf("begin role binding approval request: %w", err)
	}
	defer rollbackTransaction(transaction)
	if err := lockAuthorizationMutation(ctx, transaction); err != nil {
		return RoleBindingApproval{}, false, err
	}

	// A replay is answered from the existing row before anything is validated
	// again. The request is what was proposed; the role or the requester may
	// have changed since, and that is a decision-time question, not a reason to
	// turn an idempotent retry into a different error. The row is only returned
	// when it describes the same request — a reused key with different content
	// is a conflict, never somebody else's approval.
	existing, err := scanManagedRoleBindingApproval(transaction.QueryRow(ctx,
		"SELECT"+roleBindingApprovalColumnsSQL+roleBindingApprovalSourceSQL+`
WHERE approval.request_id = $1
`, input.RequestID))
	switch {
	case err == nil:
		if !approvalRequestMatches(existing, input) {
			return RoleBindingApproval{}, false, ErrRoleBindingApprovalConflict
		}
		return existing, true, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return RoleBindingApproval{}, false, fmt.Errorf("read role binding approval replay: %w", err)
	}

	if err := ensureActiveApprovalUser(ctx, transaction, input.RequestedBy); err != nil {
		return RoleBindingApproval{}, false, err
	}
	var subjectExists bool
	if err := transaction.QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)",
		input.SubjectID,
	).Scan(&subjectExists); err != nil {
		return RoleBindingApproval{}, false, fmt.Errorf("check approval subject: %w", err)
	}
	if !subjectExists {
		return RoleBindingApproval{}, false, ErrAccessUserNotFound
	}
	var rolePermissions []string
	if err := transaction.QueryRow(
		ctx,
		"SELECT permissions FROM roles WHERE name = $1 FOR SHARE",
		input.Role,
	).Scan(&rolePermissions); errors.Is(err, pgx.ErrNoRows) {
		return RoleBindingApproval{}, false, ErrRoleNotFound
	} else if err != nil {
		return RoleBindingApproval{}, false, fmt.Errorf("lock approval role: %w", err)
	}
	actorPermissions, err := readActorGlobalPermissions(ctx, transaction, input.RequestedBy)
	if err != nil {
		return RoleBindingApproval{}, false, err
	}
	// The router admits this endpoint on `rbac.manage`, but a role edit can take
	// it away between that check and this transaction. The request is a
	// management action and has to come from somebody who still holds it.
	if !hasRBACManagePermission(actorPermissions) {
		return RoleBindingApproval{}, false, ErrApprovalManagerRequired
	}
	if err := ensureActorMayGrant(rolePermissions, actorPermissions); err != nil {
		return RoleBindingApproval{}, false, err
	}
	if err := ensureGlobalAdminGrantAllowed(
		ctx, transaction, input.RequestedBy, input.Role, input.ScopeType,
	); err != nil {
		return RoleBindingApproval{}, false, err
	}
	if err := ensureGlobalAdminGrantPermanent(
		ctx, transaction, input.SubjectID, input.Role, input.ScopeType,
		input.GrantExpiresAt,
	); err != nil {
		return RoleBindingApproval{}, false, err
	}
	if err := ensureApprovalScopeExists(
		ctx, transaction, input.ScopeType, input.TenantID, input.ProjectID,
	); err != nil {
		return RoleBindingApproval{}, false, err
	}

	var inserted bool
	// The request may not outlive the grant it proposes, or a request could be
	// approved after its own grant expired and the binding insert would fail a
	// CHECK instead of reporting an expired approval.
	if err := transaction.QueryRow(ctx, `
INSERT INTO role_binding_approvals (
    id, subject_id, role, scope_type, tenant_id, project_id,
    role_permissions, grant_expires_at, request_expires_at, requested_by,
    reason, request_id, created_at
)
VALUES (
    $1, $2, $3, $4, NULLIF($5, '')::uuid, NULLIF($6, '')::uuid,
    $7, $8,
    CASE WHEN $8::timestamptz IS NULL THEN $9
         ELSE LEAST($9, $8::timestamptz) END,
    $10, $11, $12, $13
)
ON CONFLICT (request_id) DO NOTHING
RETURNING true
`,
		input.ID,
		input.SubjectID,
		input.Role,
		input.ScopeType,
		input.TenantID,
		input.ProjectID,
		rolePermissions,
		input.GrantExpiresAt,
		input.RequestExpiresAt,
		input.RequestedBy,
		input.Reason,
		input.RequestID,
		input.Now,
	).Scan(&inserted); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		var databaseError *pgconn.PgError
		if errors.As(err, &databaseError) &&
			(databaseError.Code == "23503" || databaseError.Code == "23514" ||
				databaseError.Code == "22P02") {
			return RoleBindingApproval{}, false, ErrAccessStateConflict
		}
		return RoleBindingApproval{}, false, fmt.Errorf("insert role binding approval request: %w", err)
	}

	item, err := scanManagedRoleBindingApproval(transaction.QueryRow(ctx,
		"SELECT"+roleBindingApprovalColumnsSQL+roleBindingApprovalSourceSQL+`
WHERE approval.request_id = $1
`, input.RequestID))
	if errors.Is(err, pgx.ErrNoRows) {
		return RoleBindingApproval{}, false, ErrRoleBindingApprovalNotFound
	}
	if err != nil {
		return RoleBindingApproval{}, false, fmt.Errorf("read role binding approval request: %w", err)
	}
	if !inserted {
		if !approvalRequestMatches(item, input) {
			return RoleBindingApproval{}, false, ErrRoleBindingApprovalConflict
		}
		return item, true, nil
	}
	if err := insertRoleBindingApprovalAudit(
		ctx, transaction, input.RequestedBy, auditaction.RoleBindingApprovalRequest,
		item, input.RequestID, input.Now,
	); err != nil {
		return RoleBindingApproval{}, false, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return RoleBindingApproval{}, false, fmt.Errorf("commit role binding approval request: %w", err)
	}
	return item, false, nil
}

// approvalRequestMatches states what makes an idempotent replay the same
// request. Request expiry is deliberately absent: it is derived from the clock
// at request time, so a retry a minute later would otherwise conflict with
// itself. Grant expiry, by contrast, is part of what will be written.
func approvalRequestMatches(
	stored RoleBindingApproval,
	input RequestRoleBindingApprovalParams,
) bool {
	return stored.RequestedBy == input.RequestedBy &&
		stored.SubjectID == input.SubjectID &&
		stored.Role == input.Role &&
		stored.ScopeType == input.ScopeType &&
		stored.TenantID == input.TenantID &&
		stored.ProjectID == input.ProjectID &&
		equalOptionalTime(stored.GrantExpiresAt, input.GrantExpiresAt) &&
		stored.Reason == input.Reason
}

func equalOptionalTime(left *time.Time, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

func ensureActiveApprovalUser(
	ctx context.Context,
	transaction pgx.Tx,
	userID string,
) error {
	var status string
	err := transaction.QueryRow(ctx,
		"SELECT status FROM users WHERE id = $1 FOR SHARE",
		userID,
	).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAccessUserNotFound
	}
	if err != nil {
		return fmt.Errorf("check approval user status: %w", err)
	}
	if status != "active" {
		return ErrAccessStateConflict
	}
	return nil
}

func ensureApprovalScopeExists(
	ctx context.Context,
	transaction pgx.Tx,
	scopeType string,
	tenantID string,
	projectID string,
) error {
	var exists bool
	switch scopeType {
	case "global":
		return nil
	case "tenant":
		if tenantID == "" {
			return ErrAccessStateConflict
		}
		if err := transaction.QueryRow(ctx,
			"SELECT EXISTS (SELECT 1 FROM tenants WHERE id = $1::uuid)",
			tenantID,
		).Scan(&exists); err != nil {
			return ErrAccessStateConflict
		}
	case "project":
		if tenantID == "" || projectID == "" {
			return ErrAccessStateConflict
		}
		if err := transaction.QueryRow(ctx, `
SELECT EXISTS (
    SELECT 1 FROM projects WHERE tenant_id = $1::uuid AND id = $2::uuid
)
`, tenantID, projectID).Scan(&exists); err != nil {
			return ErrAccessStateConflict
		}
	default:
		return ErrAccessStateConflict
	}
	if !exists {
		return ErrAccessStateConflict
	}
	return nil
}

// roleBindingApprovalFilterSQL classifies pending rows that are past their
// deadline as expired at read time. Reads do not mutate the row, so every read
// — count, page and detail — must apply the same clock, or the list total and
// the filters describe different sets.
const roleBindingApprovalFilterSQL = `
WHERE (
    $1 = ''
    OR ($1 = 'pending'
        AND approval.status = 'pending'
        AND approval.request_expires_at > $2
        AND (approval.grant_expires_at IS NULL OR approval.grant_expires_at > $2))
    OR ($1 = 'expired'
        AND (approval.status = 'expired'
            OR (approval.status = 'pending'
                AND (approval.request_expires_at <= $2
                    OR (approval.grant_expires_at IS NOT NULL
                        AND approval.grant_expires_at <= $2)))))
    OR ($1 IN ('approved', 'rejected') AND approval.status = $1)
)
`

func (store *AccessManagementStore) ListRoleBindingApprovals(
	ctx context.Context,
	params ListRoleBindingApprovalsParams,
) ([]RoleBindingApproval, int, error) {
	if params.Now.IsZero() {
		return nil, 0, ErrAccessStateConflict
	}
	return queryPage(
		ctx,
		store.pool,
		"SELECT count(*) FROM role_binding_approvals AS approval"+
			roleBindingApprovalFilterSQL,
		"SELECT"+roleBindingApprovalColumnsSQL+roleBindingApprovalSourceSQL+
			roleBindingApprovalFilterSQL+`
ORDER BY approval.created_at DESC, approval.id DESC
LIMIT $3 OFFSET $4
`,
		[]any{params.Status, params.Now},
		params.Page,
		func(rows pgx.Rows) (RoleBindingApproval, error) {
			return scanManagedRoleBindingApproval(rows)
		},
		"role binding approvals",
	)
}

func (store *AccessManagementStore) GetRoleBindingApproval(
	ctx context.Context,
	approvalID string,
) (RoleBindingApproval, error) {
	item, err := scanManagedRoleBindingApproval(store.pool.QueryRow(ctx,
		"SELECT"+roleBindingApprovalColumnsSQL+roleBindingApprovalSourceSQL+`
WHERE approval.id = $1
`, approvalID))
	if errors.Is(err, pgx.ErrNoRows) {
		return RoleBindingApproval{}, ErrRoleBindingApprovalNotFound
	}
	if err != nil {
		return RoleBindingApproval{}, fmt.Errorf("get role binding approval: %w", err)
	}
	return item, nil
}

func (store *AccessManagementStore) ApproveRoleBindingApproval(
	ctx context.Context,
	input ApproveRoleBindingApprovalParams,
) (ManagedRoleBinding, RoleBindingApproval, error) {
	transaction, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ManagedRoleBinding{}, RoleBindingApproval{}, fmt.Errorf("begin role binding approval: %w", err)
	}
	defer rollbackTransaction(transaction)
	if err := lockAuthorizationMutation(ctx, transaction); err != nil {
		return ManagedRoleBinding{}, RoleBindingApproval{}, err
	}
	approval, err := scanManagedRoleBindingApproval(transaction.QueryRow(ctx,
		"SELECT"+roleBindingApprovalColumnsSQL+roleBindingApprovalSourceSQL+`
WHERE approval.id = $1
FOR UPDATE OF approval
`, input.ApprovalID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ManagedRoleBinding{}, RoleBindingApproval{}, ErrRoleBindingApprovalNotFound
	}
	if err != nil {
		return ManagedRoleBinding{}, RoleBindingApproval{}, fmt.Errorf(
			"lock role binding approval: %w", err,
		)
	}
	if approval.Status != "pending" {
		return ManagedRoleBinding{}, approval, ErrRoleBindingApprovalConflict
	}
	if err := ensureActiveApprovalUser(ctx, transaction, input.ApprovedBy); err != nil {
		return ManagedRoleBinding{}, approval, err
	}
	// Expiry is answered first: by the time the request is past its clock there
	// is no decision to make, so "you cannot decide your own request" would name
	// the wrong fact.
	if roleBindingApprovalExpired(approval, input.Now) {
		return ManagedRoleBinding{}, approval, store.expireRoleBindingApproval(
			ctx, transaction, approval,
		)
	}
	// Neither the requester nor the subject may decide the grant. The first is
	// the obvious conflict of interest; the second turns a review into
	// self-service for the account that benefits.
	if approval.RequestedBy == input.ApprovedBy ||
		approval.SubjectID == input.ApprovedBy {
		return ManagedRoleBinding{}, approval, ErrRoleBindingApprovalSelfDecision
	}
	approverPermissions, err := readActorGlobalPermissions(
		ctx, transaction, input.ApprovedBy,
	)
	if err != nil {
		return ManagedRoleBinding{}, approval, err
	}
	// Same reason as the request path: the route's `rbac.manage` check can be
	// overtaken by a concurrent role edit, and this writes the grant.
	if !hasRBACManagePermission(approverPermissions) {
		return ManagedRoleBinding{}, approval, ErrApprovalManagerRequired
	}
	// The approval is a decision about its requester's current authority, not
	// about the authority they had when they asked. A disabled requester, or one
	// whose role no longer carries what the request needs, cannot still be the
	// source of the grant.
	if err := ensureActiveApprovalUser(ctx, transaction, approval.RequestedBy); err != nil {
		return ManagedRoleBinding{}, approval,
			ErrRoleBindingApprovalRequesterInvalid
	}
	currentPermissions, err := currentApprovalRolePermissions(
		ctx, transaction, approval.Role,
	)
	if err != nil || !samePermissionSet(currentPermissions, approval.RolePermissions) {
		return ManagedRoleBinding{}, approval, ErrRoleBindingApprovalRoleChanged
	}
	requesterPermissions, err := readActorGlobalPermissions(
		ctx, transaction, approval.RequestedBy,
	)
	if err != nil {
		return ManagedRoleBinding{}, approval, err
	}
	// Holding the permissions being granted is not enough: the request itself
	// was a management action, so losing `rbac.manage` after asking invalidates
	// it even when the role's own permissions are still held. Without this, a
	// `user.manage`-only request survived the revocation of the permission that
	// authorized making it.
	if !hasRBACManagePermission(requesterPermissions) {
		return ManagedRoleBinding{}, approval,
			ErrRoleBindingApprovalRequesterInvalid
	}
	if err := ensureActorMayGrant(currentPermissions, requesterPermissions); err != nil {
		return ManagedRoleBinding{}, approval,
			ErrRoleBindingApprovalRequesterInvalid
	}
	if err := ensureGlobalAdminGrantAllowed(
		ctx, transaction, approval.RequestedBy, approval.Role, approval.ScopeType,
	); err != nil {
		return ManagedRoleBinding{}, approval,
			ErrRoleBindingApprovalRequesterInvalid
	}
	if err := ensureApprovalScopeExists(
		ctx, transaction, approval.ScopeType, approval.TenantID, approval.ProjectID,
	); err != nil {
		return ManagedRoleBinding{}, approval, err
	}

	binding, _, err := createRoleBindingLocked(ctx, transaction, CreateManagedRoleBindingParams{
		ID:          input.BindingID,
		SubjectID:   approval.SubjectID,
		Role:        approval.Role,
		ScopeType:   approval.ScopeType,
		TenantID:    approval.TenantID,
		ProjectID:   approval.ProjectID,
		ExpiresAt:   approval.GrantExpiresAt,
		ActorUserID: input.ApprovedBy,
		RequestID:   input.RequestID,
		Now:         input.Now,
	}, true)
	if err != nil {
		return ManagedRoleBinding{}, approval, err
	}
	if err := transaction.QueryRow(ctx, `
UPDATE role_binding_approvals
SET status = 'approved', decided_by = $2, decided_at = $3, role_binding_id = $4
WHERE id = $1
RETURNING status
`, approval.ID, input.ApprovedBy, input.Now, binding.ID).Scan(&approval.Status); err != nil {
		return ManagedRoleBinding{}, approval, fmt.Errorf(
			"record role binding approval decision: %w", err,
		)
	}
	approval.DecidedBy = input.ApprovedBy
	approval.DecidedAt = &input.Now
	approval.RoleBindingID = binding.ID
	if err := insertRoleBindingApprovalAudit(
		ctx, transaction, input.ApprovedBy, auditaction.RoleBindingApprovalApprove,
		approval, input.RequestID, input.Now,
	); err != nil {
		return ManagedRoleBinding{}, approval, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return ManagedRoleBinding{}, approval, fmt.Errorf(
			"commit role binding approval: %w", err,
		)
	}
	return binding, approval, nil
}

func (store *AccessManagementStore) RejectRoleBindingApproval(
	ctx context.Context,
	input RejectRoleBindingApprovalParams,
) (RoleBindingApproval, error) {
	transaction, err := store.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return RoleBindingApproval{}, fmt.Errorf("begin role binding rejection: %w", err)
	}
	defer rollbackTransaction(transaction)
	if err := lockAuthorizationMutation(ctx, transaction); err != nil {
		return RoleBindingApproval{}, err
	}
	approval, err := scanManagedRoleBindingApproval(transaction.QueryRow(ctx,
		"SELECT"+roleBindingApprovalColumnsSQL+roleBindingApprovalSourceSQL+`
WHERE approval.id = $1
FOR UPDATE OF approval
`, input.ApprovalID))
	if errors.Is(err, pgx.ErrNoRows) {
		return RoleBindingApproval{}, ErrRoleBindingApprovalNotFound
	}
	if err != nil {
		return RoleBindingApproval{}, fmt.Errorf("lock role binding rejection: %w", err)
	}
	if approval.Status != "pending" {
		return approval, ErrRoleBindingApprovalConflict
	}
	if err := ensureActiveApprovalUser(ctx, transaction, input.RejectedBy); err != nil {
		return approval, err
	}
	if roleBindingApprovalExpired(approval, input.Now) {
		return approval, store.expireRoleBindingApproval(
			ctx, transaction, approval,
		)
	}
	if approval.RequestedBy == input.RejectedBy ||
		approval.SubjectID == input.RejectedBy {
		return approval, ErrRoleBindingApprovalSelfDecision
	}
	rejecterPermissions, err := readActorGlobalPermissions(
		ctx, transaction, input.RejectedBy,
	)
	if err != nil {
		return approval, err
	}
	if !hasRBACManagePermission(rejecterPermissions) {
		return approval, ErrApprovalManagerRequired
	}
	if err := transaction.QueryRow(ctx, `
UPDATE role_binding_approvals
SET status = 'rejected', decided_by = $2, decided_at = $3
WHERE id = $1
RETURNING status
`, approval.ID, input.RejectedBy, input.Now).Scan(&approval.Status); err != nil {
		return approval, fmt.Errorf("record role binding rejection: %w", err)
	}
	approval.DecidedBy = input.RejectedBy
	approval.DecidedAt = &input.Now
	if err := insertRoleBindingApprovalAudit(
		ctx, transaction, input.RejectedBy, auditaction.RoleBindingApprovalReject,
		approval, input.RequestID, input.Now,
	); err != nil {
		return approval, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return approval, fmt.Errorf("commit role binding rejection: %w", err)
	}
	return approval, nil
}

// A request becomes expired at whichever comes first: its own decision
// deadline or the expiry of the grant it proposes. The second is not implied by
// the first — a two-hour grant proposed with the usual 24-hour request lifetime
// would otherwise stay approvable for a day and fail on a CHECK when the
// binding was written.
func roleBindingApprovalExpired(approval RoleBindingApproval, now time.Time) bool {
	return !now.Before(approval.RequestExpiresAt) ||
		(approval.GrantExpiresAt != nil && !now.Before(*approval.GrantExpiresAt))
}

func (store *AccessManagementStore) expireRoleBindingApproval(
	ctx context.Context,
	transaction pgx.Tx,
	approval RoleBindingApproval,
) error {
	if _, err := transaction.Exec(ctx, `
UPDATE role_binding_approvals
SET status = 'expired'
WHERE id = $1
`, approval.ID); err != nil {
		return fmt.Errorf("expire role binding approval: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit expired role binding approval: %w", err)
	}
	return ErrRoleBindingApprovalExpired
}

func currentApprovalRolePermissions(
	ctx context.Context,
	transaction pgx.Tx,
	role string,
) ([]string, error) {
	var permissions []string
	if err := transaction.QueryRow(
		ctx,
		"SELECT permissions FROM roles WHERE name = $1 FOR SHARE",
		role,
	).Scan(&permissions); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRoleNotFound
		}
		return nil, fmt.Errorf("read approval role permissions: %w", err)
	}
	return permissions, nil
}

func samePermissionSet(left []string, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	leftCopy := slices.Clone(left)
	rightCopy := slices.Clone(right)
	slices.Sort(leftCopy)
	slices.Sort(rightCopy)
	return slices.Equal(leftCopy, rightCopy)
}

func insertRoleBindingApprovalAudit(
	ctx context.Context,
	transaction pgx.Tx,
	actorUserID string,
	action string,
	approval RoleBindingApproval,
	requestID string,
	now time.Time,
) error {
	if _, err := transaction.Exec(ctx, `
INSERT INTO audit_events (
    id, actor_type, actor_user_id, scope_type, tenant_id, project_id,
    action, target_type, target_id, result, request_id, created_at
)
VALUES (
    gen_random_uuid(), 'user', $1, $2, NULLIF($3, '')::uuid,
    NULLIF($4, '')::uuid, $5, $6, $7, 'succeeded', $8, $9
)
`,
		actorUserID,
		approval.ScopeType,
		approval.TenantID,
		approval.ProjectID,
		action,
		auditaction.TargetRoleBindingApproval,
		approval.ID,
		requestID,
		now,
	); err != nil {
		return fmt.Errorf("record role binding approval audit: %w", err)
	}
	return nil
}

type rowScannerAccess interface {
	Scan(...any) error
}

func scanManagedUser(row rowScannerAccess) (ManagedUser, error) {
	var item ManagedUser
	err := row.Scan(
		&item.ID,
		&item.Username,
		&item.DisplayName,
		&item.Status,
		&item.FailedLoginCount,
		&item.LockedAt,
		&item.LockExpiresAt,
		&item.PasswordChangedAt,
		&item.CreatedAt,
		&item.UpdatedAt,
	)
	return item, err
}

func scanManagedRoleBinding(row rowScannerAccess) (ManagedRoleBinding, error) {
	var item ManagedRoleBinding
	err := row.Scan(
		&item.ID,
		&item.SubjectID,
		&item.Role,
		&item.ScopeType,
		&item.TenantID,
		&item.ProjectID,
		&item.CreatedAt,
		&item.ExpiresAt,
		&item.SubjectUsername,
		&item.SubjectDisplayName,
	)
	return item, err
}

// Who counts as a global administrator.
//
// The builtin `admin` role, bound at global scope, on an active account. Not
// "holds an equivalent set of permissions": a custom role is written by whoever
// holds `rbac.manage`, so treating one as equivalent would make the account of
// last resort removable by an account somebody else defined — and a custom role
// carrying all 28 permissions is exactly what an attacker who reached
// `rbac.manage` would build.
//
// The role name is a literal because the store sits below the authorization
// package and cannot import it. `TestGlobalAdminRoleMatchesAuthorization` in the
// rbac package fails if the two ever disagree.
//
// Nothing is lost by keying on the role rather than on permissions: `admin` is
// builtin, uneditable, and reconciled from code at every startup, so an install
// that has one has every permission the Server defines in reach.
const globalAdminRoleName = "admin"

// GlobalAdminRoleName reports the role this invariant protects, so the
// authorization package can assert it still exists.
func GlobalAdminRoleName() string {
	return globalAdminRoleName
}

// requiresSecondApproval reports the grants that hand out platform-wide
// authority over people or permissions. The permission names are literals for
// the same reason the role name above is: this package sits below `rbac` and
// cannot import it. A local test keeps them aligned with the vocabulary.
func requiresSecondApproval(role string, scopeType string, permissions []string) bool {
	if scopeType != "global" {
		return false
	}
	if role == globalAdminRoleName {
		return true
	}
	return slices.Contains(permissions, "rbac.manage") ||
		slices.Contains(permissions, "user.manage")
}

// globalAdministratorsSQL selects the active accounts holding the builtin role
// at global scope with a binding that is live right now.
const globalAdministratorsSQL = `
SELECT DISTINCT users.id
FROM users
JOIN role_bindings ON role_bindings.subject_id = users.id
WHERE users.status = 'active'
  AND role_bindings.scope_type = 'global'
  AND role_bindings.role = $1
  AND (role_bindings.expires_at IS NULL OR role_bindings.expires_at > now())
`

// permanentGlobalAdministratorsSQL is the subset that survives every expiry:
// active accounts with a global administrator binding that has no `expires_at`.
// The platform must always keep at least one of these; an install whose only
// administrator is temporary has a date after which the setup endpoint is
// intentionally still closed and nobody can administer it.
const permanentGlobalAdministratorsSQL = `
SELECT DISTINCT users.id
FROM users
JOIN role_bindings ON role_bindings.subject_id = users.id
WHERE users.status = 'active'
  AND role_bindings.scope_type = 'global'
  AND role_bindings.role = $1
  AND role_bindings.expires_at IS NULL
`

// Refuses removing a global administrator, unless another one is asking and
// another one remains.
//
// Two rules, and both are needed:
//
//   - one global administrator must always exist, or the install has no way back
//     in short of the database;
//   - only a global administrator may act on one — remove them, take over their
//     account, or admit a new member — so holding a custom role, even one
//     carrying every permission there is, is not enough.
//
// The second rule is the one that matters against a compromised account. Without
// it, reaching any account with `user.manage` and `rbac.manage` was enough to
// delete the real administrator and be the only one left; the count said two, so
// the removal looked safe. It was safe for the platform and not for its owner.
//
// The advisory lock serialises this against a concurrent check, so two
// transactions each removing a different administrator cannot both observe two
// and both proceed.
func ensureNotLastGlobalAdmin(
	ctx context.Context,
	transaction pgx.Tx,
	actorUserID string,
	userID string,
) error {
	facts, err := readGlobalAdministrators(ctx, transaction, actorUserID, userID)
	if err != nil {
		return err
	}
	if !facts.targetIsAdmin {
		return nil
	}
	if !facts.actorIsAdmin {
		return ErrGlobalAdminRequired
	}
	// Only an administrator who is currently counted can be the last one. A
	// locked or disabled administrator is already not holding the install up, so
	// removing them takes nothing away from the count and the second rule has
	// nothing to refuse.
	//
	// Two counts, because "one administrator left" is not enough: if the one
	// left is temporary, the install still loses its administrator on the
	// binding's expiry date. The permanent count refuses that state instead of
	// leaving it to be discovered when the setup endpoint refuses to reopen.
	if facts.targetIsActiveAdmin && facts.administrators <= 1 {
		return ErrLastGlobalAdmin
	}
	if facts.targetIsActivePermanentAdmin && facts.permanentAdministrators <= 1 {
		return ErrLastGlobalAdmin
	}
	return nil
}

// Refuses acting on a global administrator's account from outside the group.
//
// The membership half of the rule above, without the count. Changing an account
// is not removing it, so "one must always remain" has nothing to say here — but
// "only a global administrator may act on one" has everything to say, and this
// is where it is enforced: password reset, unlock, and the display name.
//
// A password reset is the reason the guard exists. It hands the account to
// whoever asked for it, and every guard on *becoming* a global administrator
// watches role bindings: `admin` may only be granted by an administrator, an
// administrator may only be unbound by another one, and no role may carry more
// than its author holds. None of them is looking at the password. `user.manage`
// alone was therefore the whole ladder — reset the administrator's password,
// sign in as them, and arrive with every permission there is, holding no binding
// that any of those checks would ever see. Sessions are revoked by the reset
// itself, so the real administrator is signed out at the same moment;
// discovering the takeover means noticing an audit row among the ordinary
// helpdesk traffic that looks exactly like a password reset, because that is
// what it is.
//
// Renaming is here for a different reason: not because it is dangerous, but
// because the rule is about the account and not about a list of dangerous
// fields. Exempting the operations that look harmless means the next operation
// added to this file has to re-derive where the line goes, and the person adding
// it will be looking at their own operation rather than at the group.
func ensureGlobalAdminTargetAllowed(
	ctx context.Context,
	transaction pgx.Tx,
	actorUserID string,
	userID string,
) error {
	facts, err := readGlobalAdministrators(ctx, transaction, actorUserID, userID)
	if err != nil {
		return err
	}
	if !facts.targetIsAdmin || facts.actorIsAdmin {
		return nil
	}
	return ErrGlobalAdminRequired
}

// What both guards need to know, read once under the invariant lock.
//
// Two questions, not one, and the difference is `users.status`.
//
// "How many are left" is about who can still sign in, so it counts active
// accounts only — a locked or disabled administrator is not holding the install
// up. "Is this an administrator's account" is not: the binding is what makes the
// account worth seizing, and it survives the account being locked. Asking the
// active-only question on the target side left a hole shaped exactly like the
// lockout: five wrong passwords take an administrator off `active`, and every
// guard keyed on that set then agreed the account was an ordinary one.
type globalAdministratorFacts struct {
	// Holds the builtin role at global scope, whatever state the account is in.
	targetIsAdmin bool
	// ... and is active, so counts towards the administrators below.
	targetIsActiveAdmin bool
	// ... and the binding has no expiry, so it also counts towards the
	// permanent administrators below.
	targetIsActivePermanentAdmin bool
	actorIsAdmin                 bool
	administrators               int
	permanentAdministrators      int
}

func readGlobalAdministrators(
	ctx context.Context,
	transaction pgx.Tx,
	actorUserID string,
	userID string,
) (globalAdministratorFacts, error) {
	if err := lockGlobalAdministratorInvariant(ctx, transaction); err != nil {
		return globalAdministratorFacts{}, err
	}
	var facts globalAdministratorFacts
	if err := transaction.QueryRow(ctx, `
WITH administrators AS (`+globalAdministratorsSQL+`),
permanent_administrators AS (`+permanentGlobalAdministratorsSQL+`)
SELECT
    EXISTS (
        SELECT 1 FROM role_bindings
        WHERE role_bindings.subject_id = $2
          AND role_bindings.scope_type = 'global'
          AND role_bindings.role = $1
          AND (role_bindings.expires_at IS NULL OR role_bindings.expires_at > now())
    ),
    EXISTS (SELECT 1 FROM administrators WHERE id = $2),
    EXISTS (SELECT 1 FROM permanent_administrators WHERE id = $2),
    EXISTS (SELECT 1 FROM administrators WHERE id = $3),
    (SELECT count(*) FROM administrators),
    (SELECT count(*) FROM permanent_administrators)
`,
		globalAdminRoleName,
		userID,
		actorUserID,
	).Scan(
		&facts.targetIsAdmin,
		&facts.targetIsActiveAdmin,
		&facts.targetIsActivePermanentAdmin,
		&facts.actorIsAdmin,
		&facts.administrators,
		&facts.permanentAdministrators,
	); err != nil {
		return globalAdministratorFacts{}, fmt.Errorf(
			"check global administrator invariant: %w", err,
		)
	}
	return facts, nil
}

// Refuses granting the builtin role to anyone but by a global administrator.
//
// Without this the rule above is theatre: a custom role carrying all 27
// permissions satisfies the escalation ceiling for `admin`, so its holder could
// bind `admin` to themselves, become a global administrator by their own hand,
// and then remove the original. Membership of the group that guards the account
// of last resort has to be granted from inside it.
func ensureGlobalAdminGrantAllowed(
	ctx context.Context,
	transaction pgx.Tx,
	actorUserID string,
	role string,
	scopeType string,
) error {
	if role != globalAdminRoleName || scopeType != "global" {
		return nil
	}
	if err := lockGlobalAdministratorInvariant(ctx, transaction); err != nil {
		return err
	}
	var actorIsAdmin bool
	if err := transaction.QueryRow(ctx,
		"WITH administrators AS ("+globalAdministratorsSQL+`)
SELECT EXISTS (SELECT 1 FROM administrators WHERE id = $2)
`,
		globalAdminRoleName,
		actorUserID,
	).Scan(&actorIsAdmin); err != nil {
		return fmt.Errorf("check global administrator grant: %w", err)
	}
	if !actorIsAdmin {
		return ErrGlobalAdminRequired
	}
	return nil
}

// Refuses granting the builtin role with a deadline when that would be the only
// administrator the install can count on.
//
// The removal guards keep a permanent administrator from disappearing, but the
// create path can also walk into the same state from an install that already
// has none: granting another temporary administrator looks like recovery and is
// not. A permanent grant to an active subject repairs the install, so that case
// — and the ordinary "add a temporary second administrator while the permanent
// one stays" — is allowed.
func ensureGlobalAdminGrantPermanent(
	ctx context.Context,
	transaction pgx.Tx,
	subjectID string,
	role string,
	scopeType string,
	expiresAt *time.Time,
) error {
	if role != globalAdminRoleName || scopeType != "global" {
		return nil
	}
	newIsActivePermanent := false
	if expiresAt == nil {
		if err := transaction.QueryRow(ctx, `
SELECT EXISTS (
    SELECT 1 FROM users WHERE id = $1 AND status = 'active'
)
`, subjectID).Scan(&newIsActivePermanent); err != nil {
			return fmt.Errorf("check permanent administrator grant: %w", err)
		}
	}
	if newIsActivePermanent {
		return nil
	}
	var permanentAdministrators int
	if err := transaction.QueryRow(ctx,
		"WITH administrators AS ("+permanentGlobalAdministratorsSQL+`) SELECT count(*) FROM administrators`,
		globalAdminRoleName,
	).Scan(&permanentAdministrators); err != nil {
		return fmt.Errorf("count permanent administrators for grant: %w", err)
	}
	if permanentAdministrators == 0 {
		return ErrGlobalAdminPermanentRequired
	}
	return nil
}

func lockGlobalAdministratorInvariant(
	ctx context.Context,
	transaction pgx.Tx,
) error {
	if _, err := transaction.Exec(
		ctx,
		"SELECT pg_advisory_xact_lock($1)",
		int64(0x5a4b4541444d494e),
	); err != nil {
		return fmt.Errorf("lock global administrator invariant: %w", err)
	}
	return nil
}

// Serializes authorization changes whose permission-ceiling decision must stay
// true until commit. These operations are administrative and rare; one lock is
// deliberately preferred over a collection of row-lock orders that can miss a
// role update affecting many subjects or deadlock while trying to cover them.
func lockAuthorizationMutation(
	ctx context.Context,
	transaction pgx.Tx,
) error {
	if _, err := transaction.Exec(
		ctx,
		"SELECT pg_advisory_xact_lock($1)",
		int64(0x5a4b45415554484f),
	); err != nil {
		return fmt.Errorf("lock authorization mutation: %w", err)
	}
	return nil
}

// Refuses using account administration as a shortcut around the role ceiling.
// The actor must hold globally every permission carried by any role binding on
// the target account. Account state is intentionally ignored: disabling or
// locking an account must not turn a privileged identity into an unprotected
// ordinary target, and re-enabling one restores the same authority.
func ensureTargetAuthorityWithinActor(
	ctx context.Context,
	transaction pgx.Tx,
	actorUserID string,
	targetUserID string,
) error {
	if actorUserID == targetUserID {
		return nil
	}
	held, err := readActorGlobalPermissions(ctx, transaction, actorUserID)
	if err != nil {
		return err
	}
	var target []string
	if err := transaction.QueryRow(ctx, `
SELECT coalesce(array_agg(DISTINCT permission), ARRAY[]::text[])
FROM role_bindings
JOIN roles ON roles.name = role_bindings.role
CROSS JOIN LATERAL unnest(roles.permissions) AS permission
WHERE role_bindings.subject_id = $1
  AND (role_bindings.expires_at IS NULL OR role_bindings.expires_at > now())
`, targetUserID).Scan(&target); err != nil {
		return fmt.Errorf("read target user permissions: %w", err)
	}
	for _, permission := range target {
		if !slices.Contains(held, permission) {
			return ErrTargetAuthorityExceeded
		}
	}
	return nil
}

func revokeUserSessions(
	ctx context.Context,
	transaction pgx.Tx,
	userID string,
	now time.Time,
) error {
	if _, err := transaction.Exec(ctx, `
UPDATE user_sessions
SET revoked_at = COALESCE(revoked_at, $2)
WHERE user_id = $1
`, userID, now); err != nil {
		return fmt.Errorf("revoke managed user sessions: %w", err)
	}
	return nil
}

func insertGlobalAccessAudit(
	ctx context.Context,
	transaction pgx.Tx,
	actorUserID string,
	action string,
	targetType string,
	targetID string,
	result string,
	requestID string,
	now time.Time,
) error {
	if _, err := transaction.Exec(ctx, `
INSERT INTO audit_events (
    id, actor_type, actor_user_id, scope_type, action, target_type,
    target_id, result, request_id, created_at
)
VALUES (
    gen_random_uuid(), 'user', $1, 'global', $2, $3,
    $4, $5, $6, $7
)
`, actorUserID, action, targetType, targetID, result, requestID, now); err != nil {
		return fmt.Errorf("record access management audit: %w", err)
	}
	return nil
}

func insertRoleBindingAudit(
	ctx context.Context,
	transaction pgx.Tx,
	actorUserID string,
	action string,
	binding ManagedRoleBinding,
	result string,
	requestID string,
	now time.Time,
) error {
	scopeType := binding.ScopeType
	if !strings.Contains(" global tenant project ", " "+scopeType+" ") {
		return errors.New("role binding audit scope is invalid")
	}
	if _, err := transaction.Exec(ctx, `
INSERT INTO audit_events (
    id, actor_type, actor_user_id, scope_type, tenant_id, project_id,
    action, target_type, target_id, result, request_id, created_at
)
VALUES (
    gen_random_uuid(), 'user', $1, $2, NULLIF($3, '')::uuid,
    NULLIF($4, '')::uuid, $5, $6, $7, $8, $9, $10
)
`,
		actorUserID,
		binding.ScopeType,
		binding.TenantID,
		binding.ProjectID,
		action,
		auditaction.TargetRoleBinding,
		binding.ID,
		result,
		requestID,
		now,
	); err != nil {
		return fmt.Errorf("record role binding audit: %w", err)
	}
	return nil
}
