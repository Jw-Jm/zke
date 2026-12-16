package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"time"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/flowcontrol"
	"yce/pkg/agent/resourcecache"
	"yce/pkg/shared/buildinfo"
	"yce/pkg/shared/identifier"
)

func Run(ctx context.Context, cfg Config, logger *slog.Logger) error {
	if ctx.Err() != nil {
		return nil
	}
	kubernetesConfig, err := loadKubernetesConfig(cfg.KubeconfigFile)
	if err != nil {
		return err
	}
	kubernetesConfig.UserAgent = "yce-agent/" + buildinfo.Version()
	if kubernetesConfig.Timeout == 0 ||
		kubernetesConfig.Timeout > cfg.Connection.MaxResourceRequestTimeout {
		kubernetesConfig.Timeout = cfg.Connection.MaxResourceRequestTimeout
	}
	// Helm gets its own copy of the connection, with the per-request timeout
	// set above replaced by the Helm Stream's. An install that waits for a
	// rollout keeps one watch open for the whole wait, and the two-minute
	// resource timeout would end it mid-rollout and report a failure that did
	// not happen. Helm applies its own timeout inside this bound.
	helmKubernetesConfig := rest.CopyConfig(kubernetesConfig)
	helmKubernetesConfig.Timeout = cfg.Connection.MaxHelmStreamTimeout
	kubernetesClient, err := kubernetes.NewForConfig(kubernetesConfig)
	if err != nil {
		return errors.New("create Kubernetes typed client")
	}
	dynamicClient, err := dynamic.NewForConfig(kubernetesConfig)
	if err != nil {
		return errors.New("create Kubernetes dynamic client")
	}
	// The resource cache draws on its own client rather than sharing the one
	// that serves requests. Its work is background work — one listing per
	// resource at startup, then long-lived watches — and it must never be able
	// to spend the rate-limit budget that a user's detail read, a write, a
	// terminal or a log stream is waiting on. A watch is held open for minutes,
	// so this copy also drops the per-request timeout that would otherwise cut
	// one short every two minutes.
	cacheKubernetesConfig := rest.CopyConfig(kubernetesConfig)
	cacheKubernetesConfig.Timeout = 0
	cacheKubernetesConfig.QPS = cfg.Cache.KubernetesQPS
	cacheKubernetesConfig.Burst = cfg.Cache.KubernetesBurst
	// Both clients are one background workload and therefore share one token
	// bucket. Constructing them independently from QPS/Burst would quietly give
	// discovery and LIST/WATCH separate buckets, doubling the configured burst.
	cacheKubernetesConfig.RateLimiter = flowcontrol.NewTokenBucketRateLimiter(
		cfg.Cache.KubernetesQPS,
		cfg.Cache.KubernetesBurst,
	)
	cacheDynamicClient, err := dynamic.NewForConfig(cacheKubernetesConfig)
	if err != nil {
		return errors.New("create Kubernetes resource cache client")
	}
	cacheDiscoveryConfig := rest.CopyConfig(cacheKubernetesConfig)
	// Discovery has no Context-aware interface. Keep it bounded even though the
	// long-lived WATCH client above intentionally has no request timeout.
	cacheDiscoveryConfig.Timeout = cfg.Connection.MaxResourceRequestTimeout
	cacheDiscoveryClient, err := discovery.NewDiscoveryClientForConfig(
		cacheDiscoveryConfig,
	)
	if err != nil {
		return errors.New("create Kubernetes resource cache discovery client")
	}

	store := NewIdentityStore(
		kubernetesClient,
		cfg.IdentityNamespace,
		cfg.IdentitySecretName,
	)
	if err := loadTrust(ctx, kubernetesClient, &cfg); err != nil {
		return err
	}
	version := buildinfo.Version()
	go runTerminalSessionJanitor(ctx, kubernetesClient, cfg.IdentityNamespace, logger)
	// The cache fills itself on its own goroutines and with its own Kubernetes
	// client, so the connection below — and the heartbeat that rides on it —
	// never waits behind a Cluster-wide listing.
	resourceCache := resourcecache.New(
		cacheDynamicClient,
		cacheDiscoveryClient,
		resourcecache.Config{},
		logger,
	)
	resourceCache.Start(ctx)
	defer resourceCache.Close()
	metricsForwarder, metricsCredentials := startMetricsIngest(
		ctx, cfg, kubernetesClient, logger,
	)
	startupID, err := identifier.NewUUID()
	if err != nil {
		return fmt.Errorf("generate Agent startup identifier: %w", err)
	}
	services := connectionServices{
		resourceHandler: newKubernetesResourceHandler(
			dynamicClient,
			kubernetesClient.Discovery(),
			cfg.Connection.MaxResourceBodyBytes,
			cfg.Connection.ResourceCompressionThresholdBytes,
			cfg.IdentityNamespace,
		),
		podLogsHandler:        newKubernetesPodLogsHandler(kubernetesClient),
		podExecHandler:        newKubernetesPodExecHandler(kubernetesClient, kubernetesConfig),
		podPortForwardHandler: newKubernetesPodPortForwardHandler(kubernetesClient, kubernetesConfig),
		resourceWatchHandler:  newKubernetesResourceWatchHandler(kubernetesClient),
		resourceCacheHandler: newKubernetesResourceCacheHandler(
			resourceCache,
			cfg.Connection.MaxResourceCacheBodyBytes,
			cfg.Connection.ResourceCompressionThresholdBytes,
		),
		terminalSessionHandler: newKubernetesTerminalSessionHandler(kubernetesClient, cfg.IdentityNamespace),
		metricsForwarder:       metricsForwarder,
		metricsCollectorHandler: newKubernetesMetricsCollectorHandler(
			kubernetesClient,
			collectorPlacement{
				Namespace:     cfg.IdentityNamespace,
				AdvertisedURL: cfg.MetricsIngest.AdvertisedURL,
				// The variable every Pod gets and nothing else does. It is
				// what client-go itself reads to decide the same question.
				InCluster: os.Getenv("KUBERNETES_SERVICE_HOST") != "",
			},
			// The same cache the endpoint authorizes against, so an install
			// takes effect on the very next write rather than on the next poll.
			metricsCredentials,
		),
		helmHandler: newKubernetesHelmHandler(helmHandlerConfig{
			RESTConfig: helmKubernetesConfig,
			MaxTimeout: cfg.Connection.MaxHelmStreamTimeout,
		}),
	}
	var connectionErr error
	for reenrolled := false; ; {
		identity, err := resolveIdentity(
			ctx, cfg, kubernetesClient, store, version, logger,
		)
		if err != nil {
			connectionErr = err
			break
		}
		if ctx.Err() != nil {
			return nil
		}
		logger.Info(
			"Agent identity ready",
			slog.String("cluster_id", identity.ClusterID),
			slog.String("agent_id", identity.AgentID),
			slog.Time("certificate_expires_at", identity.CertificateExpiresAt),
		)
		connectionErr = runConnectionLoopWithServices(
			ctx, cfg, store, identity, version, startupID, logger, services,
		)
		if connectionErr == nil || ctx.Err() != nil {
			break
		}
		// The Server will never accept this identity again, but a newer
		// enrollment token may already be installed beside it. Replace the
		// stale identity and enroll once, instead of exiting into
		// CrashLoopBackOff until an operator deletes the Secret by hand.
		if reenrolled || !agentIdentityRejected(connectionErr) {
			break
		}
		if _, err := loadEnrollmentToken(ctx, kubernetesClient, cfg.IdentityNamespace); err != nil {
			break
		}
		if err := store.Reset(ctx); err != nil {
			logger.Error(
				"reset rejected Agent identity",
				slog.String("error", err.Error()),
			)
			break
		}
		logger.Warn("Agent identity rejected; re-enrolling with the current enrollment token")
		reenrolled = true
	}
	logger.Info("agent stopped")
	return connectionErr
}

func resolveIdentity(
	ctx context.Context,
	cfg Config,
	kubernetesClient kubernetes.Interface,
	store *IdentityStore,
	version string,
	logger *slog.Logger,
) (LocalIdentity, error) {
	state, err := store.LoadOrCreatePending(ctx)
	if err != nil {
		return LocalIdentity{}, err
	}
	if state.Identity != nil {
		return *state.Identity, nil
	}
	token, err := loadEnrollmentToken(ctx, kubernetesClient, cfg.IdentityNamespace)
	if err != nil {
		return LocalIdentity{}, err
	}
	client, err := newRegistrationClient(cfg)
	if err != nil {
		return LocalIdentity{}, err
	}
	return enrollWithRetry(
		ctx, cfg, logger, store, client, token, *state.Pending, version,
	)
}

// startMetricsIngest brings up the collector endpoint.
//
// It runs whether or not a collector is installed. Before an install there is
// no credential, so the endpoint authorizes nobody; after one, the credential
// appears in the Secret the Agent itself wrote, and the refresh below picks it
// up without a restart. A missing Secret is therefore the normal starting
// state rather than a fault.
func startMetricsIngest(
	ctx context.Context,
	cfg Config,
	kubernetesClient kubernetes.Interface,
	logger *slog.Logger,
) (*metricsIngestForwarder, *metricsIngestTokens) {
	tokens := newMetricsIngestTokens(kubernetesClient, cfg.IdentityNamespace)
	if err := tokens.refresh(ctx); err != nil {
		logger.Debug(
			"Agent metrics ingest credential is not present yet",
			slog.String("error", err.Error()),
		)
	}
	certificate, _, err := ensureMetricsIngestCertificate(
		ctx,
		kubernetesClient,
		cfg.IdentityNamespace,
		cfg.MetricsIngest.AdvertisedURL,
	)
	if err != nil {
		// Collection is optional and its failure must not stop the Agent from
		// serving the Cluster. Without a certificate the endpoint cannot offer
		// HTTPS, so it stays off and the operator sees why.
		logger.Error(
			"Agent metrics ingest TLS certificate is unavailable",
			slog.String("error", err.Error()),
		)
		return nil, tokens
	}
	tlsProvider := newMetricsIngestTLS(certificate)
	forwarder := newMetricsIngestForwarder(cfg.MetricsIngest, tokens, logger)
	go runMetricsIngestTokenRefresh(
		ctx,
		tokens,
		cfg.MetricsIngest.TokenRefreshInterval,
		logger,
	)
	go func() {
		if err := runMetricsIngestEndpoint(
			ctx,
			cfg.MetricsIngest,
			forwarder,
			metricsIngestTLSConfig(tlsProvider),
			logger,
		); err != nil && ctx.Err() == nil {
			logger.Error(
				"Agent metrics ingest endpoint stopped",
				slog.String("error", err.Error()),
			)
		}
	}()
	return forwarder, tokens
}

func enrollWithRetry(
	ctx context.Context,
	cfg Config,
	logger *slog.Logger,
	store *IdentityStore,
	client *registrationClient,
	token string,
	pending PendingIdentity,
	version string,
) (LocalIdentity, error) {
	interval := cfg.Registration.RetryInitialInterval
	for {
		registration, err := client.Enroll(
			ctx,
			token,
			pending,
			version,
		)
		if err == nil {
			return store.Complete(ctx, pending, registration, time.Now().UTC())
		}
		if ctx.Err() != nil {
			return LocalIdentity{}, nil
		}
		retry, retryAfter := registrationRetry(err)
		if !retry {
			return LocalIdentity{}, err
		}
		delay := retryDelay(
			interval,
			retryAfter,
			cfg.Registration.RetryMaxInterval,
		)
		logger.Warn(
			"Agent enrollment will be retried",
			slog.String("error", err.Error()),
			slog.Duration("retry_after", delay),
		)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return LocalIdentity{}, nil
		case <-timer.C:
		}
		interval = min(interval*2, cfg.Registration.RetryMaxInterval)
	}
}

func registrationRetry(err error) (bool, time.Duration) {
	var responseError *registrationError
	if errors.As(err, &responseError) {
		return responseError.retryable, responseError.retryAfter
	}
	var decodeError *registrationResponseError
	if errors.As(err, &decodeError) {
		return decodeError.retryable, 0
	}
	if permanentTLSRegistrationError(err) {
		return false, 0
	}
	var requestError *url.Error
	if errors.As(err, &requestError) {
		if errors.Is(requestError.Err, io.EOF) ||
			errors.Is(requestError.Err, io.ErrUnexpectedEOF) ||
			errors.Is(requestError.Err, context.DeadlineExceeded) {
			return true, 0
		}
		var underlyingNetworkError net.Error
		if errors.As(requestError.Err, &underlyingNetworkError) {
			return true, 0
		}
		return false, 0
	}
	var networkError net.Error
	if errors.As(err, &networkError) {
		return true, 0
	}
	return false, 0
}

func permanentTLSRegistrationError(err error) bool {
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameError x509.HostnameError
	var invalidCertificate x509.CertificateInvalidError
	var recordHeaderError tls.RecordHeaderError
	return errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostnameError) ||
		errors.As(err, &invalidCertificate) ||
		errors.As(err, &recordHeaderError)
}

func retryDelay(
	interval time.Duration,
	retryAfter time.Duration,
	maximum time.Duration,
) time.Duration {
	delay := max(interval, retryAfter)
	jitter := 1 + rand.Float64()*0.2
	return min(time.Duration(float64(delay)*jitter), maximum)
}
