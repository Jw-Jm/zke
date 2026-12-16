package httpapi

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestPodAccessWSSAcceptance is the authenticated half of the network-boundary
// acceptance that unit tests cannot answer: a real Server, a real Agent
// registered through the real enrollment endpoint, and a real Pod reached
// through the Agent's QUIC status stream.
//
// It is skipped unless YCE_ACCEPTANCE_SERVER_URL is set. The isolated
// environment itself is provisioned by hack/pod-access-wss-acceptance.sh; this
// file owns the browser-shaped client work (HTTPS session, CSRF, Pod Access
// activation, WSS terminal, denial paths and audit redaction).
//
// The test writes a redacted report to YCE_ACCEPTANCE_REPORT_DIR so a failed
// run still leaves evidence without cookies, tokens or terminal contents.
func TestPodAccessWSSAcceptance(t *testing.T) {
	config := loadPodAccessWSSAcceptanceConfig(t)
	recorder := &podAccessWSSRecorder{}
	report := podAccessWSSAcceptanceReport{
		GeneratedAt:    time.Now().UTC(),
		ClusterID:      config.clusterID,
		AppNamespace:   config.appNamespace,
		AgentNamespace: config.agentNamespace,
		Pod:            config.podName,
	}
	t.Cleanup(func() {
		report.Checks = recorder.checks
		report.Passed = !t.Failed()
		if err := writePodAccessWSSReport(config.reportDir, report); err != nil {
			t.Logf("write Pod Access/WSS acceptance report: %v", err)
		}
	})

	admin := newPodAccessWSSClient(t, config)
	admin.login(t, config.adminUser, config.adminPassword)

	suffix := randomAcceptanceHex(t, 6)
	username := "accpod" + suffix
	password := "Pod-" + randomAcceptanceHex(t, 18)
	roleName := "acc-pod-ops-" + suffix

	status, body := admin.request(t, http.MethodPost, "/api/v1/users", map[string]any{
		"username": username, "display_name": username, "password": password,
	}, admin.csrf(t), "")
	expectAcceptanceStatus(t, recorder, "user.create", status, http.StatusCreated, body)
	userID := acceptanceDataID(t, body)

	status, body = admin.request(t, http.MethodPost, "/api/v1/roles", map[string]any{
		"name": roleName, "display_name": "Pod Access/WSS acceptance",
		"description": "isolated acceptance role",
		"permissions": []string{"cluster.read", "cluster.pod.exec", "cluster.pod.port_forward"},
		"confirm":     true,
	}, admin.csrf(t), "")
	expectAcceptanceStatus(t, recorder, "role.create", status, http.StatusCreated, body)

	status, body = admin.request(t, http.MethodPost, "/api/v1/role-bindings", map[string]any{
		"subject_id": userID, "role": roleName, "scope_type": "project",
		"tenant_id": config.tenantID, "project_id": config.projectID, "confirm": true,
	}, admin.csrf(t), "")
	expectAcceptanceStatus(t, recorder, "role-binding.create", status, http.StatusCreated, body)
	bindingID := acceptanceDataID(t, body)

	user := newPodAccessWSSClient(t, config)
	user.login(t, username, password)

	status, body = user.request(t, http.MethodGet, "/api/v1/auth/me", nil, "", "")
	expectAcceptanceStatus(t, recorder, "session.capabilities", status, http.StatusOK, body)
	var session struct {
		Capabilities []struct {
			Role        string   `json:"role"`
			ScopeType   string   `json:"scope_type"`
			Permissions []string `json:"permissions"`
		} `json:"capabilities"`
	}
	acceptanceDecodeData(t, body, &session)
	expectedPermissions := map[string]bool{
		"cluster.read": true, "cluster.pod.exec": true, "cluster.pod.port_forward": true,
	}
	actualPermissions := map[string]bool{}
	for _, capability := range session.Capabilities {
		if capability.Role != roleName || capability.ScopeType != "project" {
			continue
		}
		for _, permission := range capability.Permissions {
			actualPermissions[permission] = true
		}
	}
	if len(actualPermissions) != len(expectedPermissions) {
		acceptanceFail(t, recorder, "session.least-privilege",
			fmt.Sprintf("permissions=%v", sortedAcceptanceKeys(actualPermissions)))
	}
	for permission := range expectedPermissions {
		if !actualPermissions[permission] {
			acceptanceFail(t, recorder, "session.least-privilege",
				"required permission is missing: "+permission)
		}
	}
	acceptancePass(t, recorder, "session.least-privilege")

	// Positive Pod Access: a real ticket, a real activation cookie, and the
	// dedicated Pod's own body over the real port-forward stream.
	status, body = user.request(t, http.MethodPost, podAccessCreatePath(config), map[string]any{
		"uid": config.podUID, "port": config.podPort, "session_duration_seconds": 900, "confirm": true,
	}, user.csrf(t), randomAcceptanceUUID(t))
	expectAcceptanceStatus(t, recorder, "pod-access.session.create", status, http.StatusCreated, body)
	var ticket struct {
		AccessURL string `json:"access_url"`
	}
	acceptanceDecodeData(t, body, &ticket)
	if !strings.HasPrefix(ticket.AccessURL, "https://") {
		acceptanceFail(t, recorder, "pod-access.session.url", "access URL is not HTTPS")
	}
	acceptancePass(t, recorder, "pod-access.session.url")

	podClient := newPodAccessWSSClient(t, config)
	response, err := podClient.http.Get(ticket.AccessURL)
	if err != nil {
		acceptanceFail(t, recorder, "pod-access.content", err.Error())
	}
	podBody, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	response.Body.Close()
	if readErr != nil {
		acceptanceFail(t, recorder, "pod-access.content", "read Pod response")
	}
	if response.StatusCode != http.StatusOK ||
		strings.TrimSpace(string(podBody)) != config.podMarker {
		acceptanceFail(t, recorder, "pod-access.content",
			fmt.Sprintf("status=%d marker=%t", response.StatusCode,
				strings.Contains(string(podBody), config.podMarker)))
	}
	acceptancePass(t, recorder, "pod-access.content")

	// Positive WSS terminal. The marker is produced by arithmetic so the
	// terminal's own echo of the command cannot satisfy the check.
	first, second := 1000+time.Now().UnixNano()%8000, 2000+time.Now().UnixNano()%7000
	wssMarker := fmt.Sprintf("WSS-MARK-%d", first+second)
	status, body = user.request(t, http.MethodPost, podExecCreatePath(config), map[string]any{
		"uid": config.podUID, "container": config.container, "columns": 80, "rows": 24, "confirm": true,
	}, user.csrf(t), randomAcceptanceUUID(t))
	expectAcceptanceStatus(t, recorder, "wss.session.create", status, http.StatusCreated, body)
	var terminal struct {
		WebSocketPath string `json:"websocket_path"`
		Subprotocol   string `json:"subprotocol"`
	}
	acceptanceDecodeData(t, body, &terminal)
	if terminal.Subprotocol != "yce.pod-exec.v1" {
		acceptanceFail(t, recorder, "wss.subprotocol", "unexpected subprotocol")
	}
	connection := acceptanceDialWSS(t, config, acceptanceWSSURL(config, terminal.WebSocketPath),
		acceptanceOrigin(config), user.sessionCookie(t))
	command := fmt.Sprintf("printf '%s\\n' \"$((%d+%d))\"\n", "WSS-MARK-%s", first, second)
	if err := acceptanceRunWSS(connection, wssMarker, command); err != nil {
		connection.Close()
		acceptanceFail(t, recorder, "wss.echo", err.Error())
	}
	_ = connection.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
		time.Now().Add(time.Second),
	)
	_ = connection.Close()
	acceptancePass(t, recorder, "wss.echo")

	// Unauthenticated create is refused before any target is resolved.
	anonymous := newPodAccessWSSClient(t, config)
	status, body = anonymous.request(t, http.MethodPost, podExecCreatePath(config), map[string]any{
		"uid": config.podUID, "container": config.container, "columns": 80, "rows": 24, "confirm": true,
	}, "", randomAcceptanceUUID(t))
	expectAcceptanceStatus(t, recorder, "deny.unauthenticated", status, http.StatusUnauthorized, body)

	// A user with no binding cannot create a terminal or a Pod Access ticket.
	noRoleUser := "accnopod" + randomAcceptanceHex(t, 6)
	noRolePassword := "Pod-" + randomAcceptanceHex(t, 18)
	status, body = admin.request(t, http.MethodPost, "/api/v1/users", map[string]any{
		"username": noRoleUser, "display_name": noRoleUser, "password": noRolePassword,
	}, admin.csrf(t), "")
	expectAcceptanceStatus(t, recorder, "deny.user.create", status, http.StatusCreated, body)
	noRole := newPodAccessWSSClient(t, config)
	noRole.login(t, noRoleUser, noRolePassword)
	status, body = noRole.request(t, http.MethodPost, podExecCreatePath(config), map[string]any{
		"uid": config.podUID, "container": config.container, "columns": 80, "rows": 24, "confirm": true,
	}, noRole.csrf(t), randomAcceptanceUUID(t))
	expectAcceptanceStatus(t, recorder, "deny.no-binding", status, http.StatusForbidden, body)
	status, body = noRole.request(t, http.MethodPost, podAccessCreatePath(config), map[string]any{
		"uid": config.podUID, "port": config.podPort, "session_duration_seconds": 900, "confirm": true,
	}, noRole.csrf(t), randomAcceptanceUUID(t))
	expectAcceptanceStatus(t, recorder, "deny.no-binding-pod-access", status, http.StatusForbidden, body)

	// The Agent Namespace is protected: port-forward and exec require the
	// Agent-Namespace permission in addition to the Pod permission.
	status, body = user.request(t, http.MethodPost,
		"/api/v1/clusters/"+config.clusterID+"/namespaces/"+config.agentNamespace+
			"/pods/acceptance-probe/access-sessions",
		map[string]any{
			"uid": "00000000-0000-0000-0000-000000000000", "port": 8080,
			"session_duration_seconds": 900, "confirm": true,
		}, user.csrf(t), randomAcceptanceUUID(t))
	expectAcceptanceStatus(t, recorder, "deny.agent-namespace", status, http.StatusForbidden, body)

	// A session is bound to its Cluster, Namespace and Pod. Reusing its id on
	// another path is refused, not redirected to the other target.
	status, body = user.request(t, http.MethodPost, podExecCreatePath(config), map[string]any{
		"uid": config.podUID, "container": config.container, "columns": 80, "rows": 24, "confirm": true,
	}, user.csrf(t), randomAcceptanceUUID(t))
	expectAcceptanceStatus(t, recorder, "deny.binding-source", status, http.StatusCreated, body)
	acceptanceDecodeData(t, body, &terminal)
	mismatchedPath := strings.Replace(
		terminal.WebSocketPath,
		"/namespaces/"+config.appNamespace+"/pods/"+config.podName,
		"/namespaces/yce-acc-mismatch-"+suffix+"/pods/other-pod",
		1,
	)
	acceptanceExpectWSSFailure(t, config, recorder, "deny.session-binding",
		acceptanceWSSURL(config, mismatchedPath), acceptanceOrigin(config),
		user.sessionCookie(t), http.StatusForbidden)

	// A browser from another origin is refused before the session is consumed.
	status, body = user.request(t, http.MethodPost, podExecCreatePath(config), map[string]any{
		"uid": config.podUID, "container": config.container, "columns": 80, "rows": 24, "confirm": true,
	}, user.csrf(t), randomAcceptanceUUID(t))
	expectAcceptanceStatus(t, recorder, "deny.cross-origin-source", status, http.StatusCreated, body)
	acceptanceDecodeData(t, body, &terminal)
	acceptanceExpectWSSFailure(t, config, recorder, "deny.cross-origin",
		acceptanceWSSURL(config, terminal.WebSocketPath), "https://not-the-server.example",
		user.sessionCookie(t), http.StatusForbidden)

	// Revocation while the terminal is open: the Server revalidates the
	// session, writes an AccessRevoked exit and records a denied audit event.
	status, body = user.request(t, http.MethodPost, podExecCreatePath(config), map[string]any{
		"uid": config.podUID, "container": config.container, "columns": 80, "rows": 24, "confirm": true,
	}, user.csrf(t), randomAcceptanceUUID(t))
	expectAcceptanceStatus(t, recorder, "revocation.session.create", status, http.StatusCreated, body)
	acceptanceDecodeData(t, body, &terminal)
	revokedConnection := acceptanceDialWSS(t, config,
		acceptanceWSSURL(config, terminal.WebSocketPath), acceptanceOrigin(config), user.sessionCookie(t))
	revokedFirst, revokedSecond := 3000+time.Now().UnixNano()%5000, 4000+time.Now().UnixNano()%5000
	revokedMarker := fmt.Sprintf("REVOKE-MARK-%d", revokedFirst+revokedSecond)
	revokedCommand := fmt.Sprintf("printf '%s\\n' \"$((%d+%d))\"\n", "REVOKE-MARK-%s", revokedFirst, revokedSecond)
	if err := acceptanceRunWSS(revokedConnection, revokedMarker, revokedCommand); err != nil {
		revokedConnection.Close()
		acceptanceFail(t, recorder, "revocation.marker", err.Error())
	}
	status, body = admin.request(t, http.MethodDelete, "/api/v1/role-bindings/"+bindingID,
		map[string]any{"confirm": true}, admin.csrf(t), "")
	expectAcceptanceStatus(t, recorder, "revocation.binding.delete", status, http.StatusOK, body)
	if err := acceptanceAwaitRevoked(revokedConnection); err != nil {
		revokedConnection.Close()
		acceptanceFail(t, recorder, "revocation.observed", err.Error())
	}
	revokedConnection.Close()
	acceptancePass(t, recorder, "revocation.observed")

	// Activation expiry is a separate lifecycle from session expiry: the
	// ticket is created but never activated.
	status, body = admin.request(t, http.MethodPost, podAccessCreatePath(config), map[string]any{
		"uid": config.podUID, "port": config.podPort, "session_duration_seconds": 900, "confirm": true,
	}, admin.csrf(t), randomAcceptanceUUID(t))
	expectAcceptanceStatus(t, recorder, "expiry.ticket.create", status, http.StatusCreated, body)
	acceptanceDecodeData(t, body, &ticket)
	time.Sleep(32 * time.Second)
	expiredClient := newPodAccessWSSClient(t, config)
	expiredResponse, err := expiredClient.http.Get(ticket.AccessURL)
	if err != nil {
		acceptanceFail(t, recorder, "expiry.activation", err.Error())
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(expiredResponse.Body, 1<<20))
	expiredResponse.Body.Close()
	if expiredResponse.StatusCode != http.StatusGone {
		acceptanceFail(t, recorder, "expiry.activation",
			fmt.Sprintf("status=%d", expiredResponse.StatusCode))
	}
	acceptancePass(t, recorder, "expiry.activation")

	// Audit: operations are named, the denied revocation is present, and no
	// terminal body or ticket content appears in the event payload.
	events, rawAudit := acceptanceAuditEvents(t, admin, config.clusterID, "kubernetes_pod.exec", "denied")
	for _, expected := range []struct{ action, result string }{
		{"kubernetes_pod.access_session.create", "succeeded"},
		{"kubernetes_pod.exec_session.create", "succeeded"},
		{"kubernetes_pod.exec", "succeeded"},
		{"kubernetes_pod.exec", "denied"},
	} {
		if !acceptanceHasAuditEvent(events, expected.action, expected.result) {
			acceptanceFail(t, recorder, "audit.event."+expected.action+"."+expected.result,
				"event is missing")
		}
	}
	if strings.Contains(rawAudit, wssMarker) || strings.Contains(rawAudit, revokedMarker) ||
		strings.Contains(rawAudit, config.podMarker) {
		acceptanceFail(t, recorder, "audit.redaction", "terminal or Pod body appeared in audit")
	}
	acceptancePass(t, recorder, "audit.redaction")
	if err := writeAcceptanceEvidence(config.reportDir, "audit-events.json", []byte(rawAudit)); err != nil {
		t.Logf("write audit evidence: %v", err)
	}
}

type podAccessWSSAcceptanceConfig struct {
	serverURL      string
	caFile         string
	adminUser      string
	adminPassword  string
	tenantID       string
	projectID      string
	clusterID      string
	appNamespace   string
	agentNamespace string
	podName        string
	podUID         string
	container      string
	podPort        int
	podMarker      string
	reportDir      string
}

func loadPodAccessWSSAcceptanceConfig(t *testing.T) podAccessWSSAcceptanceConfig {
	t.Helper()
	serverURL := strings.TrimSpace(os.Getenv("YCE_ACCEPTANCE_SERVER_URL"))
	if serverURL == "" {
		t.Skip("YCE_ACCEPTANCE_SERVER_URL is not configured")
	}
	parsed, err := url.Parse(serverURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		t.Fatal("YCE_ACCEPTANCE_SERVER_URL must be an HTTPS origin")
	}
	podPort, err := strconv.Atoi(acceptanceEnv(t, "YCE_ACCEPTANCE_POD_PORT"))
	if err != nil || podPort <= 0 || podPort > 65535 {
		t.Fatal("YCE_ACCEPTANCE_POD_PORT is invalid")
	}
	return podAccessWSSAcceptanceConfig{
		serverURL:      strings.TrimRight(serverURL, "/"),
		caFile:         acceptanceEnv(t, "YCE_ACCEPTANCE_CA_FILE"),
		adminUser:      acceptanceEnv(t, "YCE_ACCEPTANCE_ADMIN_USER"),
		adminPassword:  acceptanceEnv(t, "YCE_ACCEPTANCE_ADMIN_PASSWORD"),
		tenantID:       acceptanceEnv(t, "YCE_ACCEPTANCE_TENANT_ID"),
		projectID:      acceptanceEnv(t, "YCE_ACCEPTANCE_PROJECT_ID"),
		clusterID:      acceptanceEnv(t, "YCE_ACCEPTANCE_CLUSTER_ID"),
		appNamespace:   acceptanceEnv(t, "YCE_ACCEPTANCE_APP_NAMESPACE"),
		agentNamespace: acceptanceEnv(t, "YCE_ACCEPTANCE_AGENT_NAMESPACE"),
		podName:        acceptanceEnv(t, "YCE_ACCEPTANCE_POD"),
		podUID:         acceptanceEnv(t, "YCE_ACCEPTANCE_POD_UID"),
		container:      acceptanceEnv(t, "YCE_ACCEPTANCE_CONTAINER"),
		podPort:        podPort,
		podMarker:      acceptanceEnv(t, "YCE_ACCEPTANCE_POD_MARKER"),
		reportDir:      acceptanceEnv(t, "YCE_ACCEPTANCE_REPORT_DIR"),
	}
}

func acceptanceEnv(t *testing.T, name string) string {
	t.Helper()
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		t.Fatalf("%s is required", name)
	}
	return value
}

type podAccessWSSClient struct {
	baseURL   string
	http      *http.Client
	jar       http.CookieJar
	tlsConfig *tls.Config
}

func newPodAccessWSSClient(t *testing.T, config podAccessWSSAcceptanceConfig) *podAccessWSSClient {
	t.Helper()
	caPEM, err := os.ReadFile(config.caFile)
	if err != nil {
		t.Fatalf("read acceptance CA: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("acceptance CA file does not contain a PEM certificate")
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("create acceptance cookie jar: %v", err)
	}
	tlsConfig := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	transport := &http.Transport{TLSClientConfig: tlsConfig}
	return &podAccessWSSClient{
		baseURL:   config.serverURL,
		http:      &http.Client{Jar: jar, Transport: transport, Timeout: 30 * time.Second},
		jar:       jar,
		tlsConfig: tlsConfig,
	}
}

func (client *podAccessWSSClient) request(
	t *testing.T,
	method string,
	path string,
	body any,
	csrf string,
	idempotencyKey string,
) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("encode acceptance request: %v", err)
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, client.baseURL+path, reader)
	if err != nil {
		t.Fatalf("create acceptance request: %v", err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if csrf != "" {
		request.Header.Set("X-CSRF-Token", csrf)
	}
	if idempotencyKey != "" {
		request.Header.Set("Idempotency-Key", idempotencyKey)
	}
	response, err := client.http.Do(request)
	if err != nil {
		t.Fatalf("acceptance request %s %s failed: %v", method, path, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		t.Fatalf("read acceptance response: %v", err)
	}
	return response.StatusCode, data
}

func (client *podAccessWSSClient) login(t *testing.T, username, password string) {
	t.Helper()
	status, body := client.request(t, http.MethodPost, "/api/v1/auth/login",
		map[string]string{"username": username, "password": password}, "", "")
	if status != http.StatusOK {
		t.Fatalf("acceptance login as %s returned %d (%s)", username, status,
			acceptanceErrorCode(body))
	}
}

func (client *podAccessWSSClient) csrf(t *testing.T) string {
	t.Helper()
	return client.cookie(t, "yce_csrf")
}

func (client *podAccessWSSClient) sessionCookie(t *testing.T) string {
	t.Helper()
	return client.cookie(t, "yce_session")
}

func (client *podAccessWSSClient) cookie(t *testing.T, name string) string {
	t.Helper()
	parsed, err := url.Parse(client.baseURL)
	if err != nil {
		t.Fatalf("parse acceptance server URL: %v", err)
	}
	for _, cookie := range client.jar.Cookies(parsed) {
		if cookie.Name == name {
			return cookie.Value
		}
	}
	t.Fatalf("acceptance cookie %s is missing", name)
	return ""
}

type podAccessWSSRecorder struct {
	checks []podAccessWSSAcceptanceCheck
}

type podAccessWSSAcceptanceCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type podAccessWSSAcceptanceReport struct {
	GeneratedAt    time.Time                     `json:"generated_at"`
	ClusterID      string                        `json:"cluster_id"`
	AppNamespace   string                        `json:"app_namespace"`
	AgentNamespace string                        `json:"agent_namespace"`
	Pod            string                        `json:"pod"`
	Checks         []podAccessWSSAcceptanceCheck `json:"checks"`
	Passed         bool                          `json:"passed"`
}

func (recorder *podAccessWSSRecorder) add(name, status, detail string) {
	recorder.checks = append(recorder.checks, podAccessWSSAcceptanceCheck{
		Name: name, Status: status, Detail: detail,
	})
}

func acceptancePass(t *testing.T, recorder *podAccessWSSRecorder, name string) {
	t.Helper()
	recorder.add(name, "passed", "")
}

func acceptanceFail(t *testing.T, recorder *podAccessWSSRecorder, name, detail string) {
	t.Helper()
	recorder.add(name, "failed", detail)
	t.Fatalf("%s: %s", name, detail)
}

func expectAcceptanceStatus(
	t *testing.T,
	recorder *podAccessWSSRecorder,
	name string,
	got int,
	want int,
	body []byte,
) {
	t.Helper()
	if got == want {
		recorder.add(name, "passed", "")
		return
	}
	acceptanceFail(t, recorder, name,
		fmt.Sprintf("status=%d want=%d error_code=%s", got, want, acceptanceErrorCode(body)))
}

func acceptanceDecodeData(t *testing.T, body []byte, target any) {
	t.Helper()
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode acceptance response: %v", err)
	}
	if len(envelope.Data) == 0 {
		t.Fatal("acceptance response has no data")
	}
	if err := json.Unmarshal(envelope.Data, target); err != nil {
		t.Fatalf("decode acceptance data: %v", err)
	}
}

func acceptanceDataID(t *testing.T, body []byte) string {
	t.Helper()
	var data struct {
		ID string `json:"id"`
	}
	acceptanceDecodeData(t, body, &data)
	if data.ID == "" {
		t.Fatal("acceptance response data has no id")
	}
	return data.ID
}

func acceptanceErrorCode(body []byte) string {
	var envelope struct {
		Data struct {
			ErrorCode string `json:"error_code"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.Data.ErrorCode == "" {
		return "unknown"
	}
	return envelope.Data.ErrorCode
}

func podAccessCreatePath(config podAccessWSSAcceptanceConfig) string {
	return "/api/v1/clusters/" + config.clusterID + "/namespaces/" + config.appNamespace +
		"/pods/" + config.podName + "/access-sessions"
}

func podExecCreatePath(config podAccessWSSAcceptanceConfig) string {
	return "/api/v1/clusters/" + config.clusterID + "/namespaces/" + config.appNamespace +
		"/pods/" + config.podName + "/terminal-sessions"
}

func acceptanceOrigin(config podAccessWSSAcceptanceConfig) string {
	parsed, _ := url.Parse(config.serverURL)
	return parsed.Scheme + "://" + parsed.Host
}

func acceptanceWSSURL(config podAccessWSSAcceptanceConfig, path string) string {
	parsed, _ := url.Parse(config.serverURL)
	return "wss://" + parsed.Host + path
}

func acceptanceDialWSS(
	t *testing.T,
	config podAccessWSSAcceptanceConfig,
	address string,
	origin string,
	cookie string,
) *websocket.Conn {
	t.Helper()
	dialer := websocket.Dialer{
		TLSClientConfig:  configTLS(config),
		Subprotocols:     []string{"yce.pod-exec.v1"},
		HandshakeTimeout: 10 * time.Second,
		Proxy:            nil,
	}
	header := http.Header{}
	header.Set("Origin", origin)
	header.Set("Cookie", "yce_session="+cookie)
	connection, response, err := dialer.Dial(address, header)
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		t.Fatalf("acceptance WSS dial returned %d: %v", status, err)
	}
	return connection
}

func acceptanceExpectWSSFailure(
	t *testing.T,
	config podAccessWSSAcceptanceConfig,
	recorder *podAccessWSSRecorder,
	name string,
	address string,
	origin string,
	cookie string,
	want int,
) {
	t.Helper()
	dialer := websocket.Dialer{
		TLSClientConfig:  configTLS(config),
		Subprotocols:     []string{"yce.pod-exec.v1"},
		HandshakeTimeout: 10 * time.Second,
		Proxy:            nil,
	}
	header := http.Header{}
	header.Set("Origin", origin)
	header.Set("Cookie", "yce_session="+cookie)
	connection, response, err := dialer.Dial(address, header)
	if connection != nil {
		connection.Close()
	}
	if err == nil {
		acceptanceFail(t, recorder, name, "WSS dial unexpectedly succeeded")
	}
	status := 0
	if response != nil {
		status = response.StatusCode
	}
	if status != want {
		acceptanceFail(t, recorder, name, fmt.Sprintf("status=%d want=%d", status, want))
	}
	acceptancePass(t, recorder, name)
}

func configTLS(config podAccessWSSAcceptanceConfig) *tls.Config {
	caPEM, err := os.ReadFile(config.caFile)
	if err != nil {
		return &tls.Config{MinVersion: tls.VersionTLS12}
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

type podExecAcceptanceMessage struct {
	Type   string `json:"type"`
	Data   []byte `json:"data,omitempty"`
	Result string `json:"result,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func acceptanceRunWSS(connection *websocket.Conn, marker, command string) error {
	if err := connection.WriteJSON(podExecAcceptanceMessage{
		Type: "stdin", Data: []byte(command),
	}); err != nil {
		return fmt.Errorf("write terminal input: %w", err)
	}
	_ = connection.SetReadDeadline(time.Now().Add(20 * time.Second))
	var output bytes.Buffer
	for {
		var message podExecAcceptanceMessage
		if err := connection.ReadJSON(&message); err != nil {
			return fmt.Errorf("read terminal output: %w", err)
		}
		switch message.Type {
		case "stdout", "stderr":
			output.Write(message.Data)
			if strings.Contains(output.String(), marker) {
				return nil
			}
		case "exit":
			return fmt.Errorf("terminal exited before the marker (result=%s reason=%s)",
				message.Result, message.Reason)
		}
	}
}

func acceptanceAwaitRevoked(connection *websocket.Conn) error {
	_ = connection.SetReadDeadline(time.Now().Add(45 * time.Second))
	for {
		var message podExecAcceptanceMessage
		if err := connection.ReadJSON(&message); err != nil {
			return fmt.Errorf("terminal closed without an AccessRevoked exit: %w", err)
		}
		if message.Type == "exit" {
			if message.Reason != "AccessRevoked" {
				return fmt.Errorf("terminal exit reason=%q", message.Reason)
			}
			return nil
		}
	}
}

type acceptanceAuditEvent struct {
	Action     string `json:"action"`
	Result     string `json:"result"`
	TargetName string `json:"target_name"`
}

func acceptanceAuditEvents(
	t *testing.T,
	admin *podAccessWSSClient,
	clusterID string,
	action string,
	result string,
) ([]acceptanceAuditEvent, string) {
	t.Helper()
	var last []acceptanceAuditEvent
	var raw string
	for attempt := 0; attempt < 20; attempt++ {
		status, body := admin.request(t, http.MethodGet,
			"/api/v1/audit-events?cluster_id="+url.QueryEscape(clusterID)+"&limit=100", nil, "", "")
		if status != http.StatusOK {
			t.Fatalf("audit query returned %d (%s)", status, acceptanceErrorCode(body))
		}
		var data struct {
			Events []acceptanceAuditEvent `json:"audit_events"`
		}
		acceptanceDecodeData(t, body, &data)
		last, raw = data.Events, string(body)
		if acceptanceHasAuditEvent(last, action, result) {
			return last, raw
		}
		time.Sleep(500 * time.Millisecond)
	}
	return last, raw
}

func acceptanceHasAuditEvent(events []acceptanceAuditEvent, action, result string) bool {
	for _, event := range events {
		if event.Action == action && event.Result == result {
			return true
		}
	}
	return false
}

func writePodAccessWSSReport(directory string, report podAccessWSSAcceptanceReport) error {
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	return writeAcceptanceEvidence(directory, "pod-access-wss-report.json", encoded)
}

func writeAcceptanceEvidence(directory, name string, content []byte) error {
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(directory, name), content, 0o644)
}

func randomAcceptanceHex(t *testing.T, length int) string {
	t.Helper()
	buffer := make([]byte, length)
	if _, err := rand.Read(buffer); err != nil {
		t.Fatalf("generate acceptance random value: %v", err)
	}
	return hex.EncodeToString(buffer)
}

func randomAcceptanceUUID(t *testing.T) string {
	t.Helper()
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		t.Fatalf("generate acceptance UUID: %v", err)
	}
	buffer[6] = (buffer[6] & 0x0f) | 0x40
	buffer[8] = (buffer[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(buffer[0:4]), hex.EncodeToString(buffer[4:6]),
		hex.EncodeToString(buffer[6:8]), hex.EncodeToString(buffer[8:10]),
		hex.EncodeToString(buffer[10:16]))
}

func sortedAcceptanceKeys(values map[string]bool) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	for left := 0; left < len(keys); left++ {
		for right := left + 1; right < len(keys); right++ {
			if keys[right] < keys[left] {
				keys[left], keys[right] = keys[right], keys[left]
			}
		}
	}
	return keys
}
