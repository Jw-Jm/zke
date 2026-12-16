package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"yce/pkg/server/accessmanagement"
	"yce/pkg/server/audit"
	"yce/pkg/server/auth"
	"yce/pkg/server/rbac"
	"yce/pkg/server/store"
)

func TestRBACHardeningHTTPFlow(t *testing.T) {
	databaseURL := requireHTTPTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := openHTTPTestDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)

	adminPassword := []byte("a sufficiently long hardening administrator password")
	admin, err := auth.CreateFirstGlobalAdministrator(
		ctx,
		store.NewAuthStore(pool),
		auth.FirstGlobalAdministratorInput{
			Username:    "hardening-admin",
			DisplayName: "Hardening Administrator",
			Password:    adminPassword,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	authService := auth.NewService(store.NewAuthStore(pool), auth.ServiceConfig{
		SessionIdleTimeout:          30 * time.Minute,
		SessionAbsoluteTimeout:      8 * time.Hour,
		MaxConcurrentPasswordChecks: 1,
		MaxFailedLoginAttempts:      3,
		AccountLockDuration:         time.Hour,
	})
	login := func(username string, password []byte) auth.LoginResult {
		t.Helper()
		result, err := authService.Login(ctx, auth.LoginInput{
			Username:  username,
			Password:  password,
			RequestID: "request-hardening-login-" + username,
			Now:       time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	adminLogin := login(admin.Username, adminPassword)
	rbacService := rbac.NewService(store.NewRBACStore(pool))
	router := New(
		discardLogger(),
		Dependencies{
			ReadinessCheck: pool.Ping,
			AuthService:    authService,
			AuditService:   audit.NewService(store.NewAuditStore(pool), rbacService),
			RBACService:    rbacService,
			AccessManagementService: accessmanagement.NewService(
				store.NewAccessManagementStore(pool),
				accessmanagement.Config{MaxConcurrentPasswordHashes: 1},
			).WithPermissionAuthority(rbacService),
		},
		Config{Authentication: defaultAuthenticationTestConfig()},
	)

	// Only a human session is an accepted principal on these APIs. An API
	// token, MCP client or delegated task that presents a Bearer credential is
	// refused rather than mapped onto a user identity that never authenticated.
	unsupported := httptest.NewRecorder()
	unsupportedRequest := httptest.NewRequest(
		http.MethodGet, "/api/v1/permissions", nil,
	)
	unsupportedRequest.Header.Set("Authorization", "Bearer unsupported-service-token")
	router.ServeHTTP(unsupported, unsupportedRequest)
	if unsupported.Code != http.StatusUnauthorized {
		t.Fatalf("unsupported principal status = %d", unsupported.Code)
	}
	assertErrorCode(t, unsupported, "unsupported_principal")

	secondAdminPassword := "a sufficiently long second administrator password"
	secondAdmin := createHardeningUser(
		t, router, adminLogin, "hardening-admin-two", secondAdminPassword,
	)
	secondAdminBinding := accessAPIRequest(
		router,
		http.MethodPost,
		"/api/v1/role-bindings",
		`{"subject_id":"`+secondAdmin.ID+`","role":"admin","scope_type":"global","confirm":true}`,
		adminLogin,
	)
	if secondAdminBinding.Code != http.StatusCreated {
		t.Fatalf("initial admin binding status = %d: %s", secondAdminBinding.Code, secondAdminBinding.Body)
	}
	secondAdminLogin := login("hardening-admin-two", []byte(secondAdminPassword))

	target := createHardeningUser(
		t, router, adminLogin, "hardening-target", "a sufficiently long hardening target password",
	)

	// Two administrators now exist, so a direct privileged grant is refused.
	direct := accessAPIRequest(
		router,
		http.MethodPost,
		"/api/v1/role-bindings",
		`{"subject_id":"`+target.ID+`","role":"admin","scope_type":"global","confirm":true}`,
		adminLogin,
	)
	if direct.Code != http.StatusConflict {
		t.Fatalf("direct privileged grant status = %d: %s", direct.Code, direct.Body)
	}
	assertErrorCode(t, direct, "approval_required")

	requestApproval := accessAPIRequest(
		router,
		http.MethodPost,
		"/api/v1/role-binding-approvals",
		`{"subject_id":"`+target.ID+`","role":"admin","scope_type":"global",`+
			`"expires_at":"`+time.Now().UTC().Add(2*time.Hour).Format(time.RFC3339)+`",`+
			`"reason":"temporary incident cover","confirm":true}`,
		adminLogin,
	)
	if requestApproval.Code != http.StatusCreated {
		t.Fatalf("approval request status = %d: %s", requestApproval.Code, requestApproval.Body)
	}
	var approval roleBindingApprovalResponse
	if err := decodeSuccessResponse(requestApproval, &approval); err != nil {
		t.Fatal(err)
	}
	if approval.Status != "pending" || approval.Role != "admin" {
		t.Fatalf("unexpected approval request: %+v", approval)
	}
	if approval.GrantExpiresAt == nil ||
		approval.RequestExpiresAt.After(*approval.GrantExpiresAt) {
		t.Fatalf("request outlives its grant: %+v", approval)
	}

	selfApproval := accessAPIRequest(
		router,
		http.MethodPost,
		"/api/v1/role-binding-approvals/"+approval.ID+"/approve",
		`{"confirm":true}`,
		adminLogin,
	)
	if selfApproval.Code != http.StatusForbidden {
		t.Fatalf("self approval status = %d: %s", selfApproval.Code, selfApproval.Body)
	}
	assertErrorCode(t, selfApproval, "approval_self_decision_forbidden")

	approved := accessAPIRequest(
		router,
		http.MethodPost,
		"/api/v1/role-binding-approvals/"+approval.ID+"/approve",
		`{"confirm":true}`,
		secondAdminLogin,
	)
	if approved.Code != http.StatusOK {
		t.Fatalf("approval status = %d: %s", approved.Code, approved.Body)
	}
	var approvedBody struct {
		RoleBinding roleBindingResponse         `json:"role_binding"`
		Approval    roleBindingApprovalResponse `json:"approval"`
	}
	if err := decodeSuccessResponse(approved, &approvedBody); err != nil {
		t.Fatal(err)
	}
	if approvedBody.Approval.Status != "approved" ||
		approvedBody.RoleBinding.ExpiresAt == nil ||
		approvedBody.RoleBinding.Role != rbac.RoleAdmin {
		t.Fatalf("approved grant = %+v / %+v", approvedBody.RoleBinding, approvedBody.Approval)
	}

	decidedAgain := accessAPIRequest(
		router,
		http.MethodPost,
		"/api/v1/role-binding-approvals/"+approval.ID+"/approve",
		`{"confirm":true}`,
		secondAdminLogin,
	)
	if decidedAgain.Code != http.StatusConflict {
		t.Fatalf("repeated approval status = %d: %s", decidedAgain.Code, decidedAgain.Body)
	}
	assertErrorCode(t, decidedAgain, "approval_decided")

	// An expiry in the past is a malformed grant, not an instantly dead one.
	expiredGrant := accessAPIRequest(
		router,
		http.MethodPost,
		"/api/v1/role-bindings",
		`{"subject_id":"`+target.ID+`","role":"viewer","scope_type":"global",`+
			`"expires_at":"`+time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)+`","confirm":true}`,
		adminLogin,
	)
	if expiredGrant.Code != http.StatusBadRequest {
		t.Fatalf("past expiry status = %d: %s", expiredGrant.Code, expiredGrant.Body)
	}

	revoked := createHardeningUser(
		t, router, adminLogin, "hardening-revoked", "a sufficiently long hardening revoked password",
	)
	createdBinding := accessAPIRequest(
		router,
		http.MethodPost,
		"/api/v1/role-bindings",
		`{"subject_id":"`+revoked.ID+`","role":"viewer","scope_type":"global",`+
			`"expires_at":"`+time.Now().UTC().Add(time.Hour).Format(time.RFC3339)+`","confirm":true}`,
		adminLogin,
	)
	if createdBinding.Code != http.StatusCreated {
		t.Fatalf("viewer binding status = %d: %s", createdBinding.Code, createdBinding.Body)
	}
	var binding roleBindingResponse
	if err := decodeSuccessResponse(createdBinding, &binding); err != nil {
		t.Fatal(err)
	}
	revokedLogin := login("hardening-revoked", []byte("a sufficiently long hardening revoked password"))
	if !hasRoleCapability(t, router, revokedLogin, "viewer") {
		t.Fatal("viewer capability missing before expiry")
	}

	// Move the grant into the past without going through the API: the point is
	// that authorization reads the database clock instead of a cached decision.
	if _, err := pool.Exec(ctx, `
UPDATE role_bindings
SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 hour'
WHERE id = $1
`, binding.ID); err != nil {
		t.Fatal(err)
	}
	if hasRoleCapability(t, router, revokedLogin, "viewer") {
		t.Fatal("expired grant is still reported as a capability")
	}

	// Restoring a future expiry makes the same row live again, and deleting it
	// removes the capability on the next request.
	if _, err := pool.Exec(ctx, `
UPDATE role_bindings
SET created_at = now(), expires_at = now() + interval '1 hour'
WHERE id = $1
`, binding.ID); err != nil {
		t.Fatal(err)
	}
	if !hasRoleCapability(t, router, revokedLogin, "viewer") {
		t.Fatal("renewed grant is not honored")
	}
	deleted := accessAPIRequest(
		router,
		http.MethodDelete,
		"/api/v1/role-bindings/"+binding.ID,
		`{"confirm":true}`,
		adminLogin,
	)
	if deleted.Code != http.StatusOK {
		t.Fatalf("delete binding status = %d: %s", deleted.Code, deleted.Body)
	}
	if hasRoleCapability(t, router, revokedLogin, "viewer") {
		t.Fatal("revoked grant is still reported as a capability")
	}

	// A valid cookie plus a Bearer credential is refused rather than resolved
	// to whichever one the Server happens to prefer: an unsupported identity
	// must not appear to have authorized the request.
	mixed := httptest.NewRecorder()
	mixedRequest := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	mixedRequest.AddCookie(&http.Cookie{
		Name:  sessionCookieName,
		Value: adminLogin.SessionToken,
	})
	mixedRequest.Header.Set("Authorization", "Bearer unsupported-service-token")
	router.ServeHTTP(mixed, mixedRequest)
	if mixed.Code != http.StatusUnauthorized {
		t.Fatalf("mixed principal status = %d: %s", mixed.Code, mixed.Body)
	}
	assertErrorCode(t, mixed, "unsupported_principal")

	// The list filter and its total must use the read clock. This request is
	// moved into the past through the database; it is expired for listing
	// purposes without having been rewritten.
	stale := accessAPIRequest(
		router,
		http.MethodPost,
		"/api/v1/role-binding-approvals",
		`{"subject_id":"`+target.ID+`","role":"admin","scope_type":"global",`+
			`"expires_at":"`+time.Now().UTC().Add(2*time.Hour).Format(time.RFC3339)+`",`+
			`"reason":"stale clock check","confirm":true}`,
		adminLogin,
	)
	if stale.Code != http.StatusCreated {
		t.Fatalf("stale approval request status = %d: %s", stale.Code, stale.Body)
	}
	var staleApproval roleBindingApprovalResponse
	if err := decodeSuccessResponse(stale, &staleApproval); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
UPDATE role_binding_approvals SET request_expires_at = now() - interval '1 minute'
WHERE id = $1
`, staleApproval.ID); err != nil {
		t.Fatal(err)
	}

	expiredList := accessAPIRequest(
		router,
		http.MethodGet,
		"/api/v1/role-binding-approvals?status=expired",
		"",
		adminLogin,
	)
	if expiredList.Code != http.StatusOK {
		t.Fatalf("expired approval list status = %d: %s", expiredList.Code, expiredList.Body)
	}
	var expiredPage struct {
		Approvals  []roleBindingApprovalResponse `json:"approvals"`
		Pagination struct {
			Total int `json:"total"`
		} `json:"pagination"`
	}
	if err := decodeSuccessResponse(expiredList, &expiredPage); err != nil {
		t.Fatal(err)
	}
	if expiredPage.Pagination.Total != 1 || len(expiredPage.Approvals) != 1 ||
		expiredPage.Approvals[0].Status != "expired" {
		t.Fatalf("expired approval page = %+v", expiredPage)
	}
	pendingList := accessAPIRequest(
		router,
		http.MethodGet,
		"/api/v1/role-binding-approvals?status=pending",
		"",
		adminLogin,
	)
	if pendingList.Code != http.StatusOK {
		t.Fatalf("pending approval list status = %d: %s", pendingList.Code, pendingList.Body)
	}
	var pendingPage struct {
		Approvals  []roleBindingApprovalResponse `json:"approvals"`
		Pagination struct {
			Total int `json:"total"`
		} `json:"pagination"`
	}
	if err := decodeSuccessResponse(pendingList, &pendingPage); err != nil {
		t.Fatal(err)
	}
	if pendingPage.Pagination.Total != 0 || len(pendingPage.Approvals) != 0 {
		t.Fatalf("pending approval page = %+v", pendingPage)
	}

	var requestAudits, approvalAudits int
	if err := pool.QueryRow(ctx, `
SELECT
    (SELECT count(*) FROM audit_events WHERE action = 'role_binding_approval.request' AND result = 'succeeded'),
    (SELECT count(*) FROM audit_events WHERE action = 'role_binding_approval.approve' AND result = 'succeeded')
`).Scan(&requestAudits, &approvalAudits); err != nil {
		t.Fatal(err)
	}
	if requestAudits != 2 || approvalAudits != 1 {
		t.Fatalf("approval audit rows = %d/%d", requestAudits, approvalAudits)
	}
}

func createHardeningUser(
	t *testing.T,
	router http.Handler,
	login auth.LoginResult,
	username string,
	password string,
) managedUserResponse {
	t.Helper()
	created := accessAPIRequest(
		router,
		http.MethodPost,
		"/api/v1/users",
		`{"username":"`+username+`","display_name":"`+username+`","password":"`+password+`"}`,
		login,
	)
	if created.Code != http.StatusCreated {
		t.Fatalf("create %s status = %d: %s", username, created.Code, created.Body)
	}
	var user managedUserResponse
	if err := decodeSuccessResponse(created, &user); err != nil {
		t.Fatal(err)
	}
	return user
}

func hasRoleCapability(
	t *testing.T,
	router http.Handler,
	login auth.LoginResult,
	role string,
) bool {
	t.Helper()
	session := accessAPIRequest(router, http.MethodGet, "/api/v1/auth/me", "", login)
	if session.Code != http.StatusOK {
		t.Fatalf("session status = %d: %s", session.Code, session.Body)
	}
	var body currentSessionResponse
	if err := decodeSuccessResponse(session, &body); err != nil {
		t.Fatal(err)
	}
	for _, capability := range body.Capabilities {
		if capability.Role == role {
			return true
		}
	}
	return false
}
