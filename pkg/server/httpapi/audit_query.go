package httpapi

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"yce/pkg/server/audit"
	"yce/pkg/server/auditaction"
	httpmiddleware "yce/pkg/server/httpapi/middleware"
	"yce/pkg/server/rbac"
)

type auditQueryHandler struct {
	baseHandler
	service *audit.Service
}

var auditQueryErrors = []errorMapping{
	{audit.ErrInvalidQuery, http.StatusBadRequest, "invalid_request", "invalid audit query"},
}

// auditQueryFilters are the audit trail's own selectors. They go through the
// shared list parser like every other filter so an unsupported or misspelled
// parameter is refused instead of widening the result set unnoticed.
var auditQueryFilters = []string{
	"actor_type",
	"result",
	"action",
	"target_type",
	"request_id",
	"tenant_id",
	"project_id",
	"cluster_id",
}

var auditExportFilters = append(append([]string{}, auditQueryFilters...),
	"from", "to", "export_limit",
)

// auditActionResponse is one entry of the audit action vocabulary. The group is
// declared by the Server rather than split from the name, because the names are
// not a reliable tree — `cluster.delete` and `cluster.enrollment.create` sit at
// different depths in the same family.
type auditActionResponse struct {
	Name  string `json:"name"`
	Group string `json:"group"`
}

// The `*_name` fields are the names the subjects carried when the event was
// written. They are the only way to read a row whose subject has since been
// deleted, so they are part of the event rather than something the Console
// resolves by id afterwards — by then there may be nothing to resolve.
type auditEventResponse struct {
	ID            string            `json:"id"`
	ActorType     string            `json:"actor_type"`
	ActorUserID   string            `json:"actor_user_id,omitempty"`
	ActorUserName string            `json:"actor_user_name,omitempty"`
	ActorAgentID  string            `json:"actor_agent_id,omitempty"`
	ScopeType     string            `json:"scope_type"`
	TenantID      string            `json:"tenant_id,omitempty"`
	TenantName    string            `json:"tenant_name,omitempty"`
	ProjectID     string            `json:"project_id,omitempty"`
	ProjectName   string            `json:"project_name,omitempty"`
	ClusterID     string            `json:"cluster_id,omitempty"`
	ClusterName   string            `json:"cluster_name,omitempty"`
	Action        string            `json:"action"`
	TargetType    string            `json:"target_type"`
	TargetID      string            `json:"target_id,omitempty"`
	TargetName    string            `json:"target_name,omitempty"`
	Result        string            `json:"result"`
	RequestID     string            `json:"request_id"`
	ActorIP       string            `json:"actor_ip,omitempty"`
	Detail        map[string]string `json:"detail,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
}

func newAuditQueryHandler(
	logger *slog.Logger,
	service *audit.Service,
	operationTimeout time.Duration,
) *auditQueryHandler {
	return &auditQueryHandler{
		baseHandler: newBaseHandler(logger, service, operationTimeout),
		service:     service,
	}
}

func (handler *auditQueryHandler) list(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	identity, _ := httpmiddleware.Identity(c)
	query, queryErr := parseListQuery(c, listFilters{extra: auditQueryFilters})
	if queryErr != nil {
		writeError(c, http.StatusBadRequest, "invalid_request", "invalid audit query")
		return
	}
	ctx, cancel := handler.operationContext(c)
	result, err := handler.service.Query(ctx, audit.QueryInput{
		UserID:     identity.User.ID,
		ActorType:  query.Filter("actor_type"),
		Result:     query.Filter("result"),
		Action:     query.Filter("action"),
		TargetType: query.Filter("target_type"),
		RequestID:  query.Filter("request_id"),
		TenantID:   query.Filter("tenant_id"),
		ProjectID:  query.Filter("project_id"),
		ClusterID:  query.Filter("cluster_id"),
		Page:       query.Page,
	})
	cancel()
	if errors.Is(err, rbac.ErrDenied) {
		handler.recordDenied(c, identity.User.ID)
		writeError(c, http.StatusForbidden, "forbidden", "permission denied")
		return
	}
	if handler.respondError(c, "query audit events", err, auditQueryErrors...) {
		return
	}
	events := make([]auditEventResponse, 0, len(result.Events))
	for _, item := range result.Events {
		events = append(events, auditEventResponse{
			ID:            item.ID,
			ActorType:     item.ActorType,
			ActorUserID:   item.ActorUserID,
			ActorUserName: item.ActorUserName,
			ActorAgentID:  item.ActorAgentID,
			ScopeType:     item.ScopeType,
			TenantID:      item.TenantID,
			TenantName:    item.TenantName,
			ProjectID:     item.ProjectID,
			ProjectName:   item.ProjectName,
			ClusterID:     item.ClusterID,
			ClusterName:   item.ClusterName,
			Action:        item.Action,
			TargetType:    item.TargetType,
			TargetID:      item.TargetID,
			TargetName:    item.TargetName,
			Result:        item.Result,
			RequestID:     item.RequestID,
			ActorIP:       item.ActorIP,
			Detail:        item.Detail,
			CreatedAt:     responseTime(item.CreatedAt),
		})
	}
	writeSuccess(c, http.StatusOK, gin.H{
		"audit_events": events,
		"pagination":   responsePagination(result.Page),
	})
}

// export streams a bounded, closed window of events as NDJSON.
//
// The manifest trailer carries a SHA-256 of the event lines, so the recipient
// can prove the file was not truncated or edited. The export row is written
// before the body is sent: if the trail cannot record that a copy left the
// Server, the copy does not leave.
func (handler *auditQueryHandler) export(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	identity, _ := httpmiddleware.Identity(c)
	query, queryErr := parseListQuery(c, listFilters{extra: auditExportFilters})
	if queryErr != nil {
		writeError(c, http.StatusBadRequest, "invalid_request", "invalid audit export query")
		return
	}
	limit := 1000
	if raw := query.Filter("export_limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > audit.MaxExportEvents {
			writeError(c, http.StatusBadRequest, "invalid_request", "invalid audit export limit")
			return
		}
		limit = parsed
	}
	from, fromErr := parseAuditExportTime(query.Filter("from"))
	to, toErr := parseAuditExportTime(query.Filter("to"))
	if fromErr != nil || toErr != nil {
		writeError(c, http.StatusBadRequest, "invalid_request", "invalid audit export time")
		return
	}

	ctx, cancel := handler.operationContext(c)
	result, err := handler.service.Export(ctx, audit.ExportInput{
		UserID:     identity.User.ID,
		ActorType:  query.Filter("actor_type"),
		Result:     query.Filter("result"),
		Action:     query.Filter("action"),
		TargetType: query.Filter("target_type"),
		RequestID:  query.Filter("request_id"),
		TenantID:   query.Filter("tenant_id"),
		ProjectID:  query.Filter("project_id"),
		ClusterID:  query.Filter("cluster_id"),
		From:       from,
		To:         to,
		Limit:      limit,
		Now:        time.Now().UTC(),
	})
	cancel()
	if errors.Is(err, rbac.ErrDenied) {
		handler.recordDenied(c, identity.User.ID)
		writeError(c, http.StatusForbidden, "forbidden", "permission denied")
		return
	}
	if errors.Is(err, audit.ErrExportTooLarge) {
		writeError(c, http.StatusUnprocessableEntity, "audit_export_too_large",
			"audit export exceeds the requested limit; narrow the window or lower the filters")
		return
	}
	if errors.Is(err, audit.ErrInvalidQuery) {
		writeError(c, http.StatusBadRequest, "invalid_request", "invalid audit export query")
		return
	}
	if handler.respondError(c, "export audit events", err) {
		return
	}

	var body bytes.Buffer
	hasher := sha256.New()
	for _, event := range result.Events {
		line, err := audit.ExportLine(event)
		if err != nil {
			handler.respondError(c, "encode audit export", err)
			return
		}
		hasher.Write(line)
		hasher.Write([]byte("\n"))
		body.Write(line)
		body.WriteByte('\n')
	}
	manifest, err := audit.ExportManifestFor(
		sha256.Sum256(body.Bytes()), len(result.Events), result.From, result.To,
	)
	if err != nil {
		handler.respondError(c, "encode audit export manifest", err)
		return
	}
	body.Write(manifest)
	body.WriteByte('\n')

	if !handler.recordRequiredOperation(c, auditedOperation{
		Scope:       auditScopeGlobal,
		ActorUserID: identity.User.ID,
		Action:      auditaction.AuditExport,
		TargetType:  auditaction.TargetAuditEvent,
		Result:      "succeeded",
		Detail: map[string]string{
			"count": strconv.Itoa(len(result.Events)),
			"from":  result.From.UTC().Format(time.RFC3339),
			"to":    result.To.UTC().Format(time.RFC3339),
		},
	}) {
		// The rows were read, but they have not been handed out. Refusing here
		// keeps an export from being the one privileged read with no record.
		writeError(c, http.StatusInternalServerError, "audit_unavailable",
			"audit trail is unavailable; export was not sent")
		return
	}
	c.Header("Content-Disposition",
		`attachment; filename="yce-audit-`+
			result.From.UTC().Format("20060102T150405Z")+"-"+
			result.To.UTC().Format("20060102T150405Z")+`.ndjson"`)
	c.Data(http.StatusOK, "application/x-ndjson; charset=utf-8", body.Bytes())
}

func parseAuditExportTime(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, err
	}
	return parsed.UTC(), nil
}

// archiveStatus reports the delivery watermark, the last failure and whether
// the archive directory is configured. It is authorized globally at the route:
// the state is system-wide and carries no Tenant data.
func (handler *auditQueryHandler) archiveStatus(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	identity, _ := httpmiddleware.Identity(c)
	ctx, cancel := handler.operationContext(c)
	status, err := handler.service.ArchiveStatus(ctx, identity.User.ID, false)
	cancel()
	if errors.Is(err, rbac.ErrDenied) {
		handler.recordDenied(c, identity.User.ID)
		writeError(c, http.StatusForbidden, "forbidden", "permission denied")
		return
	}
	if handler.respondError(c, "read audit archive status", err) {
		return
	}
	writeSuccess(c, http.StatusOK, gin.H{"archive": archiveStatusResponse(status)})
}

// verifyArchive re-checks the newest segments and records the outcome. A
// failure is reported with the segment names and reasons only; the events
// themselves stay in the archive.
func (handler *auditQueryHandler) verifyArchive(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	identity, _ := httpmiddleware.Identity(c)
	ctx, cancel := handler.operationContext(c)
	status, err := handler.service.ArchiveStatus(ctx, identity.User.ID, true)
	cancel()
	if errors.Is(err, rbac.ErrDenied) {
		handler.recordDenied(c, identity.User.ID)
		writeError(c, http.StatusForbidden, "forbidden", "permission denied")
		return
	}
	if handler.respondError(c, "verify audit archive", err) {
		return
	}
	verification := status.Verification
	if verification == nil {
		writeError(c, http.StatusConflict, "archive_unavailable",
			"audit archive is not configured")
		return
	}
	result := "succeeded"
	if len(verification.Failures) > 0 {
		result = "failed"
	}
	handler.recordOperation(c, auditedOperation{
		Scope:       auditScopeGlobal,
		ActorUserID: identity.User.ID,
		Action:      auditaction.AuditArchiveVerify,
		TargetType:  auditaction.TargetAuditArchive,
		Result:      result,
		Detail: map[string]string{
			"segments": strconv.Itoa(verification.Segments),
			"verified": strconv.Itoa(verification.Verified),
			"failures": strconv.Itoa(len(verification.Failures)),
		},
	})
	writeSuccess(c, http.StatusOK, gin.H{"archive": archiveStatusResponse(status)})
}

type auditArchiveStateResponse struct {
	WatermarkCreatedAt  *time.Time `json:"watermark_created_at,omitempty"`
	WatermarkID         string     `json:"watermark_id,omitempty"`
	LastSegment         string     `json:"last_segment,omitempty"`
	LastArchivedCount   int64      `json:"last_archived_count"`
	LastArchivedAt      *time.Time `json:"last_archived_at,omitempty"`
	LastAttemptAt       *time.Time `json:"last_attempt_at,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastError           string     `json:"last_error,omitempty"`
	IntegrityStatus     string     `json:"integrity_status"`
	IntegrityError      string     `json:"integrity_error,omitempty"`
	IntegrityCheckedAt  *time.Time `json:"integrity_checked_at,omitempty"`
	HeartbeatAt         *time.Time `json:"heartbeat_at,omitempty"`
}

type auditArchiveResponse struct {
	Directory    string                     `json:"directory,omitempty"`
	Enabled      bool                       `json:"enabled"`
	State        auditArchiveStateResponse  `json:"state"`
	Verification *audit.ArchiveVerification `json:"verification,omitempty"`
}

func archiveStatusResponse(status audit.ArchiveStatus) auditArchiveResponse {
	integrity := status.State.IntegrityStatus
	if integrity == "" {
		integrity = "unknown"
	}
	response := auditArchiveResponse{
		Directory:    status.Directory,
		Enabled:      status.Enabled,
		Verification: status.Verification,
		State: auditArchiveStateResponse{
			WatermarkID:         status.State.WatermarkID,
			LastSegment:         status.State.LastSegment,
			LastArchivedCount:   status.State.LastArchivedCount,
			ConsecutiveFailures: status.State.ConsecutiveFailures,
			LastError:           status.State.LastError,
			IntegrityStatus:     integrity,
			IntegrityError:      status.State.IntegrityError,
		},
	}
	if !status.State.IntegrityCheckedAt.IsZero() {
		value := responseTime(status.State.IntegrityCheckedAt)
		response.State.IntegrityCheckedAt = &value
	}
	if !status.State.HeartbeatAt.IsZero() {
		value := responseTime(status.State.HeartbeatAt)
		response.State.HeartbeatAt = &value
	}
	if !status.State.WatermarkCreatedAt.IsZero() {
		value := responseTime(status.State.WatermarkCreatedAt)
		response.State.WatermarkCreatedAt = &value
	}
	if !status.State.LastArchivedAt.IsZero() {
		value := responseTime(status.State.LastArchivedAt)
		response.State.LastArchivedAt = &value
	}
	if !status.State.LastAttemptAt.IsZero() {
		value := responseTime(status.State.LastAttemptAt)
		response.State.LastAttemptAt = &value
	}
	return response
}

func (handler *auditQueryHandler) recordDenied(c *gin.Context, userID string) {
	handler.recordFailure(c, failedOperation{
		Scope:       auditScopeGlobal,
		ActorUserID: userID,
		Action:      string(rbac.PermissionAuditRead),
		TargetType:  auditaction.TargetAuditEvent,
		Result:      "denied",
	})
}

// listActions reports the audit action vocabulary.
//
// The filter it feeds is an exact match, so a free-text box only ever worked for
// someone who already knew the spelling. The vocabulary is closed and the Server
// owns it, so the Server is what should say what the values are — a list copied
// into the Console would be a second definition that nothing keeps in step.
//
// Deliberately not derived from the caller's permissions: those say what an
// operator may do, these say what happened, and they are different vocabularies.
// The list is also not filtered by what the caller can see — it is the shape of
// the system, not its contents, and the events themselves remain scoped.
// The target types ride along for the same reason: `target_type` is a second
// closed vocabulary behind a second exact-match filter, and publishing one while
// leaving the other to be guessed only moves the problem.
func (handler *auditQueryHandler) listActions(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	actions := make([]auditActionResponse, 0, len(auditaction.All()))
	for _, item := range auditaction.All() {
		actions = append(actions, auditActionResponse{Name: item.Name, Group: item.Group})
	}
	writeSuccess(c, http.StatusOK, gin.H{
		"audit_actions":      actions,
		"audit_target_types": auditaction.TargetTypes(),
	})
}
