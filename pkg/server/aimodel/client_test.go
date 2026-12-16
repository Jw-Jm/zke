package aimodel

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"
)

func probeAgainst(t *testing.T, handler http.HandlerFunc, timeout time.Duration) Outcome {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return NewHTTPProber().Probe(context.Background(), Target{
		BaseURL:     server.URL + "/v1",
		Model:       "qwen2.5-32b-instruct",
		APIProtocol: APIProtocolChatCompletions,
		APIKey:      "sk-test",
		Timeout:     timeout,
	})
}

func TestProbeSucceedsOnACompletionResponse(t *testing.T) {
	t.Parallel()

	var receivedPath, receivedAuthorization string
	var receivedBody map[string]any
	outcome := probeAgainst(t, func(writer http.ResponseWriter, request *http.Request) {
		receivedPath = request.URL.Path
		receivedAuthorization = request.Header.Get("Authorization")
		payload, _ := io.ReadAll(request.Body)
		_ = json.Unmarshal(payload, &receivedBody)
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`))
	}, 5*time.Second)

	if !outcome.Succeeded || outcome.Status != http.StatusOK {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
	if receivedPath != "/v1"+chatCompletionsPath {
		t.Fatalf("probe called %q", receivedPath)
	}
	if receivedAuthorization != "Bearer sk-test" {
		t.Fatalf("credential not presented: %q", receivedAuthorization)
	}
	if receivedBody["model"] != "qwen2.5-32b-instruct" {
		t.Fatalf("probe did not carry the configured model: %v", receivedBody["model"])
	}
}

func TestProbeSupportsResponsesAPI(t *testing.T) {
	t.Parallel()

	var receivedPath string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		receivedPath = request.URL.Path
		_, _ = writer.Write([]byte(`{"output":[{"type":"message"}]}`))
	}))
	t.Cleanup(server.Close)

	outcome := NewHTTPProber().Probe(context.Background(), Target{
		BaseURL: server.URL + "/v1", Model: "agent-model",
		APIProtocol: APIProtocolResponses, Timeout: 5 * time.Second,
	})
	if !outcome.Succeeded || receivedPath != "/v1"+responsesPath {
		t.Fatalf("unexpected Responses probe: path=%q outcome=%+v", receivedPath, outcome)
	}
}

// An endpoint that takes no credential is a supported configuration, and the
// probe must not invent an Authorization header for it.
func TestProbeOmitsTheHeaderWithoutAKey(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if _, present := request.Header["Authorization"]; present {
			t.Error("unauthenticated endpoint received an Authorization header")
		}
		_, _ = writer.Write([]byte(`{"choices":[]}`))
	}))
	t.Cleanup(server.Close)

	outcome := NewHTTPProber().Probe(context.Background(), Target{
		BaseURL: server.URL, Model: "local-model",
		APIProtocol: APIProtocolChatCompletions, Timeout: 5 * time.Second,
	})
	if !outcome.Succeeded {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
}

func TestProbeClassifiesStatusCodes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		status  int
		failure Failure
	}{
		{"凭证被拒", http.StatusUnauthorized, FailureUnauthorized},
		{"没有权限", http.StatusForbidden, FailureUnauthorized},
		{"模型或路径不存在", http.StatusNotFound, FailureModelNotFound},
		{"请求被拒绝", http.StatusBadRequest, FailureUnexpectedResponse},
		{"端点自身故障", http.StatusInternalServerError, FailureUnexpectedResponse},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			outcome := probeAgainst(t, func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(testCase.status)
				_, _ = writer.Write([]byte(`{"error":{"message":"sk-test leaked into the body"}}`))
			}, 5*time.Second)

			if outcome.Succeeded || outcome.Failure != testCase.failure {
				t.Fatalf("unexpected outcome: %+v", outcome)
			}
			if outcome.Status != testCase.status {
				t.Fatalf("status %d not reported, got %d", testCase.status, outcome.Status)
			}
			// The endpoint's body is outside YCE and may quote the request.
			// Nothing from it reaches the operator.
			if outcome.Detail == "" || strings.Contains(outcome.Detail, "sk-test") {
				t.Fatalf("detail must be written by YCE: %q", outcome.Detail)
			}
		})
	}
}

// A 200 from something that is not a completions endpoint — a reverse proxy's
// index page at the wrong path, say — is a misconfiguration, not a success.
func TestProbeRefusesANonCompletionBody(t *testing.T) {
	t.Parallel()

	outcome := probeAgainst(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/html")
		_, _ = writer.Write([]byte("<html><body>nginx</body></html>"))
	}, 5*time.Second)

	if outcome.Succeeded || outcome.Failure != FailureUnexpectedResponse {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
}

func TestOutcomeFromTransportErrorClassifiesWrappedCauses(t *testing.T) {
	t.Parallel()

	const secret = "sk-secret https://user:pass@model.example.test/v1 203.0.113.10 /private/path"
	cases := []struct {
		name       string
		err        error
		wantDetail string
	}{
		{
			name: "连接被拒绝",
			err: fmt.Errorf("%s: %w", secret, &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: fmt.Errorf("dial tcp: %w", syscall.ECONNREFUSED),
			}),
			wantDetail: "连接被拒绝",
		},
		{
			name: "DNS 解析失败",
			err: fmt.Errorf("%s: %w", secret, &net.DNSError{
				Err: "no such host", Name: "model.example.test", Server: "203.0.113.53",
			}),
			wantDetail: "无法解析模型端点域名",
		},
		{
			name: "TLS 证书校验失败",
			err: fmt.Errorf("%s: %w", secret, &tls.CertificateVerificationError{
				Err: x509.HostnameError{Certificate: &x509.Certificate{}, Host: "model.example.test"},
			}),
			wantDetail: "证书校验失败",
		},
		{
			name:       "未知证书错误包装",
			err:        fmt.Errorf("%s: %w", secret, x509.UnknownAuthorityError{}),
			wantDetail: "证书校验失败",
		},
		{
			name:       "无法识别的传输错误",
			err:        fmt.Errorf("%s: %w", secret, errors.New("unexpected transport failure")),
			wantDetail: "无法连接到模型端点，请检查接入地址、网络与证书",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			outcome := outcomeFromTransportError(context.Background(), context.Background(), testCase.err)
			if outcome.Succeeded || outcome.Failure != FailureUnreachable || outcome.Status != 0 {
				t.Fatalf("unexpected outcome: %+v", outcome)
			}
			if !strings.Contains(outcome.Detail, testCase.wantDetail) {
				t.Fatalf("detail %q does not contain %q", outcome.Detail, testCase.wantDetail)
			}
			for _, fragment := range []string{
				"sk-secret", "user:pass", "model.example.test", "203.0.113.10", "203.0.113.53", "/private/path",
			} {
				if strings.Contains(outcome.Detail, fragment) {
					t.Fatalf("detail leaked %q: %q", fragment, outcome.Detail)
				}
			}
		})
	}
}

type timeoutTestError struct {
	err error
}

func (err timeoutTestError) Error() string { return err.err.Error() }
func (err timeoutTestError) Unwrap() error { return err.err }
func (timeoutTestError) Timeout() bool     { return true }
func (timeoutTestError) Temporary() bool   { return false }

func TestOutcomeFromTransportErrorKeepsCancelAndTimeoutPriority(t *testing.T) {
	t.Parallel()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	expiredCtx, expire := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expire()

	refused := fmt.Errorf("dial: %w", syscall.ECONNREFUSED)
	cases := []struct {
		name       string
		requestCtx context.Context
		callerCtx  context.Context
		err        error
		wantDetail string
	}{
		{
			name:       "调用方取消优先于连接拒绝",
			requestCtx: context.Background(),
			callerCtx:  canceledCtx,
			err:        refused,
			wantDetail: "取消",
		},
		{
			name:       "请求超时优先于连接拒绝",
			requestCtx: expiredCtx,
			callerCtx:  context.Background(),
			err:        refused,
			wantDetail: "请求超时",
		},
		{
			name:       "传输层超时优先于连接拒绝",
			requestCtx: context.Background(),
			callerCtx:  context.Background(),
			err:        fmt.Errorf("wrapped: %w", timeoutTestError{err: refused}),
			wantDetail: "请求超时",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			outcome := outcomeFromTransportError(testCase.requestCtx, testCase.callerCtx, testCase.err)
			if outcome.Succeeded || outcome.Failure != FailureTimeout || outcome.Status != 0 {
				t.Fatalf("unexpected outcome: %+v", outcome)
			}
			if !strings.Contains(outcome.Detail, testCase.wantDetail) {
				t.Fatalf("detail %q does not contain %q", outcome.Detail, testCase.wantDetail)
			}
		})
	}
}

func TestProbeReportsATimeout(t *testing.T) {
	t.Parallel()

	// The handler waits for the client to give up rather than for a fixed
	// delay, so the test spends exactly the probe's timeout and the server can
	// still shut down cleanly afterwards.
	outcome := probeAgainst(t, func(writer http.ResponseWriter, request *http.Request) {
		select {
		case <-request.Context().Done():
		case <-time.After(2 * time.Second):
		}
		writer.WriteHeader(http.StatusOK)
	}, 100*time.Millisecond)

	if outcome.Succeeded || outcome.Failure != FailureTimeout {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
	if outcome.Status != 0 {
		t.Fatalf("no response arrived, so no status: %d", outcome.Status)
	}
}

func TestProbeReportsAnUnreachableEndpoint(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	address := server.URL
	server.Close()

	outcome := NewHTTPProber().Probe(context.Background(), Target{
		BaseURL: address + "/v1", Model: "qwen2.5-32b-instruct",
		APIProtocol: APIProtocolChatCompletions, Timeout: 5 * time.Second,
	})
	if outcome.Succeeded || outcome.Failure != FailureUnreachable || outcome.Status != 0 {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
	if strings.Contains(outcome.Detail, strings.TrimPrefix(address, "http://")) {
		t.Fatalf("detail leaked endpoint address: %q", outcome.Detail)
	}
}

// Following a redirect would hand the credential to a host the operator never
// configured, so the redirect is reported rather than followed.
func TestProbeDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()

	elsewhere := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		t.Errorf("redirect was followed to %s with %q", request.URL.Path, request.Header.Get("Authorization"))
		_, _ = writer.Write([]byte(`{"choices":[]}`))
	}))
	t.Cleanup(elsewhere.Close)

	outcome := probeAgainst(t, func(writer http.ResponseWriter, _ *http.Request) {
		http.Redirect(writer, &http.Request{}, elsewhere.URL, http.StatusTemporaryRedirect)
	}, 5*time.Second)

	if outcome.Succeeded || outcome.Failure != FailureUnexpectedResponse {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
}
