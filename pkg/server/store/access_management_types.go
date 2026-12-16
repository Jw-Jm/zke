package store

import (
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"yce/pkg/shared/pagination"
)

var (
	ErrAccessUserNotFound  = errors.New("managed user not found")
	ErrAccessUserConflict  = errors.New("managed user conflict")
	ErrAccessStateConflict = errors.New("managed access state conflict")
	ErrRoleBindingNotFound = errors.New("role binding not found")
	ErrRoleBindingConflict = errors.New("role binding conflict")
	ErrLastGlobalAdmin     = errors.New("last active global administrator")
	// Reported when the actor is not a global administrator and the operation is
	// one only a global administrator may perform. Distinct from
	// ErrLastGlobalAdmin: the platform would survive the change, and the refusal
	// is about who is asking rather than about how many would be left.
	ErrGlobalAdminRequired = errors.New("only a global administrator may do this")
	// Reported instead of letting the actor delete a binding that grants the
	// actor's own access. Not a permission question — the actor holds
	// `rbac.manage` or the request would not have reached here — but the one
	// deletion whose result is that the caller can no longer undo it.
	ErrSelfUnbind = errors.New("cannot delete the authenticated user's own role binding")
	// The same refusal one level up. Editing your own role is the other way to
	// lose access you cannot get back: the escalation ceiling only lets a role
	// carry permissions its author holds globally, so a permission edited out of
	// its last global source can never be written back by the person who removed
	// it. Reported instead of committing that, so the two irreversible self-edits
	// — the binding and the role — are refused by the same reasoning rather than
	// only one of them.
	ErrSelfLockout = errors.New("role update would remove permissions the actor cannot restore")
	// A role edit may only move permissions the actor holds globally. Adding one
	// they do not hold is the escalation the ceiling has always refused; removing
	// one they do not hold is the same overreach pointed the other way, and was
	// not refused at all — an account with `rbac.manage` and little else could
	// strip every custom role on the platform of authority it could never obtain.
	ErrRoleGrantForbidden  = errors.New("role adds permissions the actor does not hold")
	ErrRoleRevokeForbidden = errors.New("role removes permissions the actor does not hold")
	// A role already bound at global scope hands its permission set to people
	// without touching a binding. Adding management authority to it, or widening
	// one that already carries it, is the approved-binding workflow's decision
	// and cannot be taken by editing the role out from under its holders.
	ErrRoleBoundPrivilege = errors.New(
		"role bound at global scope cannot gain management authority through an edit",
	)
	// User administration must not become a shorter route around the role
	// permission ceiling. Resetting, disabling, unlocking, re-enabling or
	// deleting an account whose authority exceeds the actor's is refused before
	// any account or binding state is changed.
	ErrTargetAuthorityExceeded = errors.New("target user holds permissions the actor does not hold")
	ErrRoleNotFound            = errors.New("role not found")
	ErrRoleConflict            = errors.New("role name already exists")
	ErrRoleBuiltin             = errors.New("builtin role cannot be changed")
	// Reported instead of removing a role somebody still holds. The database
	// refuses it too — `role_bindings.role` is a foreign key — and this is that
	// refusal named, so the API can say which of the two conflicts happened.
	ErrRoleInUse = errors.New("role is still bound to a subject")

	ErrRoleBindingApprovalNotFound = errors.New("role binding approval not found")
	ErrRoleBindingApprovalConflict = errors.New("role binding approval already decided")
	// A requester may not decide their own request. Keeping this distinct from
	// "already decided" matters because the operator can hand the request to a
	// colleague, whereas a decided one has to be requested again.
	ErrRoleBindingApprovalSelfDecision = errors.New("cannot decide your own approval request")
	ErrRoleBindingApprovalExpired      = errors.New("role binding approval has expired")
	// The role's permissions changed after the request was made. The request
	// carries the set it was raised against; approving a different set would be
	// a decision on something the approver never saw.
	ErrRoleBindingApprovalRoleChanged = errors.New("role permissions changed after the request")
	// The requester is no longer active or no longer holds what the request
	// proposes. A request is a statement about its requester's authority at the
	// time it is decided, not a coupon that survives their revocation.
	ErrRoleBindingApprovalRequesterInvalid = errors.New("approval requester is no longer authorized")
	// Approval requests and decisions are `rbac.manage` operations. The router
	// checks that before the handler runs, but the check must be repeated inside
	// the write transaction: a role edit can revoke the permission between the
	// two, and a request or decision must not proceed on authority that no
	// longer exists.
	ErrApprovalManagerRequired = errors.New("approval actions require global rbac.manage")
	// Role and binding writes are themselves `rbac.manage` operations. The route
	// checks that before the handler, but a write can queue on the authorization
	// lock while a role edit or expiry removes the permission. Holding the
	// ordinary permissions being handed out is not the same authority.
	ErrManagerRequired = errors.New("access management requires active global rbac.manage")
	// A grant of the builtin administrator role may carry an expiry, but there
	// must still be at least one active administrator whose binding never
	// expires. Otherwise the install has a date after which nobody can sign in
	// as an administrator, and the setup endpoint deliberately stays closed.
	ErrGlobalAdminPermanentRequired = errors.New("an active permanent global administrator is required")
	// A privileged global grant has a second administrator available. The
	// direct path refuses and points at the approval workflow; a sole
	// administrator is exempt because approval would require a person who does
	// not exist.
	ErrApprovalRequired = errors.New("second administrator approval is required")
)

type AccessManagementStore struct {
	pool *pgxpool.Pool
}

// ListManagedUsersParams filters and pages the managed user list. Search must
// already be lowercased by the caller so the comparison stays index-friendly
// and matches the Console's case-insensitive behaviour.
type ListManagedUsersParams struct {
	Status string
	Search string
	// Resolves the status filter against the effective lock state rather than
	// the lazily-expired stored one.
	Now  time.Time
	Page pagination.Request
}

// ListManagedRoleBindingsParams filters and pages the role binding list.
type ListManagedRoleBindingsParams struct {
	Role      string
	ScopeType string
	Search    string
	Page      pagination.Request
}

type ManagedUser struct {
	ID                string
	Username          string
	DisplayName       string
	Status            string
	FailedLoginCount  int
	LockedAt          *time.Time
	LockExpiresAt     *time.Time
	PasswordChangedAt time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

type CreateManagedUserParams struct {
	ID           string
	Username     string
	DisplayName  string
	PasswordHash string
	ActorUserID  string
	RequestID    string
	Now          time.Time
}

type SetManagedUserStatusParams struct {
	UserID      string
	Status      string
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type UpdateManagedUserParams struct {
	UserID      string
	DisplayName string
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type DeleteManagedUserParams struct {
	UserID      string
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type UnlockManagedUserParams struct {
	UserID      string
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type ResetManagedUserPasswordParams struct {
	UserID       string
	PasswordHash string
	ActorUserID  string
	RequestID    string
	Now          time.Time
}

// ListManagedRolesParams filters and pages the role list.
type ListManagedRolesParams struct {
	// "" for every role, "true"/"false" to select only builtin or only custom
	// ones. A string rather than a *bool so the HTTP query parameter maps onto
	// it without a second nil-vs-false distinction to keep straight.
	Builtin string
	Search  string
	Page    pagination.Request
}

type ManagedRole struct {
	ID          string
	Name        string
	DisplayName string
	Description string
	Builtin     bool
	Permissions []string
	// How many bindings name this role. Resolved by the same query that reads
	// the role, because it is the number that decides whether deleting it is
	// possible and the Console should not have to ask separately.
	BindingCount int
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

type CreateManagedRoleParams struct {
	ID          string
	Name        string
	DisplayName string
	Description string
	Permissions []string
	ActorUserID string
	RequestID   string
	Now         time.Time
}

// UpdateManagedRoleParams replaces a role's editable fields. Permissions are a
// complete replacement rather than a delta: an update carrying a subset would
// be indistinguishable from one meaning to remove the rest.
type UpdateManagedRoleParams struct {
	RoleID      string
	DisplayName string
	Description string
	Permissions []string
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type DeleteManagedRoleParams struct {
	RoleID      string
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type ManagedRoleBinding struct {
	ID        string
	SubjectID string
	Role      string
	ScopeType string
	TenantID  string
	ProjectID string
	CreatedAt time.Time
	// Nil means no expiry.
	ExpiresAt *time.Time
	// Resolved from the subject row by the same query that reads the binding.
	// Empty when the subject no longer exists, which a LEFT JOIN allows so that
	// an orphaned binding is still listed and can still be removed.
	SubjectUsername    string
	SubjectDisplayName string
}

type CreateManagedRoleBindingParams struct {
	ID        string
	SubjectID string
	Role      string
	ScopeType string
	TenantID  string
	ProjectID string
	// Nil means the grant does not expire. The authorization query always
	// evaluates the stored value against the database clock, so a grant that
	// expires stops authorizing without any cache to invalidate.
	ExpiresAt   *time.Time
	ActorUserID string
	RequestID   string
	Now         time.Time
}

// RoleBindingApproval is one pending or decided request to grant access that
// needs a second administrator's approval.
type RoleBindingApproval struct {
	ID               string
	SubjectID        string
	Role             string
	ScopeType        string
	TenantID         string
	ProjectID        string
	GrantExpiresAt   *time.Time
	RequestExpiresAt time.Time
	// The role's permission set at request time. Decisions compare it with the
	// role as it is now and refuse instead of granting a set nobody reviewed.
	RolePermissions []string
	Status          string
	RequestedBy     string
	RequestedByName string
	Reason          string
	DecidedBy       string
	DecidedByName   string
	DecidedAt       *time.Time
	RoleBindingID   string
	CreatedAt       time.Time
}

type RequestRoleBindingApprovalParams struct {
	ID               string
	SubjectID        string
	Role             string
	ScopeType        string
	TenantID         string
	ProjectID        string
	GrantExpiresAt   *time.Time
	RequestExpiresAt time.Time
	RequestedBy      string
	Reason           string
	RequestID        string
	Now              time.Time
}

type ListRoleBindingApprovalsParams struct {
	Status string
	// The clock the pending/expired split is evaluated against. The same value
	// must answer the count, the page and one request's detail, or a row can be
	// missing from the list and present in its own detail.
	Now  time.Time
	Page pagination.Request
}

type ApproveRoleBindingApprovalParams struct {
	ApprovalID string
	BindingID  string
	ApprovedBy string
	RequestID  string
	Now        time.Time
}

type RejectRoleBindingApprovalParams struct {
	ApprovalID string
	RejectedBy string
	RequestID  string
	Now        time.Time
}

type DeleteManagedRoleBindingParams struct {
	BindingID   string
	ActorUserID string
	RequestID   string
	Now         time.Time
}

func NewAccessManagementStore(pool *pgxpool.Pool) *AccessManagementStore {
	return &AccessManagementStore{pool: pool}
}
