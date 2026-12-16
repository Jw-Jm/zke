package accessmanagement

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"yce/pkg/server/auth"
	"yce/pkg/server/rbac"
	"yce/pkg/server/store"
	"yce/pkg/shared/identifier"
	"yce/pkg/shared/pagination"
	"yce/pkg/shared/validation"
)

const (
	maxDisplayNameBytes   = 253
	maxApprovalReasonSize = 1024
	// A grant may be long-lived but not effectively permanent: an expiry is a
	// control, and one five years out is the same as none. Five years leaves
	// room for long secondments without creating a binding nobody will revisit.
	maxGrantLifetime = 5 * 365 * 24 * time.Hour
	// A pending request is a proposed grant. It should be decided in the same
	// working session or not at all, so it lapses rather than waiting for the
	// approver to notice weeks later.
	approvalRequestLifetime = 24 * time.Hour
)

var (
	ErrInvalidInput = errors.New("invalid access management input")
	ErrNotFound     = errors.New("access management target not found")
	ErrConflict     = errors.New("access management conflict")
	ErrLastAdmin    = errors.New("last global administrator")
	// Acting on a global administrator — their membership or their account — is
	// reserved to the people who already hold that role. Separate from
	// ErrLastAdmin: the platform would survive the change, and what is refused is
	// who asked for it.
	ErrGlobalAdminRequired = errors.New("only a global administrator may do this")
	ErrSelfDisable         = errors.New("cannot disable the authenticated user")
	// Deleting yourself and disabling yourself are both refused, but they are
	// not the same refusal: sharing one sentinel meant a rejected deletion was
	// reported to the operator as a rejected disable, describing an operation
	// they had not asked for.
	ErrSelfDelete = errors.New("cannot delete the authenticated user")
	// The third member of that family, and the one whose target is not named in
	// the request: a binding is deleted by its own id, so the actor does not
	// have to realise the subject is themselves. Deleting it takes away the
	// access that authorized the deletion, which is the one mistake in this
	// resource that the operator cannot then correct.
	ErrSelfUnbind = errors.New("cannot delete the authenticated user's own role binding")
	// The same family, reached by editing rather than by unbinding. The
	// escalation ceiling is what makes it permanent: a role may only carry what
	// its author holds globally, so a permission removed from its last global
	// source cannot be put back by the person who removed it — not into that
	// role, not into a new one, and not by binding themselves another.
	ErrSelfLockout = errors.New(
		"role update would remove permissions the actor could not restore",
	)
	// ErrRoleUnreachableAtScope reports a binding whose scope cannot exercise
	// anything its role carries. Not a permission refusal — the actor may hold
	// every one of them — but a grant that would have done nothing at all.
	ErrRoleUnreachableAtScope = errors.New(
		"role only carries permissions the binding scope cannot exercise",
	)
	ErrTargetAuthorityExceeded = errors.New(
		"target user holds permissions the actor does not hold",
	)
	ErrApprovalRequired     = errors.New("second administrator approval is required")
	ErrApprovalNotFound     = errors.New("role binding approval not found")
	ErrApprovalConflict     = errors.New("role binding approval already decided")
	ErrApprovalSelfDecision = errors.New("cannot decide your own approval request")
	ErrApprovalExpired      = errors.New("role binding approval has expired")
	// The approval will not be granted because what it describes no longer
	// holds: the role's permissions changed, or the requester is no longer
	// active/authorized. Both need a fresh request rather than an override.
	ErrApprovalRoleChanged      = errors.New("role permissions changed after the request")
	ErrApprovalRequesterInvalid = errors.New("approval requester is no longer authorized")
	// A role bound at global scope is a live grant; widening it would hand
	// authority to its holders without the approved-binding workflow. The
	// operator's next move is a new role and a normal approval request.
	ErrRoleBoundPrivilege = errors.New(
		"a globally bound role cannot gain management authority through an edit",
	)
	ErrApprovalManagerRequired = errors.New(
		"approval actions require the global rbac.manage permission",
	)
	// A role or binding write is itself a `rbac.manage` action. Losing the
	// permission while the request waits on the authorization lock is refused
	// even when the actor still holds the ordinary permissions being written.
	ErrManagerRequired = errors.New(
		"access management requires an active global rbac.manage permission",
	)
	// The last durable administrator cannot be replaced by a temporary one.
	ErrPermanentAdminRequired = errors.New("an active permanent global administrator is required")
)

type Config struct {
	MaxConcurrentPasswordHashes int
}

type Service struct {
	store          Store
	passwordHashes chan struct{}
	// Used for an early, user-facing ceiling refusal. the database store
	// repeats the decision in the write transaction; this preflight is not the
	// security boundary because permissions may change before the write starts.
	permissions PermissionAuthority
}

type User struct {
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

// ListUsersInput selects one page of managed users.
type ListUsersInput struct {
	Status string
	Search string
	// Reads carry a clock for the same reason writes do: the lock state they
	// report is relative to a moment, and the caller owns which one.
	Now  time.Time
	Page pagination.Request
}

// UserPage is one page of managed users plus where it sits in the full set.
type UserPage struct {
	Users []User
	Page  pagination.Result
}

// ListRoleBindingsInput selects one page of role bindings.
type ListRoleBindingsInput struct {
	Role      string
	ScopeType string
	Search    string
	Page      pagination.Request
}

// RoleBindingPage is one page of role bindings plus its position.
type RoleBindingPage struct {
	RoleBindings []RoleBinding
	Page         pagination.Result
}

type CreateUserInput struct {
	Username    string
	DisplayName string
	Password    []byte
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type SetUserStatusInput struct {
	UserID      string
	Status      string
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type UpdateUserInput struct {
	UserID      string
	DisplayName string
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type DeleteUserInput struct {
	UserID      string
	Confirm     bool
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type ConfirmUserActionInput struct {
	UserID      string
	Confirm     bool
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type ResetPasswordInput struct {
	UserID      string
	Password    []byte
	Confirm     bool
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type RoleBinding struct {
	ID        string
	SubjectID string
	Role      string
	ScopeType string
	TenantID  string
	ProjectID string
	CreatedAt time.Time
	// Nil means the grant does not expire. Authorization compares the stored
	// value against the database clock on every request, so this is a live
	// control rather than a label on the row.
	ExpiresAt *time.Time
	// The subject's own names, resolved alongside the binding. Empty when the
	// subject row is gone; the binding is still reported so it can be removed.
	SubjectUsername    string
	SubjectDisplayName string
}

type CreateRoleBindingInput struct {
	SubjectID   string
	Role        string
	ScopeType   string
	TenantID    string
	ProjectID   string
	ExpiresAt   *time.Time
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type CreateRoleBindingResult struct {
	RoleBinding
	Replayed bool
}

type DeleteRoleBindingInput struct {
	BindingID   string
	Confirm     bool
	ActorUserID string
	RequestID   string
	Now         time.Time
}

// RoleBindingApproval is a proposed privileged grant awaiting a second
// administrator. It carries the exact grant that will be written if approved:
// subject, role, scope and expiry, not a description of one.
type RoleBindingApproval struct {
	ID               string
	SubjectID        string
	Role             string
	ScopeType        string
	TenantID         string
	ProjectID        string
	GrantExpiresAt   *time.Time
	RequestExpiresAt time.Time
	Status           string
	RequestedBy      string
	RequestedByName  string
	Reason           string
	DecidedBy        string
	DecidedByName    string
	DecidedAt        *time.Time
	RoleBindingID    string
	CreatedAt        time.Time
}

type ListRoleBindingApprovalsInput struct {
	Status string
	Now    time.Time
	Page   pagination.Request
}

type RoleBindingApprovalPage struct {
	Approvals []RoleBindingApproval
	Page      pagination.Result
}

type RequestRoleBindingApprovalInput struct {
	SubjectID   string
	Role        string
	ScopeType   string
	TenantID    string
	ProjectID   string
	ExpiresAt   *time.Time
	Reason      string
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type DecideRoleBindingApprovalInput struct {
	ApprovalID  string
	Confirm     bool
	ActorUserID string
	RequestID   string
	Now         time.Time
}

type ApproveRoleBindingApprovalResult struct {
	RoleBinding RoleBinding
	Approval    RoleBindingApproval
}

func NewService(
	accessStore Store,
	config Config,
) *Service {
	maxHashes := max(1, config.MaxConcurrentPasswordHashes)
	return &Service{
		store:          accessStore,
		passwordHashes: make(chan struct{}, maxHashes),
	}
}

// ListUsers returns one page of managed users. Filtering, searching and
// paging all happen in the database so that the reported total describes the
// whole filtered set rather than whatever fit in memory.
func (service *Service) ListUsers(
	ctx context.Context,
	input ListUsersInput,
) (UserPage, error) {
	if input.Page.Validate() != nil ||
		!allowedValue(input.Status, "active", "locked", "disabled") {
		return UserPage{}, ErrInvalidInput
	}
	stored, total, err := service.store.ListUsers(ctx, store.ListManagedUsersParams{
		Status: input.Status,
		Search: normalizeSearch(input.Search),
		Now:    input.Now,
		Page:   input.Page,
	})
	if err != nil {
		return UserPage{}, err
	}
	result := make([]User, 0, len(stored))
	for _, item := range stored {
		result = append(result, userFromStore(item, input.Now))
	}
	return UserPage{
		Users: result,
		Page:  pagination.NewResult(input.Page, total, len(result)),
	}, nil
}

func (service *Service) GetUser(
	ctx context.Context,
	userID string,
	now time.Time,
) (User, error) {
	if !validation.IsUUID(userID) {
		return User{}, ErrInvalidInput
	}
	item, err := service.store.GetUser(ctx, userID)
	if errors.Is(err, store.ErrAccessUserNotFound) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	return userFromStore(item, now), nil
}

func (service *Service) CreateUser(
	ctx context.Context,
	input CreateUserInput,
) (User, error) {
	username, err := auth.NormalizeUsername(input.Username)
	if err != nil ||
		!validDisplayName(input.DisplayName) ||
		!validActorRequest(input.ActorUserID, input.RequestID, input.Now) {
		return User{}, ErrInvalidInput
	}
	passwordHash, err := service.hashPassword(ctx, input.Password)
	if err != nil {
		if errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			return User{}, err
		}
		return User{}, ErrInvalidInput
	}
	id, err := identifier.NewUUID()
	if err != nil {
		return User{}, err
	}
	item, err := service.store.CreateUser(ctx, store.CreateManagedUserParams{
		ID:           id,
		Username:     username,
		DisplayName:  input.DisplayName,
		PasswordHash: passwordHash,
		ActorUserID:  input.ActorUserID,
		RequestID:    input.RequestID,
		Now:          input.Now,
	})
	switch {
	case errors.Is(err, store.ErrAccessUserConflict):
		return User{}, ErrConflict
	case errors.Is(err, store.ErrAccessStateConflict):
		return User{}, ErrConflict
	case err != nil:
		return User{}, err
	default:
		return userFromStore(item, input.Now), nil
	}
}

func (service *Service) UpdateUser(
	ctx context.Context,
	input UpdateUserInput,
) (User, error) {
	if !validation.IsUUID(input.UserID) ||
		!validDisplayName(input.DisplayName) ||
		!validActorRequest(input.ActorUserID, input.RequestID, input.Now) {
		return User{}, ErrInvalidInput
	}
	item, err := service.store.UpdateUser(ctx, store.UpdateManagedUserParams{
		UserID: input.UserID, DisplayName: input.DisplayName,
		ActorUserID: input.ActorUserID, RequestID: input.RequestID, Now: input.Now,
	})
	return mapUserMutation(item, input.Now, err)
}

func (service *Service) DeleteUser(
	ctx context.Context,
	input DeleteUserInput,
) (User, error) {
	if !input.Confirm || !validation.IsUUID(input.UserID) ||
		!validActorRequest(input.ActorUserID, input.RequestID, input.Now) {
		return User{}, ErrInvalidInput
	}
	if input.UserID == input.ActorUserID {
		return User{}, ErrSelfDelete
	}
	item, err := service.store.DeleteUser(ctx, store.DeleteManagedUserParams{
		UserID: input.UserID, ActorUserID: input.ActorUserID,
		RequestID: input.RequestID, Now: input.Now,
	})
	return mapUserMutation(item, input.Now, err)
}

func (service *Service) SetUserStatus(
	ctx context.Context,
	input SetUserStatusInput,
) (User, error) {
	if !validation.IsUUID(input.UserID) ||
		(input.Status != "active" && input.Status != "disabled") ||
		!validActorRequest(input.ActorUserID, input.RequestID, input.Now) {
		return User{}, ErrInvalidInput
	}
	if input.UserID == input.ActorUserID && input.Status == "disabled" {
		return User{}, ErrSelfDisable
	}
	item, err := service.store.SetUserStatus(ctx, store.SetManagedUserStatusParams{
		UserID:      input.UserID,
		Status:      input.Status,
		ActorUserID: input.ActorUserID,
		RequestID:   input.RequestID,
		Now:         input.Now,
	})
	return mapUserMutation(item, input.Now, err)
}

func (service *Service) UnlockUser(
	ctx context.Context,
	input ConfirmUserActionInput,
) (User, error) {
	if !input.Confirm ||
		!validation.IsUUID(input.UserID) ||
		!validActorRequest(input.ActorUserID, input.RequestID, input.Now) {
		return User{}, ErrInvalidInput
	}
	item, err := service.store.UnlockUser(ctx, store.UnlockManagedUserParams{
		UserID:      input.UserID,
		ActorUserID: input.ActorUserID,
		RequestID:   input.RequestID,
		Now:         input.Now,
	})
	return mapUserMutation(item, input.Now, err)
}

func (service *Service) ResetUserPassword(
	ctx context.Context,
	input ResetPasswordInput,
) (User, error) {
	if !input.Confirm ||
		!validation.IsUUID(input.UserID) ||
		!validActorRequest(input.ActorUserID, input.RequestID, input.Now) {
		return User{}, ErrInvalidInput
	}
	passwordHash, err := service.hashPassword(ctx, input.Password)
	if err != nil {
		if errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			return User{}, err
		}
		return User{}, ErrInvalidInput
	}
	item, err := service.store.ResetUserPassword(
		ctx,
		store.ResetManagedUserPasswordParams{
			UserID:       input.UserID,
			PasswordHash: passwordHash,
			ActorUserID:  input.ActorUserID,
			RequestID:    input.RequestID,
			Now:          input.Now,
		},
	)
	return mapUserMutation(item, input.Now, err)
}

// ListRoleBindings returns one page of role bindings.
func (service *Service) ListRoleBindings(
	ctx context.Context,
	input ListRoleBindingsInput,
) (RoleBindingPage, error) {
	// The role filter is no longer checked against a list of names: roles are
	// data, so an unknown one is a filter that matches nothing rather than a
	// malformed request. Its shape is still checked, because a value that could
	// never be a role name is a client bug worth reporting.
	if input.Page.Validate() != nil ||
		(input.Role != "" && !validRoleName(input.Role)) ||
		!allowedValue(input.ScopeType, "global", "tenant", "project") {
		return RoleBindingPage{}, ErrInvalidInput
	}
	stored, total, err := service.store.ListRoleBindings(
		ctx,
		store.ListManagedRoleBindingsParams{
			Role:      input.Role,
			ScopeType: input.ScopeType,
			Search:    normalizeSearch(input.Search),
			Page:      input.Page,
		},
	)
	if err != nil {
		return RoleBindingPage{}, err
	}
	result := make([]RoleBinding, 0, len(stored))
	for _, item := range stored {
		result = append(result, roleBindingFromStore(item))
	}
	return RoleBindingPage{
		RoleBindings: result,
		Page:         pagination.NewResult(input.Page, total, len(result)),
	}, nil
}

func (service *Service) GetRoleBinding(
	ctx context.Context,
	bindingID string,
) (RoleBinding, error) {
	if !validation.IsUUID(bindingID) {
		return RoleBinding{}, ErrInvalidInput
	}
	item, err := service.store.GetRoleBinding(ctx, bindingID)
	if errors.Is(err, store.ErrRoleBindingNotFound) {
		return RoleBinding{}, ErrNotFound
	}
	if err != nil {
		return RoleBinding{}, err
	}
	return roleBindingFromStore(item), nil
}

func (service *Service) CreateRoleBinding(
	ctx context.Context,
	input CreateRoleBindingInput,
) (CreateRoleBindingResult, error) {
	if !validRoleScope(
		input.Role, input.ScopeType, input.TenantID, input.ProjectID,
	) || !validation.IsUUID(input.SubjectID) ||
		!validGrantExpiry(input.ExpiresAt, input.Now) ||
		!validActorRequest(input.ActorUserID, input.RequestID, input.Now) {
		return CreateRoleBindingResult{}, ErrInvalidInput
	}
	// Binding is subject to the same ceiling as authoring.
	//
	// Checking only the create-a-role path would leave the shorter way round
	// wide open: `admin` already exists and already carries everything, so
	// anyone holding `rbac.manage` could bind it to themselves and be done. The
	// question is not who wrote the permission set but who is about to hand it
	// out, and the answer has to be the same either way.
	role, err := service.store.FindRoleByName(ctx, input.Role)
	if errors.Is(err, store.ErrRoleNotFound) {
		return CreateRoleBindingResult{}, ErrNotFound
	}
	if err != nil {
		return CreateRoleBindingResult{}, err
	}
	if err := service.ensureWithinActorCeiling(
		ctx, input.ActorUserID, role.Permissions,
	); err != nil {
		return CreateRoleBindingResult{}, err
	}
	if err := ensureScopeCanCarry(input.ScopeType, role.Permissions); err != nil {
		return CreateRoleBindingResult{}, err
	}
	id, err := identifier.NewUUID()
	if err != nil {
		return CreateRoleBindingResult{}, err
	}
	item, replayed, err := service.store.CreateRoleBinding(
		ctx,
		store.CreateManagedRoleBindingParams{
			ID:          id,
			SubjectID:   input.SubjectID,
			Role:        input.Role,
			ScopeType:   input.ScopeType,
			TenantID:    input.TenantID,
			ProjectID:   input.ProjectID,
			ExpiresAt:   input.ExpiresAt,
			ActorUserID: input.ActorUserID,
			RequestID:   input.RequestID,
			Now:         input.Now,
		},
	)
	switch {
	case errors.Is(err, store.ErrAccessUserNotFound):
		return CreateRoleBindingResult{}, ErrNotFound
	case errors.Is(err, store.ErrRoleNotFound):
		return CreateRoleBindingResult{}, ErrNotFound
	case errors.Is(err, store.ErrGlobalAdminRequired):
		return CreateRoleBindingResult{}, ErrGlobalAdminRequired
	case errors.Is(err, store.ErrGlobalAdminPermanentRequired):
		return CreateRoleBindingResult{}, ErrPermanentAdminRequired
	case errors.Is(err, store.ErrApprovalRequired):
		return CreateRoleBindingResult{}, ErrApprovalRequired
	case errors.Is(err, store.ErrManagerRequired):
		return CreateRoleBindingResult{}, ErrManagerRequired
	case errors.Is(err, store.ErrRoleGrantForbidden):
		return CreateRoleBindingResult{}, detailedOrSentinel(err, ErrPermissionEscalation)
	case errors.Is(err, store.ErrRoleBindingConflict),
		errors.Is(err, store.ErrAccessStateConflict):
		return CreateRoleBindingResult{}, ErrConflict
	case err != nil:
		return CreateRoleBindingResult{}, err
	default:
		return CreateRoleBindingResult{
			RoleBinding: roleBindingFromStore(item),
			Replayed:    replayed,
		}, nil
	}
}

func (service *Service) DeleteRoleBinding(
	ctx context.Context,
	input DeleteRoleBindingInput,
) (RoleBinding, error) {
	if !input.Confirm ||
		!validation.IsUUID(input.BindingID) ||
		!validActorRequest(input.ActorUserID, input.RequestID, input.Now) {
		return RoleBinding{}, ErrInvalidInput
	}
	item, err := service.store.DeleteRoleBinding(
		ctx,
		store.DeleteManagedRoleBindingParams{
			BindingID:   input.BindingID,
			ActorUserID: input.ActorUserID,
			RequestID:   input.RequestID,
			Now:         input.Now,
		},
	)
	switch {
	case errors.Is(err, store.ErrRoleBindingNotFound):
		return RoleBinding{}, ErrNotFound
	case errors.Is(err, store.ErrSelfUnbind):
		return RoleBinding{}, ErrSelfUnbind
	case errors.Is(err, store.ErrLastGlobalAdmin):
		return RoleBinding{}, ErrLastAdmin
	case errors.Is(err, store.ErrGlobalAdminRequired):
		return RoleBinding{}, ErrGlobalAdminRequired
	case errors.Is(err, store.ErrRoleRevokeForbidden):
		return RoleBinding{}, detailedOrSentinel(err, ErrPermissionRevocation)
	case errors.Is(err, store.ErrManagerRequired):
		return RoleBinding{}, ErrManagerRequired
	case err != nil:
		return RoleBinding{}, err
	default:
		return roleBindingFromStore(item), nil
	}
}

// ListRoleBindingApprovals returns one page of proposed grants. A pending
// request past its decision deadline is reported as expired without rewriting
// the row: reads never mutate, and approval refuses it just the same.
func (service *Service) ListRoleBindingApprovals(
	ctx context.Context,
	input ListRoleBindingApprovalsInput,
) (RoleBindingApprovalPage, error) {
	if input.Page.Validate() != nil ||
		input.Now.IsZero() ||
		!allowedValue(input.Status, "pending", "approved", "rejected", "expired") {
		return RoleBindingApprovalPage{}, ErrInvalidInput
	}
	stored, total, err := service.store.ListRoleBindingApprovals(
		ctx,
		store.ListRoleBindingApprovalsParams{
			Status: input.Status,
			Now:    input.Now,
			Page:   input.Page,
		},
	)
	if err != nil {
		return RoleBindingApprovalPage{}, err
	}
	result := make([]RoleBindingApproval, 0, len(stored))
	for _, item := range stored {
		result = append(result, roleBindingApprovalFromStore(item, input.Now))
	}
	return RoleBindingApprovalPage{
		Approvals: result,
		Page:      pagination.NewResult(input.Page, total, len(result)),
	}, nil
}

func (service *Service) GetRoleBindingApproval(
	ctx context.Context,
	approvalID string,
	now time.Time,
) (RoleBindingApproval, error) {
	if !validation.IsUUID(approvalID) || now.IsZero() {
		return RoleBindingApproval{}, ErrInvalidInput
	}
	item, err := service.store.GetRoleBindingApproval(ctx, approvalID)
	if errors.Is(err, store.ErrRoleBindingApprovalNotFound) {
		return RoleBindingApproval{}, ErrApprovalNotFound
	}
	if err != nil {
		return RoleBindingApproval{}, err
	}
	return roleBindingApprovalFromStore(item, now), nil
}

func (service *Service) RequestRoleBindingApproval(
	ctx context.Context,
	input RequestRoleBindingApprovalInput,
) (RoleBindingApproval, error) {
	if !validRoleScope(
		input.Role, input.ScopeType, input.TenantID, input.ProjectID,
	) || !validation.IsUUID(input.SubjectID) ||
		strings.TrimSpace(input.Reason) != input.Reason ||
		len(input.Reason) > maxApprovalReasonSize ||
		!validGrantExpiry(input.ExpiresAt, input.Now) ||
		!validActorRequest(input.ActorUserID, input.RequestID, input.Now) {
		return RoleBindingApproval{}, ErrInvalidInput
	}
	role, err := service.store.FindRoleByName(ctx, input.Role)
	if errors.Is(err, store.ErrRoleNotFound) {
		return RoleBindingApproval{}, ErrNotFound
	}
	if err != nil {
		return RoleBindingApproval{}, err
	}
	if err := service.ensureWithinActorCeiling(
		ctx, input.ActorUserID, role.Permissions,
	); err != nil {
		return RoleBindingApproval{}, err
	}
	if err := ensureScopeCanCarry(input.ScopeType, role.Permissions); err != nil {
		return RoleBindingApproval{}, err
	}
	id, err := identifier.NewUUID()
	if err != nil {
		return RoleBindingApproval{}, err
	}
	// A request cannot need deciding longer than the grant it proposes would
	// last: the grant expiry is the earlier deadline when it falls inside the
	// standard request window.
	requestExpiresAt := input.Now.Add(approvalRequestLifetime)
	if input.ExpiresAt != nil && input.ExpiresAt.Before(requestExpiresAt) {
		requestExpiresAt = *input.ExpiresAt
	}
	item, _, err := service.store.RequestRoleBindingApproval(
		ctx,
		store.RequestRoleBindingApprovalParams{
			ID:               id,
			SubjectID:        input.SubjectID,
			Role:             input.Role,
			ScopeType:        input.ScopeType,
			TenantID:         input.TenantID,
			ProjectID:        input.ProjectID,
			GrantExpiresAt:   input.ExpiresAt,
			RequestExpiresAt: requestExpiresAt,
			RequestedBy:      input.ActorUserID,
			Reason:           input.Reason,
			RequestID:        input.RequestID,
			Now:              input.Now,
		},
	)
	switch {
	case errors.Is(err, store.ErrAccessStateConflict):
		return RoleBindingApproval{}, ErrNotFound
	case errors.Is(err, store.ErrAccessUserNotFound):
		return RoleBindingApproval{}, ErrNotFound
	case errors.Is(err, store.ErrRoleNotFound):
		return RoleBindingApproval{}, ErrNotFound
	case errors.Is(err, store.ErrGlobalAdminRequired):
		return RoleBindingApproval{}, ErrGlobalAdminRequired
	case errors.Is(err, store.ErrGlobalAdminPermanentRequired):
		return RoleBindingApproval{}, ErrPermanentAdminRequired
	case errors.Is(err, store.ErrRoleGrantForbidden):
		return RoleBindingApproval{}, detailedOrSentinel(err, ErrPermissionEscalation)
	case errors.Is(err, store.ErrApprovalManagerRequired):
		return RoleBindingApproval{}, ErrApprovalManagerRequired
	case errors.Is(err, store.ErrRoleBindingApprovalConflict):
		return RoleBindingApproval{}, ErrApprovalConflict
	case err != nil:
		return RoleBindingApproval{}, err
	default:
		return roleBindingApprovalFromStore(item, input.Now), nil
	}
}

func (service *Service) ApproveRoleBindingApproval(
	ctx context.Context,
	input DecideRoleBindingApprovalInput,
) (ApproveRoleBindingApprovalResult, error) {
	if !input.Confirm ||
		!validation.IsUUID(input.ApprovalID) ||
		!validActorRequest(input.ActorUserID, input.RequestID, input.Now) {
		return ApproveRoleBindingApprovalResult{}, ErrInvalidInput
	}
	id, err := identifier.NewUUID()
	if err != nil {
		return ApproveRoleBindingApprovalResult{}, err
	}
	binding, approval, err := service.store.ApproveRoleBindingApproval(
		ctx,
		store.ApproveRoleBindingApprovalParams{
			ApprovalID: input.ApprovalID,
			BindingID:  id,
			ApprovedBy: input.ActorUserID,
			RequestID:  input.RequestID,
			Now:        input.Now,
		},
	)
	switch {
	case errors.Is(err, store.ErrRoleBindingApprovalNotFound):
		return ApproveRoleBindingApprovalResult{}, ErrApprovalNotFound
	case errors.Is(err, store.ErrRoleBindingApprovalConflict):
		return ApproveRoleBindingApprovalResult{}, ErrApprovalConflict
	case errors.Is(err, store.ErrRoleBindingApprovalSelfDecision):
		return ApproveRoleBindingApprovalResult{}, ErrApprovalSelfDecision
	case errors.Is(err, store.ErrRoleBindingApprovalExpired):
		return ApproveRoleBindingApprovalResult{}, ErrApprovalExpired
	case errors.Is(err, store.ErrRoleBindingApprovalRoleChanged):
		return ApproveRoleBindingApprovalResult{}, ErrApprovalRoleChanged
	case errors.Is(err, store.ErrRoleBindingApprovalRequesterInvalid):
		return ApproveRoleBindingApprovalResult{}, ErrApprovalRequesterInvalid
	case errors.Is(err, store.ErrGlobalAdminRequired):
		return ApproveRoleBindingApprovalResult{}, ErrGlobalAdminRequired
	case errors.Is(err, store.ErrGlobalAdminPermanentRequired):
		return ApproveRoleBindingApprovalResult{}, ErrPermanentAdminRequired
	case errors.Is(err, store.ErrRoleGrantForbidden):
		return ApproveRoleBindingApprovalResult{}, detailedOrSentinel(err, ErrPermissionEscalation)
	case errors.Is(err, store.ErrApprovalManagerRequired):
		return ApproveRoleBindingApprovalResult{}, ErrApprovalManagerRequired
	case errors.Is(err, store.ErrAccessUserNotFound),
		errors.Is(err, store.ErrRoleNotFound):
		return ApproveRoleBindingApprovalResult{}, ErrNotFound
	case errors.Is(err, store.ErrRoleBindingConflict),
		errors.Is(err, store.ErrAccessStateConflict):
		return ApproveRoleBindingApprovalResult{}, ErrConflict
	case err != nil:
		return ApproveRoleBindingApprovalResult{}, err
	default:
		return ApproveRoleBindingApprovalResult{
			RoleBinding: roleBindingFromStore(binding),
			Approval:    roleBindingApprovalFromStore(approval, input.Now),
		}, nil
	}
}

func (service *Service) RejectRoleBindingApproval(
	ctx context.Context,
	input DecideRoleBindingApprovalInput,
) (RoleBindingApproval, error) {
	if !input.Confirm ||
		!validation.IsUUID(input.ApprovalID) ||
		!validActorRequest(input.ActorUserID, input.RequestID, input.Now) {
		return RoleBindingApproval{}, ErrInvalidInput
	}
	approval, err := service.store.RejectRoleBindingApproval(
		ctx,
		store.RejectRoleBindingApprovalParams{
			ApprovalID: input.ApprovalID,
			RejectedBy: input.ActorUserID,
			RequestID:  input.RequestID,
			Now:        input.Now,
		},
	)
	switch {
	case errors.Is(err, store.ErrRoleBindingApprovalNotFound):
		return RoleBindingApproval{}, ErrApprovalNotFound
	case errors.Is(err, store.ErrRoleBindingApprovalConflict):
		return RoleBindingApproval{}, ErrApprovalConflict
	case errors.Is(err, store.ErrRoleBindingApprovalSelfDecision):
		return RoleBindingApproval{}, ErrApprovalSelfDecision
	case errors.Is(err, store.ErrRoleBindingApprovalExpired):
		return RoleBindingApproval{}, ErrApprovalExpired
	case errors.Is(err, store.ErrApprovalManagerRequired):
		return RoleBindingApproval{}, ErrApprovalManagerRequired
	case errors.Is(err, store.ErrAccessStateConflict):
		return RoleBindingApproval{}, ErrConflict
	case err != nil:
		return RoleBindingApproval{}, err
	default:
		return roleBindingApprovalFromStore(approval, input.Now), nil
	}
}

func roleBindingApprovalFromStore(
	item store.RoleBindingApproval,
	now time.Time,
) RoleBindingApproval {
	status := item.Status
	if status == "pending" &&
		(!now.Before(item.RequestExpiresAt) ||
			(item.GrantExpiresAt != nil && !now.Before(*item.GrantExpiresAt))) {
		status = "expired"
	}
	return RoleBindingApproval{
		ID:               item.ID,
		SubjectID:        item.SubjectID,
		Role:             item.Role,
		ScopeType:        item.ScopeType,
		TenantID:         item.TenantID,
		ProjectID:        item.ProjectID,
		GrantExpiresAt:   item.GrantExpiresAt,
		RequestExpiresAt: item.RequestExpiresAt,
		Status:           status,
		RequestedBy:      item.RequestedBy,
		RequestedByName:  item.RequestedByName,
		Reason:           item.Reason,
		DecidedBy:        item.DecidedBy,
		DecidedByName:    item.DecidedByName,
		DecidedAt:        item.DecidedAt,
		RoleBindingID:    item.RoleBindingID,
		CreatedAt:        item.CreatedAt,
	}
}

// A grant expiry is a control only while it is still in the future and not so
// far away that nobody will revisit it. Nil stays valid: existing bindings and
// deliberate permanent grants are not turned into expiring ones by a request
// that simply omitted the field.
func validGrantExpiry(expiresAt *time.Time, now time.Time) bool {
	if expiresAt == nil {
		return true
	}
	if now.IsZero() {
		return false
	}
	return expiresAt.After(now.Add(time.Minute)) &&
		!expiresAt.After(now.Add(maxGrantLifetime))
}

func (service *Service) hashPassword(
	ctx context.Context,
	password []byte,
) (string, error) {
	select {
	case service.passwordHashes <- struct{}{}:
		defer func() { <-service.passwordHashes }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	result, err := auth.HashPassword(password, auth.DefaultPasswordParams())
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return result, nil
}

// allowedValue reports whether an optional enum filter is empty or known.
// Rejecting unknown values in the service keeps the check on the path every
// caller takes, rather than relying on each HTTP handler to remember it.
func allowedValue(value string, candidates ...string) bool {
	if value == "" {
		return true
	}
	for _, candidate := range candidates {
		if value == candidate {
			return true
		}
	}
	return false
}

// normalizeSearch lowercases the term so the store can compare it against
// already-lowercased columns.
func normalizeSearch(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func validDisplayName(value string) bool {
	return strings.TrimSpace(value) == value &&
		len(value) > 0 &&
		len(value) <= maxDisplayNameBytes
}

func validActorRequest(actorUserID string, requestID string, now time.Time) bool {
	return validation.IsUUID(actorUserID) &&
		strings.TrimSpace(requestID) != "" &&
		!now.IsZero()
}

// Refuses a binding that would grant nothing at all.
//
// Every permission has a scope floor — the narrowest binding scope that can
// still exercise it — and below that floor it is inert: `user.manage` on a
// Tenant or Project binding, `project.create` on a Project one. A role made
// entirely of permissions this scope cannot reach produces a binding that grants
// nothing, reads as an authorization, and is a mistake with no other reading —
// that one is refused.
//
// A role that mixes them is not refused, and the line is deliberately there.
// The builtin `admin` role bound to a Tenant is a real and useful grant: 21 of
// its 28 permissions apply inside that Tenant, and refusing it would mean no
// scoped binding could ever use the one role that means "everything here",
// forcing every deployment to hand-build a Tenant-shaped copy of it. What was
// wrong was never that the grant was partial — it was that the missing part was
// invisible. That is fixed where it was broken: `ListCapabilities` no longer
// reports the inert permissions, the permission dictionary marks them, and the
// Console says so on the role and on the binding form.
//
// Existing bindings are untouched. This is the create path, and permissions
// that were already inert stay inert rather than being taken away by an upgrade.
func ensureScopeCanCarry(scopeType string, permissions []string) error {
	if len(permissions) == 0 {
		return nil
	}
	inert := make([]string, 0, len(permissions))
	for _, permission := range permissions {
		if rbac.InertAt(rbac.Permission(permission), scopeType) {
			inert = append(inert, permission)
		}
	}
	if len(inert) != len(permissions) {
		return nil
	}
	sort.Strings(inert)
	return &scopeError{permissions: inert}
}

// scopeError reports which permissions the binding's scope cannot exercise.
type scopeError struct {
	permissions []string
}

func (err *scopeError) Error() string {
	return ErrRoleUnreachableAtScope.Error() + ": " + strings.Join(err.permissions, ", ")
}

func (err *scopeError) Is(target error) bool {
	return target == ErrRoleUnreachableAtScope
}

// Detail is what the HTTP layer returns in place of the fixed message: the
// permission names and nothing else, framed by the client. Same shape as the
// escalation refusal, and for the same reason — the names are the part the
// fixed message cannot carry.
func (err *scopeError) Detail() string {
	return strings.Join(err.permissions, ", ")
}

func validRoleScope(
	role string,
	scopeType string,
	tenantID string,
	projectID string,
) bool {
	// Only the shape is checked here. Whether the role exists is a question for
	// the store, which answers it and returns the permission set the ceiling
	// check needs — asking twice would be two answers about a role that can
	// change between them.
	if !validRoleName(role) {
		return false
	}
	switch scopeType {
	case "global":
		return tenantID == "" && projectID == ""
	case "tenant":
		return validation.IsUUID(tenantID) && projectID == ""
	case "project":
		return validation.IsUUID(tenantID) &&
			validation.IsUUID(projectID)
	default:
		return false
	}
}

// Reports the effective lock state, not the stored one.
//
// A lock is expired lazily: the row keeps `status = 'locked'` and its elapsed
// `lock_expires_at` until the next login attempt rewrites them. Passing that
// through tells every reader the account cannot sign in during a window where
// `auth.Service.Login` would in fact admit it — the API would be describing a
// state the rest of the Server no longer believes in, and a Console rendering it
// faithfully ends up printing "锁定至 7 秒前".
//
// The condition mirrors `lockActive` in the login path exactly, including the
// nil case: a `locked` row with no expiry is not holding anyone out, so it is
// not reported as holding anyone out.
//
// The failure counter is deliberately left alone. It is cleared by a successful
// login, and until then it is the only visible evidence of what happened.
func userFromStore(item store.ManagedUser, now time.Time) User {
	status := item.Status
	lockedAt := item.LockedAt
	lockExpiresAt := item.LockExpiresAt
	if status == "locked" && (lockExpiresAt == nil || !lockExpiresAt.After(now)) {
		status = "active"
		lockedAt = nil
		lockExpiresAt = nil
	}
	return User{
		ID:                item.ID,
		Username:          item.Username,
		DisplayName:       item.DisplayName,
		Status:            status,
		FailedLoginCount:  item.FailedLoginCount,
		LockedAt:          lockedAt,
		LockExpiresAt:     lockExpiresAt,
		PasswordChangedAt: item.PasswordChangedAt,
		CreatedAt:         item.CreatedAt,
		UpdatedAt:         item.UpdatedAt,
	}
}

func roleBindingFromStore(item store.ManagedRoleBinding) RoleBinding {
	return RoleBinding{
		ID:                 item.ID,
		SubjectID:          item.SubjectID,
		Role:               item.Role,
		ScopeType:          item.ScopeType,
		TenantID:           item.TenantID,
		ProjectID:          item.ProjectID,
		CreatedAt:          item.CreatedAt,
		ExpiresAt:          item.ExpiresAt,
		SubjectUsername:    item.SubjectUsername,
		SubjectDisplayName: item.SubjectDisplayName,
	}
}

func mapUserMutation(item store.ManagedUser, now time.Time, err error) (User, error) {
	switch {
	case errors.Is(err, store.ErrAccessUserNotFound):
		return User{}, ErrNotFound
	case errors.Is(err, store.ErrAccessStateConflict):
		return User{}, ErrConflict
	case errors.Is(err, store.ErrLastGlobalAdmin):
		return User{}, ErrLastAdmin
	case errors.Is(err, store.ErrGlobalAdminRequired):
		return User{}, ErrGlobalAdminRequired
	case errors.Is(err, store.ErrTargetAuthorityExceeded):
		return User{}, ErrTargetAuthorityExceeded
	case err != nil:
		return User{}, err
	default:
		return userFromStore(item, now), nil
	}
}
