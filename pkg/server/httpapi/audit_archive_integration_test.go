package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"yce/pkg/server/accessmanagement"
	"yce/pkg/server/audit"
	"yce/pkg/server/auditaction"
	"yce/pkg/server/auth"
	"yce/pkg/server/rbac"
	"yce/pkg/server/store"
)

// TestAuditExportAndArchive runs the two halves of the delivery path against a
// real database: the controlled export is authorized, described by a manifest
// and recorded; the archive moves the watermark, writes a verifiable segment and
// reports its state.
func TestAuditExportAndArchive(t *testing.T) {
	databaseURL := requireHTTPTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := openHTTPTestDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)

	authStore := store.NewAuthStore(pool)
	const password = "a sufficiently long audit archive password"
	admin, err := auth.CreateFirstGlobalAdministrator(
		ctx,
		authStore,
		auth.FirstGlobalAdministratorInput{
			Username:    "audit-admin",
			DisplayName: "Audit Administrator",
			Password:    []byte(password),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	authService := auth.NewService(authStore, auth.ServiceConfig{
		SessionIdleTimeout:          30 * time.Minute,
		SessionAbsoluteTimeout:      8 * time.Hour,
		MaxConcurrentPasswordChecks: 1,
	})
	rbacService := rbac.NewService(store.NewRBACStore(pool))
	auditStore := store.NewAuditStore(pool)
	auditService := audit.NewService(auditStore, rbacService)
	archiver, err := audit.NewArchiver(
		auditStore,
		audit.ArchiveConfig{
			Directory: t.TempDir(),
			BatchSize: 100,
			HMACKeys:  [][]byte{[]byte("test-archive-key")},
		},
		discardLogger(),
	)
	if err != nil {
		t.Fatal(err)
	}
	auditService.WithArchiver(archiver)
	accessService := accessmanagement.NewService(
		store.NewAccessManagementStore(pool),
		accessmanagement.Config{MaxConcurrentPasswordHashes: 1},
	).WithPermissionAuthority(rbacService)
	const viewerPassword = "a sufficiently long audit viewer password"
	if _, err := accessService.CreateUser(ctx, accessmanagement.CreateUserInput{
		Username:    "audit-viewer",
		DisplayName: "Audit Viewer",
		Password:    []byte(viewerPassword),
		ActorUserID: admin.ID,
		RequestID:   "create-audit-viewer",
		Now:         time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	router := New(
		discardLogger(),
		Dependencies{
			ReadinessCheck: pool.Ping,
			AuthService:    authService,
			AuditService:   auditService,
			RBACService:    rbacService,
		},
		Config{Authentication: defaultAuthenticationTestConfig()},
	)

	for index := 0; index < 3; index++ {
		if err := auditService.RecordSystemEvent(ctx, audit.SystemEventInput{
			Action:     auditaction.AuditRetentionPurge,
			TargetType: auditaction.TargetAuditArchive,
			Result:     "succeeded",
			RequestID:  "export-fixture-" + string(rune('a'+index)),
		}); err != nil {
			t.Fatal(err)
		}
	}

	login := httptest.NewRecorder()
	loginRequest := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/auth/login",
		strings.NewReader(`{"username":"audit-admin","password":"`+password+`"}`),
	)
	loginRequest.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(login, loginRequest)
	requirePhase1Status(t, login, http.StatusOK, "login")
	sessionCookie := findCookie(t, login.Result().Cookies(), sessionCookieName)
	csrfCookie := findCookie(t, login.Result().Cookies(), csrfCookieName)

	to := time.Now().UTC().Add(time.Hour)
	from := to.Add(-time.Hour)
	exportPath := "/api/v1/audit-events/export?from=" +
		url.QueryEscape(from.Format(time.RFC3339)) + "&to=" +
		url.QueryEscape(to.Format(time.RFC3339))
	export := phase1APIRequest(
		router, http.MethodGet, exportPath, "", sessionCookie, csrfCookie.Value, "",
	)
	requirePhase1Status(t, export, http.StatusOK, "export audit events")
	if contentType := export.Header().Get("Content-Type"); !strings.Contains(contentType, "ndjson") {
		t.Fatalf("export content type = %q", contentType)
	}
	lines := strings.Split(strings.TrimSpace(export.Body.String()), "\n")
	if len(lines) < 2 {
		t.Fatalf("export has %d lines", len(lines))
	}
	var manifest struct {
		Type   string `json:"type"`
		Count  int    `json:"count"`
		Digest string `json:"digest"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Type != "manifest" || manifest.Count != len(lines)-1 ||
		!strings.HasPrefix(manifest.Digest, "sha256:") {
		t.Fatalf("export manifest = %+v, lines = %d", manifest, len(lines))
	}

	// A limit that would omit events is a refusal, not a silently truncated
	// file whose manifest claims to describe the whole window.
	limited := phase1APIRequest(
		router, http.MethodGet, exportPath+"&export_limit=1", "",
		sessionCookie, csrfCookie.Value, "",
	)
	requirePhase1Status(t, limited, http.StatusUnprocessableEntity, "refuse truncated export")

	// The export itself is in the trail, so who took the copy is answerable.
	exported := phase1APIRequest(
		router, http.MethodGet,
		"/api/v1/audit-events?action="+auditaction.AuditExport,
		"", sessionCookie, csrfCookie.Value, "",
	)
	requirePhase1Status(t, exported, http.StatusOK, "list audit exports")
	var exportedPage struct {
		AuditEvents []struct {
			Action string `json:"action"`
		} `json:"audit_events"`
	}
	decodePhase1Response(t, exported, &exportedPage)
	if len(exportedPage.AuditEvents) != 1 ||
		exportedPage.AuditEvents[0].Action != auditaction.AuditExport {
		t.Fatalf("audit export row = %+v", exportedPage.AuditEvents)
	}

	// A user with no audit.read gets neither the export nor the archive state,
	// even though both are reachable routes behind authentication.
	viewerLogin := httptest.NewRecorder()
	viewerRequest := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/auth/login",
		strings.NewReader(`{"username":"audit-viewer","password":"`+viewerPassword+`"}`),
	)
	viewerRequest.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(viewerLogin, viewerRequest)
	requirePhase1Status(t, viewerLogin, http.StatusOK, "viewer login")
	viewerSession := findCookie(t, viewerLogin.Result().Cookies(), sessionCookieName)
	viewerCSRF := findCookie(t, viewerLogin.Result().Cookies(), csrfCookieName)
	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/audit-events/export"},
		{http.MethodGet, "/api/v1/audit-events/archive"},
	} {
		denied := phase1APIRequest(
			router, route.method, route.path, "",
			viewerSession, viewerCSRF.Value, "",
		)
		requirePhase1Status(t, denied, http.StatusForbidden, "deny "+route.path)
	}

	result, err := archiver.ArchiveOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.EventCount == 0 {
		t.Fatal("archive wrote no events")
	}
	status := phase1APIRequest(
		router, http.MethodGet, "/api/v1/audit-events/archive", "",
		sessionCookie, csrfCookie.Value, "",
	)
	requirePhase1Status(t, status, http.StatusOK, "read archive status")
	var archiveStatus struct {
		Archive struct {
			Enabled bool `json:"enabled"`
			State   struct {
				WatermarkID         string `json:"watermark_id"`
				ConsecutiveFailures int    `json:"consecutive_failures"`
			} `json:"state"`
		} `json:"archive"`
	}
	decodePhase1Response(t, status, &archiveStatus)
	if !archiveStatus.Archive.Enabled || archiveStatus.Archive.State.WatermarkID == "" ||
		archiveStatus.Archive.State.ConsecutiveFailures != 0 {
		t.Fatalf("archive status = %+v", archiveStatus)
	}

	verify := phase1APIRequest(
		router, http.MethodPost, "/api/v1/audit-events/archive/verify", "",
		sessionCookie, csrfCookie.Value, "",
	)
	requirePhase1Status(t, verify, http.StatusOK, "verify archive")
	var verified struct {
		Archive struct {
			Verification struct {
				Segments int      `json:"segments"`
				Verified int      `json:"verified"`
				Failures []string `json:"failures"`
			} `json:"verification"`
		} `json:"archive"`
	}
	decodePhase1Response(t, verify, &verified)
	if verified.Archive.Verification.Segments != 1 ||
		verified.Archive.Verification.Verified != 1 ||
		len(verified.Archive.Verification.Failures) != 0 {
		t.Fatalf("archive verification = %+v", verified.Archive.Verification)
	}
}
