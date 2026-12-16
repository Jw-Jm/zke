package aimodel

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"yce/pkg/shared/tlsconf"
)

type proxyConnectRejectedError struct{}

func (err proxyConnectRejectedError) Error() string {
	return "model egress proxy rejected CONNECT"
}

func isProxyConnectRejectedError(err error) bool {
	var rejected proxyConnectRejectedError
	return errors.As(err, &rejected)
}

// ClientConfig is the deployment-owned part of the model outbound client.
// The endpoint itself stays a platform setting; trust and the optional
// approved egress proxy belong to the deployment.
type ClientConfig struct {
	CACertificateFile string
	ProxyURL          string
	// DirectOnly disables environment proxy discovery. Dynamic model egress
	// authorization is tied to the configured hostname and its resolved
	// addresses, so an ambient HTTPS_PROXY must not silently redirect the
	// request through a different network destination.
	DirectOnly bool
	// DynamicEgress enables per-request host/port authorization, pinned dial
	// addresses from the current validated resolution and bounded wait for the
	// synchronizer acknowledgement. It also forces DirectOnly and disables
	// connection reuse.
	DynamicEgress *DynamicEgressConfig
}

// ValidateProxyURL accepts only an optional HTTPS proxy origin. Credentials,
// paths, queries and fragments are refused because the proxy is an egress
// boundary, not an endpoint with its own secret or application paths.
func ValidateProxyURL(raw string) error {
	_, err := parseProxyURL(raw)
	return err
}

func parseProxyURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	if strings.TrimSpace(raw) != raw {
		return nil, fmt.Errorf("model proxy URL must not contain surrounding whitespace")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("model proxy URL is not a valid URL")
	}
	if parsed.Scheme != "https" {
		return nil, fmt.Errorf("model proxy URL must use https://; plaintext proxy egress is not supported")
	}
	if parsed.Opaque != "" || parsed.Hostname() == "" {
		return nil, fmt.Errorf("model proxy URL must include a host")
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("model proxy URL must not contain credentials")
	}
	if parsed.Path != "" || parsed.RawPath != "" {
		return nil, fmt.Errorf("model proxy URL must not contain a path")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(raw, "#") {
		return nil, fmt.Errorf("model proxy URL must not contain a query or fragment")
	}
	if port := parsed.Port(); port != "" {
		number, portErr := strconv.Atoi(port)
		if portErr != nil || number < 1 || number > 65535 {
			return nil, fmt.Errorf("model proxy URL must contain a valid port")
		}
	} else if strings.HasSuffix(parsed.Host, ":") {
		return nil, fmt.Errorf("model proxy URL must contain a valid port")
	}
	return parsed, nil
}

// NewHTTPProberWithConfig builds the single client used by both the
// connectivity probe and streaming completions. An empty ProxyURL keeps the
// existing direct/environment-proxy behaviour; a configured proxy is fixed for
// every request, so a proxy failure can never fall back to a direct connection.
func NewHTTPProberWithConfig(config ClientConfig) (*HTTPProber, error) {
	proxyURL, err := parseProxyURL(config.ProxyURL)
	if err != nil {
		return nil, err
	}
	if proxyURL != nil && (config.DirectOnly || config.DynamicEgress != nil) {
		return nil, fmt.Errorf("model proxy URL cannot be combined with dynamic model egress")
	}
	var dynamic *dynamicEgress
	if config.DynamicEgress != nil {
		compiled, compileErr := newDynamicEgress(*config.DynamicEgress)
		if compileErr != nil {
			return nil, compileErr
		}
		dynamic = compiled
	}
	client, err := tlsconf.HTTPClient(0, config.CACertificateFile, nil)
	if err != nil {
		return nil, err
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("model client transport does not support proxy configuration")
	}
	if proxyURL == nil && (config.DirectOnly || dynamic != nil) {
		transport.Proxy = nil
	}
	if dynamic != nil {
		// Every request must use its own pinned plan and a fresh TLS
		// connection; an idle or multiplexed connection opened before a DNS
		// rotation or authorization revocation must never be reused.
		transport.DisableKeepAlives = true
		transport.ForceAttemptHTTP2 = false
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		transport.DialContext = dynamic.dialContextForRequest
	}
	if proxyURL != nil {
		transport.Proxy = http.ProxyURL(proxyURL)
		transport.OnProxyConnectResponse = func(
			_ context.Context, _ *url.URL, _ *http.Request, response *http.Response,
		) error {
			if response.StatusCode != http.StatusOK {
				return proxyConnectRejectedError{}
			}
			return nil
		}
		// Go's HTTPS proxy CONNECT exchange is HTTP/1.1. Keep this client on
		// HTTP/1.1 when an HTTPS proxy is configured; TLS verification and
		// certificate pinning through RootCAs stay unchanged.
		transport.ForceAttemptHTTP2 = false
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	return &HTTPProber{client: client, dynamic: dynamic}, nil
}

func dynamicPrepareFailure(ctx context.Context, err error) Outcome {
	if ctx.Err() != nil {
		return Outcome{
			Failure: FailureTimeout,
			Detail:  "测试请求在完成前被取消",
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return Outcome{
			Failure: FailureTimeout,
			Detail:  "模型端点解析或动态出站策略同步超时，未发送请求",
		}
	}
	return Outcome{
		Failure: FailureUnreachable,
		Detail:  "模型目标未获部署动态出站策略批准，或当前解析地址尚未完成策略同步，未发送请求",
	}
}
