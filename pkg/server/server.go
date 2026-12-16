package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"yce/pkg/server/accessmanagement"
	"yce/pkg/server/agentconn"
	"yce/pkg/server/agentinstall"
	"yce/pkg/server/agentmanagement"
	"yce/pkg/server/agentstatus"
	"yce/pkg/server/aimodel"
	"yce/pkg/server/airuntime"
	"yce/pkg/server/aisession"
	"yce/pkg/server/aiskills"
	"yce/pkg/server/aitools"
	"yce/pkg/server/audit"
	"yce/pkg/server/auditaction"
	"yce/pkg/server/auth"
	"yce/pkg/server/clusteroverview"
	"yce/pkg/server/clusterterminal"
	"yce/pkg/server/customapplications"
	"yce/pkg/server/enrollment"
	"yce/pkg/server/helm"
	"yce/pkg/server/httpapi"
	"yce/pkg/server/kubernetesdescribe"
	"yce/pkg/server/kubernetesmanifest"
	"yce/pkg/server/kubernetesresource"
	"yce/pkg/server/metricscollector"
	"yce/pkg/server/metricsingest"
	"yce/pkg/server/metricslibrary"
	"yce/pkg/server/metricsquery"
	"yce/pkg/server/pki"
	"yce/pkg/server/platformsettings"
	"yce/pkg/server/podaccess"
	"yce/pkg/server/podexec"
	"yce/pkg/server/podlogs"
	"yce/pkg/server/podportforward"
	"yce/pkg/server/rbac"
	"yce/pkg/server/resourcemanagement"
	"yce/pkg/server/resourcewatch"
	"yce/pkg/server/secretbox"
	"yce/pkg/server/store"
	"yce/pkg/server/store/migrations"
	"yce/pkg/shared/buildinfo"
	"yce/pkg/shared/tlsconf"
)

// Most documents one manifest request may carry.
//
// Every document is a separate round trip to the Cluster's Agent, and they run
// in sequence, so this is what keeps one operator's file from occupying that
// Cluster's resource stream for as long as the file is long. It is generous
// enough for the manifests operators actually paste — a Helm-rendered chart of a
// single application sits well inside it — and a file larger than this is one
// that belongs in a pipeline rather than in a console form.
const maxManifestDocuments = 64

const (
	loopbackEndpointProfileID     = "00000000-0000-0000-0000-000000000010"
	desktopEndpointProfileID      = "00000000-0000-0000-0000-000000000011"
	deploymentDefaultEndpointID   = "00000000-0000-0000-0000-000000000012"
	deploymentDefaultEndpointName = "部署配置默认端点"
)

func Run(ctx context.Context, cfg Config, logger *slog.Logger) error {
	runContext, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	if err := validateConsoleDirectory(cfg.HTTP.ConsoleDirectory); err != nil {
		return err
	}

	databaseContext, cancelDatabase := context.WithTimeout(ctx, cfg.Database.ConnectTimeout)
	database, err := store.Open(databaseContext, store.PoolConfig{
		URL:             cfg.Database.URL,
		MaxConnections:  cfg.Database.MaxConnections,
		MinConnections:  cfg.Database.MinConnections,
		MaxConnLifetime: cfg.Database.MaxConnLifetime,
		MaxConnIdleTime: cfg.Database.MaxConnIdleTime,
	})
	cancelDatabase()
	if err != nil {
		return err
	}
	defer database.Close()

	migrationContext, cancelMigration := context.WithTimeout(ctx, cfg.Database.MigrationTimeout)
	migrationResult, err := migrations.Apply(migrationContext, database)
	cancelMigration()
	if err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	logger.Info("database schema ready",
		slog.Int64("current_version", migrationResult.CurrentVersion),
		slog.Int("applied_count", len(migrationResult.AppliedVersions)),
	)
	// Loaded before anything that seals or opens a secret. The key is not in
	// the database: a stolen backup cannot decrypt a model credential or a CA
	// private key without this file, and the file is backed up with the data.
	var masterKey *secretbox.Keyring
	if cfg.DataSecurity.PreviousMasterKeyFile != "" {
		masterKey, err = secretbox.LoadWithPrevious(
			cfg.DataSecurity.MasterKeyFile,
			cfg.DataSecurity.PreviousMasterKeyFile,
		)
	} else {
		masterKey, err = secretbox.LoadOrCreate(cfg.DataSecurity.MasterKeyFile)
	}
	if err != nil {
		return fmt.Errorf("load data security master key: %w", err)
	}
	logger.Info("data security master key ready",
		slog.String("key_version", masterKey.Version()),
		slog.Bool("rotation", cfg.DataSecurity.PreviousMasterKeyFile != ""),
	)
	platformSettingsStore := store.NewPlatformSettingsStore(database)
	replacedWorkloadImages, err := reconcilePlatformWorkloadImages(
		ctx,
		platformSettingsStore,
		cfg.WorkloadImages.Agent,
		time.Now().UTC(),
	)
	if err != nil {
		return err
	}
	if replacedWorkloadImages > 0 {
		logger.Info("replaced the historical default platform workload image",
			slog.Int64("workloads", replacedWorkloadImages),
		)
	}
	publicHTTPURL, publicQUICAddress := cfg.AgentInstall.EffectiveEndpoint()
	var registrationCAPEM []byte
	if caFile := strings.TrimSpace(cfg.AgentInstall.RegistrationCACertificateFile); caFile != "" {
		registrationCAPEM, err = os.ReadFile(caFile)
		if err != nil {
			return fmt.Errorf("read Agent registration CA certificate: %w", err)
		}
	}
	defaultEndpoint, err := platformSettingsStore.ReconcileDefaultEndpoint(ctx, store.ReconcileDefaultEndpointParams{
		ReservedID: deploymentDefaultEndpointID, ReservedName: deploymentDefaultEndpointName,
		PresetProfileIDs: []string{loopbackEndpointProfileID, desktopEndpointProfileID},
		RegistrationURL:  publicHTTPURL, QUICAddress: publicQUICAddress,
		RegistrationCACertificatePEM: string(registrationCAPEM),
		Now:                          time.Now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("reconcile platform default Agent endpoint: %w", err)
	}
	logger.Info("platform default Agent endpoint ready",
		slog.String("profile_id", defaultEndpoint.ID),
		slog.String("registration_url", defaultEndpoint.RegistrationURL),
		slog.String("quic_address", defaultEndpoint.QUICAddress),
	)
	listenerDNSNames, listenerIPAddresses, err := platformsettings.DesiredListenerSANs(ctx, platformSettingsStore)
	if err != nil {
		return fmt.Errorf("load Agent endpoint SANs: %w", err)
	}
	pkiSettings := cfg.AgentPKI
	managedPKIConfig := pki.Config{
		Directory:                pkiSettings.Directory,
		AgentClientCAValidity:    pkiSettings.ClientCAValidity,
		AgentListenerCAValidity:  pkiSettings.ListenerCAValidity,
		AgentListenerValidity:    pkiSettings.ListenerValidity,
		AgentListenerRenewBefore: pkiSettings.ListenerRenewBefore,
		ListenerDNSNames:         listenerDNSNames, ListenerIPAddresses: listenerIPAddresses,
		Sealer: masterKey,
	}
	managedFiles, err := pki.Ensure(
		ctx,
		database,
		managedPKIConfig,
		time.Now().UTC(),
	)
	if err != nil {
		return fmt.Errorf("prepare managed Server PKI: %w", err)
	}
	cfg.AgentIdentity.CACertificateFile = managedFiles.AgentClientCACertificate
	cfg.AgentIdentity.CAPrivateKeyFile = managedFiles.AgentClientCAPrivateKey
	cfg.AgentListener.TLS.CertificateFile = managedFiles.AgentListenerCertificate
	cfg.AgentListener.TLS.PrivateKeyFile = managedFiles.AgentListenerPrivateKey
	listenerCertificateReloader, err := agentconn.NewTLSCertificateReloader(
		managedFiles.AgentListenerCertificate,
		managedFiles.AgentListenerPrivateKey,
	)
	if err != nil {
		return err
	}
	logServerPKIExpiry(logger, managedFiles.State, cfg.AgentPKI.Monitor.WarnBefore)
	modelClientConfig := aimodel.ClientConfig{
		CACertificateFile: cfg.AIOps.ModelCACertificateFile,
		ProxyURL:          cfg.AIOps.ModelProxyURL,
		DirectOnly:        cfg.AIOps.DynamicModelEgress.Enabled,
	}
	if cfg.AIOps.DynamicModelEgress.Enabled {
		dynamicConfig := cfg.AIOps.DynamicModelEgress
		modelClientConfig.DynamicEgress = &aimodel.DynamicEgressConfig{
			ApprovedHosts:       append([]string(nil), dynamicConfig.ApprovedHosts...),
			AllowedPorts:        append([]int(nil), dynamicConfig.AllowedPorts...),
			AllowedPrivateCIDRs: append([]string(nil), dynamicConfig.AllowedPrivateCIDRs...),
			TargetFile:          dynamicConfig.TargetFile,
			MaxAddresses:        dynamicConfig.MaxAddresses,
			ResolveTimeout:      dynamicConfig.ResolveTimeout,
			SyncTimeout:         dynamicConfig.SyncTimeout,
		}
	}
	modelProber, err := aimodel.NewHTTPProberWithConfig(modelClientConfig)
	if err != nil {
		return fmt.Errorf("configure model endpoint client: %w", err)
	}
	aiModelSettingsStore := store.NewAIModelSettingsStore(database, masterKey)
	credentialProtection, err := aiModelSettingsStore.ProtectStoredAPIKey(ctx)
	if err != nil {
		return fmt.Errorf("protect stored AI model credential: %w", err)
	}
	if credentialProtection.SealedLegacy {
		logger.Info("sealed the legacy plaintext AI model credential")
	}
	if credentialProtection.Rotated {
		logger.Info("re-sealed the AI model credential with the current master key")
	}
	aiModelSettingsService := aimodel.NewService(
		aiModelSettingsStore,
		modelProber,
	)
	var modelEgressPublisher *aimodel.ModelEgressPublisher
	if cfg.AIOps.DynamicModelEgress.Enabled {
		modelEgressPublisher = aimodel.NewModelEgressPublisher(
			aiModelSettingsStore,
			cfg.AIOps.DynamicModelEgress.TargetFile,
			logger,
		)
		aiModelSettingsService.SetOnChange(func(ctx context.Context) {
			if err := modelEgressPublisher.Publish(ctx); err != nil && ctx.Err() == nil {
				logger.Warn(
					"could not publish model egress target after settings update",
					slog.String("error", err.Error()),
				)
			}
		})
	}
	// A turn is driven by a goroutine in this process, so any session still
	// marked working belongs to a process that is gone. Ending them here,
	// before anything can open a new turn, keeps the history from showing a
	// turn that never advances and never ends.
	aiSessionService := aisession.NewService(store.NewAISessionStore(database), aisession.Config{
		DailyTurnLimit: cfg.AIOps.Quota.DailyTurns, DailyTokenLimit: cfg.AIOps.Quota.DailyTokens,
	})
	interruptedTurns, err := aiSessionService.RecoverInterrupted(ctx, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("recover interrupted AIOps turns: %w", err)
	}
	if interruptedTurns > 0 {
		logger.Warn("ended AIOps turns left by a previous Server process",
			slog.Int64("turns", interruptedTurns))
	}
	platformSettingsService := platformsettings.NewService(
		platformSettingsStore,
		managedFiles.AgentListenerCertificate,
		func(ctx context.Context, dnsNames, ipAddresses []string, now time.Time) error {
			reconcileConfig := managedPKIConfig
			reconcileConfig.ListenerDNSNames = dnsNames
			reconcileConfig.ListenerIPAddresses = ipAddresses
			if _, err := pki.Ensure(ctx, database, reconcileConfig, now); err != nil {
				return fmt.Errorf("reconcile Agent Listener certificate: %w", err)
			}
			if err := listenerCertificateReloader.Reload(); err != nil {
				return fmt.Errorf("activate Agent Listener certificate: %w", err)
			}
			return nil
		},
	)
	// Before anything can authorize. `admin` means "every permission the Server defines", so
	// a release that adds one widens that row here — leaving it to the migration
	// that created the row would mean the new permission reached nobody, and a
	// permission granted to nobody reads exactly like a denial.
	roleContext, cancelRoles := context.WithTimeout(
		ctx,
		cfg.Auth.OperationTimeout,
	)
	err = reconcileBuiltinRoles(
		roleContext,
		store.NewAccessManagementStore(database),
		time.Now().UTC(),
	)
	cancelRoles()
	if err != nil {
		return fmt.Errorf("reconcile builtin roles: %w", err)
	}
	authStore := store.NewAuthStore(database)
	certificateSigner, err := loadAgentCertificateSigner(cfg.AgentIdentity, masterKey)
	if err != nil {
		return err
	}

	authenticationService := auth.NewService(
		authStore,
		auth.ServiceConfig{
			SessionIdleTimeout:          cfg.Auth.SessionIdleTimeout,
			SessionAbsoluteTimeout:      cfg.Auth.SessionAbsoluteTimeout,
			MaxConcurrentPasswordChecks: cfg.Auth.MaxConcurrentPasswordChecks,
			MaxFailedLoginAttempts:      cfg.Auth.AccountLockout.MaxFailedAttempts,
			AccountLockDuration:         cfg.Auth.AccountLockout.Duration,
		},
	)
	rbacService := rbac.NewService(store.NewRBACStore(database))
	auditStore := store.NewAuditStore(database)
	auditService := audit.NewService(auditStore, rbacService)
	var auditArchiver *audit.Archiver
	if cfg.Retention.AuditArchiveDirectory != "" {
		// The archive MAC key is independent of the master key so that
		// rotating the master does not make every existing segment look
		// tampered. Renaming this file to audit-archive.key.previous rotates it,
		// and old segments stay verifiable until they age out.
		archiveKeyFile := filepath.Join(
			filepath.Dir(cfg.DataSecurity.MasterKeyFile),
			"audit-archive.key",
		)
		var archiveKey *secretbox.Keyring
		if _, statErr := os.Stat(archiveKeyFile + ".previous"); statErr == nil {
			// The operator renamed the old key aside; create the new current
			// key on this start so the two-file rotation needs one move.
			if _, currentErr := os.Stat(archiveKeyFile); os.IsNotExist(currentErr) {
				if _, createErr := secretbox.LoadOrCreate(archiveKeyFile); createErr != nil {
					return fmt.Errorf("create audit archive key: %w", createErr)
				}
			}
			archiveKey, err = secretbox.LoadWithPrevious(
				archiveKeyFile,
				archiveKeyFile+".previous",
			)
		} else {
			archiveKey, err = secretbox.LoadOrCreate(archiveKeyFile)
		}
		if err != nil {
			return fmt.Errorf("load audit archive key: %w", err)
		}
		auditArchiver, err = audit.NewArchiver(
			auditStore,
			audit.ArchiveConfig{
				Directory: cfg.Retention.AuditArchiveDirectory,
				HMACKeys:  archiveKey.Subkeys("audit-archive"),
			},
			logger,
		)
		if err != nil {
			return fmt.Errorf("prepare audit archive: %w", err)
		}
		auditService.WithArchiver(auditArchiver)
	}
	enrollmentService := enrollment.NewService(
		store.NewEnrollmentStore(database),
		enrollment.ServiceConfig{
			TokenTTL:              enrollment.DefaultTokenTTL,
			CertificateSigner:     certificateSigner,
			ConfigurationResolver: platformSettingsService,
		},
	)
	listenerCACertificate, err := pki.CertificatePEM(managedFiles.AgentListenerCACertificate)
	if err != nil {
		return fmt.Errorf("read Agent installation Listener CA: %w", err)
	}
	agentInstallationService := agentinstall.NewService(
		enrollmentService,
		agentinstall.Config{
			ListenerCACertificatePEM: listenerCACertificate,
		},
	)
	// The ingest gateway comes first because both the read side and the
	// collector status report what it knows: a Cluster the Server is refusing
	// must be able to say so on the chart and next to the collector, not only in
	// the Server's own log.
	metricsGateway, err := newMetricsGateway(cfg, logger)
	if err != nil {
		return err
	}
	if metricsGateway != nil {
		defer metricsGateway.Close()
	}
	metricsQueryService, err := newMetricsQueryService(
		cfg,
		rbacService,
		store.NewMetricsScopeStore(database),
		metricsGateway,
		logger,
	)
	if err != nil {
		return err
	}
	// The Project's saved expressions. Nil for the same reason the query
	// service is: without metrics storage there is nothing for a saved
	// expression to run against.
	var metricsSavedQueryService *metricslibrary.Service
	if metricsQueryService != nil {
		metricsSavedQueryService, err = metricslibrary.NewService(
			store.NewMetricsSavedQueryStore(database),
			metricslibrary.RBACCuration{Service: rbacService},
		)
		if err != nil {
			return err
		}
	}
	customApplicationService, err := customapplications.NewService(
		store.NewCustomApplicationStore(database),
	)
	if err != nil {
		return err
	}
	agentConnectionStore := store.NewAgentConnectionStore(database)
	// A typed nil pointer in an interface is not nil, and the connection manager
	// reads a nil sink as "this Server stores no metrics", so the conversion has
	// to be explicit.
	var metricsSink agentconn.MetricsSink
	if metricsGateway != nil {
		metricsSink = metricsGateway
	}
	agentConnectionManager, err := agentconn.New(
		agentconn.Config{
			Address:                      cfg.AgentListener.Address,
			TLSCertificateFile:           cfg.AgentListener.TLS.CertificateFile,
			TLSPrivateKeyFile:            cfg.AgentListener.TLS.PrivateKeyFile,
			TLSCertificateReloader:       listenerCertificateReloader,
			ClientCACertificateFile:      cfg.AgentIdentity.CACertificateFile,
			HandshakeTimeout:             cfg.AgentListener.HandshakeTimeout,
			HeartbeatInterval:            cfg.AgentListener.HeartbeatInterval,
			HeartbeatTimeout:             cfg.AgentListener.HeartbeatTimeout,
			LastSeenWriteInterval:        cfg.AgentListener.LastSeenWriteInterval,
			OperationTimeout:             cfg.AgentListener.OperationTimeout,
			WriteTimeout:                 cfg.AgentListener.WriteTimeout,
			MaxConcurrentAgents:          cfg.AgentListener.MaxConcurrentAgents,
			MaxIncomingStreams:           cfg.AgentListener.MaxIncomingStreams,
			MaxRememberedDisconnects:     cfg.AgentListener.MaxRememberedDisconnects,
			ResourceRequestTimeout:       cfg.AgentListener.ResourceRequestTimeout,
			ConnectionDrainTimeout:       cfg.AgentListener.ConnectionDrainTimeout,
			MaxResourceBodyBytes:         cfg.AgentListener.MaxResourceBodyBytes,
			MaxResourceCacheBodyBytes:    cfg.AgentListener.MaxResourceCacheBodyBytes,
			MaxResourceStreams:           cfg.AgentListener.MaxResourceStreams,
			MaxResourceRequests:          cfg.AgentListener.MaxResourceRequests,
			MaxResourceCacheStreams:      cfg.AgentListener.MaxResourceCacheStreams,
			MaxResourceCacheRequests:     cfg.AgentListener.MaxResourceCacheRequests,
			PodLogsRequestTimeout:        cfg.AgentListener.PodLogsRequestTimeout,
			MaxPodLogBytes:               cfg.AgentListener.MaxPodLogBytes,
			MaxPodLogsStreams:            cfg.AgentListener.MaxPodLogsStreams,
			MaxPodLogsRequests:           cfg.AgentListener.MaxPodLogsRequests,
			PodExecRequestTimeout:        cfg.AgentListener.PodExecRequestTimeout,
			MaxPodExecInputBytes:         cfg.AgentListener.MaxPodExecInputBytes,
			MaxPodExecOutputBytes:        cfg.AgentListener.MaxPodExecOutputBytes,
			MaxPodExecStreams:            cfg.AgentListener.MaxPodExecStreams,
			MaxPodExecRequests:           cfg.AgentListener.MaxPodExecRequests,
			PodPortForwardRequestTimeout: cfg.PodAccess.SessionTTL,
			MaxPodPortForwardClientBytes: cfg.PodAccess.MaxClientBytes,
			MaxPodPortForwardPodBytes:    cfg.PodAccess.MaxPodBytes,
			MaxPodPortForwardStreams:     cfg.PodAccess.MaxConnectionsPerAgent,
			MaxPodPortForwardRequests:    cfg.PodAccess.MaxConnections,
			ResourceWatchRequestTimeout:  cfg.AgentListener.ResourceWatchRequestTimeout,
			MaxResourceWatchStreams:      cfg.AgentListener.MaxResourceWatchStreams,
			MaxResourceWatchRequests:     cfg.AgentListener.MaxResourceWatchRequests,
			HelmRequestTimeout:           cfg.AgentListener.HelmRequestTimeout,
			MaxHelmStreams:               cfg.AgentListener.MaxHelmStreams,
			MaxHelmRequests:              cfg.AgentListener.MaxHelmRequests,
			MetricsIngestTimeout:         cfg.Observability.Metrics.IngestSessionTimeout,
			MaxMetricsBatchBytes:         cfg.Observability.Metrics.MaxBatchBytes,
			MaxMetricsIngestStreams:      cfg.Observability.Metrics.MaxIngestStreams,
			MetricsSink:                  metricsSink,
		},
		logger,
		agentConnectionStore,
		enrollment.NewCertificateRenewalService(
			agentConnectionStore,
			certificateSigner,
		),
	)
	if err != nil {
		return err
	}
	metricsCollectorService, err := newMetricsCollectorService(
		cfg,
		agentConnectionManager,
		platformCollectorSettings{service: platformSettingsService},
		metricsGateway,
	)
	if err != nil {
		return err
	}
	// The chart catalogue and the release lifecycle. It needs the connection
	// manager because a release change is executed by the Cluster's Agent, and
	// the store because the repositories a chart may come from are platform
	// configuration rather than something a request may name.
	helmService, err := helm.NewService(
		store.NewHelmRepositoryStore(database),
		agentConnectionManager,
		helm.Options{
			UserAgent:      "yce-server/" + buildinfo.Version(),
			CacheDirectory: cfg.Helm.Cache.Directory,
			MaxCacheBytes:  int64(cfg.Helm.Cache.MaxBytes),
			IndexTTL:       cfg.Helm.Cache.IndexTTL,
			Logger:         logger,
		},
	)
	if err != nil {
		return err
	}
	// A stop that was not a clean one leaves residue behind: cached files for
	// repositories that have since been deleted, chart writes killed between
	// their temporary file and the rename, and a cache over whatever size bound
	// is configured now. Reconciling once at startup is where that is noticed;
	// it costs one walk of the cache directory and never blocks the boot.
	if err := helmService.PruneCache(ctx); err != nil {
		logger.Warn("could not prune the Helm chart cache", "error", err.Error())
	}
	agentManagementService := agentmanagement.NewService(
		store.NewAgentManagementStore(database),
		agentConnectionManager,
	)
	agentStatusStore := store.NewAgentStatusStore(database)
	agentStatusService := agentstatus.NewService(
		agentStatusStore,
		agentConnectionManager,
		agentConnectionManager,
		cfg.AgentPKI.Monitor.WarnBefore,
	)
	kubernetesResourceService := kubernetesresource.NewService(
		agentConnectionManager,
		kubernetesresource.Config{
			MaxBufferedResponseBytes: int64(
				cfg.AgentListener.MaxBufferedResourceBytes,
			),
		},
	)
	clusterOverviewService := clusteroverview.NewService(
		kubernetesResourceService,
	)
	podLogsService := podlogs.NewService(
		agentConnectionManager,
		podlogs.Config{MaxBytes: cfg.AgentListener.MaxPodLogBytes},
	)
	podExecService := podexec.NewService(
		agentConnectionManager,
		podexec.NewPostgresRecordingStore(database),
		podexec.Config{
			SessionTTL:     cfg.AgentListener.PodExecSessionTTL,
			MaxPending:     cfg.AgentListener.MaxPendingPodExecSessions,
			MaxInputBytes:  cfg.AgentListener.MaxPodExecInputBytes,
			MaxOutputBytes: cfg.AgentListener.MaxPodExecOutputBytes,
		},
	)
	clusterTerminalService := clusterterminal.NewService(
		agentConnectionManager,
		podExecService,
		clusterterminal.Config{
			CommandMaxOutputBytes: min(
				uint64(cfg.AIOps.ToolResult.ThresholdChars*4),
				cfg.AgentListener.MaxPodExecOutputBytes,
			),
			ResolveRuntime: func(ctx context.Context, clusterID string) (clusterterminal.RuntimeConfig, error) {
				settings, _, err := platformSettingsService.Get(ctx)
				if err != nil {
					return clusterterminal.RuntimeConfig{}, err
				}
				clusterScope, err := rbacService.ResolveClusterScope(ctx, clusterID)
				if err != nil {
					return clusterterminal.RuntimeConfig{}, err
				}
				return clusterterminal.RuntimeConfig{
					Workload:  settings.Workload(platformsettings.WorkloadClusterTerminal),
					Namespace: clusterScope.AgentNamespace, TTL: settings.ClusterTerminalSessionTTL,
				}, nil
			},
		},
	)
	podPortForwardService := podportforward.NewService(agentConnectionManager)
	var podAccessService *podaccess.Service
	if cfg.PodAccess.Enabled {
		podAccessService, err = podaccess.NewService(
			runContext,
			logger,
			authenticationService,
			rbacService,
			auditService,
			podPortForwardService,
			podaccess.Config{
				Enabled:                  true,
				ExternalURL:              cfg.PodAccess.ExternalURL,
				ActivationTTL:            cfg.PodAccess.ActivationTTL,
				MaxSessionTTL:            cfg.PodAccess.SessionTTL,
				RevalidateInterval:       cfg.PodAccess.RevalidateInterval,
				OperationTimeout:         cfg.Auth.OperationTimeout,
				IdleConnectionTimeout:    cfg.PodAccess.IdleTimeout,
				MaxPending:               cfg.PodAccess.MaxPendingSessions,
				MaxActive:                cfg.PodAccess.MaxActiveSessions,
				MaxConnections:           cfg.PodAccess.MaxConnections,
				MaxConnectionsPerSession: cfg.PodAccess.MaxConnectionsPerSession,
				MaxClientBytes:           cfg.PodAccess.MaxClientBytes,
				MaxPodBytes:              cfg.PodAccess.MaxPodBytes,
			},
		)
		if err != nil {
			return fmt.Errorf("configure Pod Access service: %w", err)
		}
	}
	resourceWatchService := resourcewatch.NewService(agentConnectionManager)
	aiManifestService := kubernetesmanifest.NewService(kubernetesmanifest.Config{
		MaxDocuments: maxManifestDocuments,
		FieldManager: "yce-manifest",
	})

	// AIOps reads a Cluster through the same services every other application
	// uses, which is what keeps it inside the Agent transport, the response
	// bounds and the permission model rather than beside them. The catalogue is
	// assembled here because this is where those services exist; the runtime
	// only ever sees tool names, schemas and required permissions.
	aiToolCatalogue := aitools.New(aitools.Dependencies{
		Resources: kubernetesResourceService,
		Overview:  clusterOverviewService,
		Describe: kubernetesdescribe.NewService(
			kubernetesResourceService,
			resourceWatchService,
			kubernetesdescribe.Config{},
		),
		Logs: podLogsService,
		// The first write tools reuse the same workload mutation service as the
		// Container Service. DryRun, confirmation and Agent idempotency therefore
		// remain properties of one path rather than AIOps-specific conventions.
		Workloads: kubernetesResourceService,
		Revisions: kubernetesResourceService,
		// Helm releases come from the same service, through its Secret-aware
		// read path. The tools it backs are read-only and return no values —
		// see aitools/helm_reads.go — but they still answer to
		// `cluster.secret.read`, because that is what the storage is.
		Helm: kubernetesResourceService,
		// Release changes go through the same service the Helm application
		// uses, so the Server still fetches the chart from the curated
		// catalogue and the target Cluster's Agent still renders and applies it
		// with Helm's own engine. AIOps opens no second write path; what the
		// catalogue adds is who may ask, and the permission stack the tools
		// resolve is the one the Console's release routes require.
		HelmWrites: helmService,
		// The chart catalogue is platform configuration rather than Cluster
		// content, and its permission has a global scope floor — so it travels
		// with its own resolver instead of riding on the Cluster one.
		Charts:            helmService,
		GlobalPermissions: rbacService,
		Scopes:            rbacService,
		Manifests:         aiManifestService,
		ManifestAccess: func(grant kubernetesresource.ManifestGrant) kubernetesmanifest.ResourceAccess {
			return kubernetesresource.NewManifestAccess(kubernetesResourceService, grant)
		},
		Terminal:    clusterTerminalService,
		Permissions: rbacService,
		// A deployment without multi-Cluster metrics has no metrics service at
		// all. Leaving the field nil removes those tools from the catalogue,
		// rather than advertising a tool that fails on every call.
		Metrics: optionalMetricsReader(metricsQueryService),
		// Change correlation reads the deployment audit trail through its
		// visibility-aware service. The tool still declares audit.read and the
		// service independently confines the result to the caller's bindings.
		Changes: auditService,
	}, aitools.Config{
		ResultThresholdRunes: cfg.AIOps.ToolResult.ThresholdChars,
		ResultHeadRunes:      cfg.AIOps.ToolResult.HeadChars,
		ResultTailRunes:      cfg.AIOps.ToolResult.TailChars,
		MaxManifestDocuments: maxManifestDocuments,
		TerminalRevalidate:   cfg.PodAccess.RevalidateInterval,
	})
	aiRuntimeService := airuntime.New(
		runContext,
		aiSessionService,
		aiModelSettingsService,
		rbacService,
		store.NewAIRuntimeStore(database),
		airuntime.Config{
			TurnTimeout:          cfg.AIOps.TurnTimeout,
			MaxSteps:             cfg.AIOps.MaxSteps,
			MaxToolCalls:         cfg.AIOps.MaxToolCalls,
			MaxParallelToolCalls: cfg.AIOps.MaxParallelToolCalls,
			RepeatedCallLimit:    cfg.AIOps.RepeatedCallLimit,
			ApprovalTimeout:      cfg.AIOps.ApprovalTimeout,
			TitleTimeout:         cfg.AIOps.TitleTimeout,
			ModelRetry: airuntime.RetryConfig{
				MaxRetries:   cfg.AIOps.ModelRetry.MaxRetries,
				InitialDelay: cfg.AIOps.ModelRetry.InitialDelay,
				MaxDelay:     cfg.AIOps.ModelRetry.MaxDelay,
				JitterRatio:  cfg.AIOps.ModelRetry.JitterRatio,
			},
			Compaction: airuntime.CompactionConfig{
				ThresholdRatio:     cfg.AIOps.Compaction.ThresholdRatio,
				RetainRatio:        cfg.AIOps.Compaction.RetainRatio,
				MaxSummaryTokens:   cfg.AIOps.Compaction.MaxSummaryTokens,
				Retries:            cfg.AIOps.Compaction.Retries,
				MaxOverflowRetries: cfg.AIOps.Compaction.MaxOverflowRetries,
			},
			Subtask: airuntime.SubtaskConfig{
				MaxParallel:  cfg.AIOps.Subtask.MaxParallel,
				MaxSteps:     cfg.AIOps.Subtask.MaxSteps,
				MaxToolCalls: cfg.AIOps.Subtask.MaxToolCalls,
				Timeout:      cfg.AIOps.Subtask.Timeout,
			},
			Tools: aiToolCatalogue,
			Audit: auditService,
			// Playbooks ship with the Server and carry no authority of their
			// own: a skill can only tell the model which of the tools above to
			// reach for and in what order. A library a session could write into
			// would be the prompt injection the rest of Phase 4 refuses.
			Skills: aiskills.New(),
		},
	)
	resourceManagementService := resourcemanagement.NewService(
		store.NewResourceManagementStore(database),
		rbacService,
	)
	// The authority is what stops `rbac.manage` from being a way to grant
	// yourself every other permission, so it is supplied at construction and
	// role management refuses to write without it.
	accessManagementService := accessmanagement.NewService(
		store.NewAccessManagementStore(database),
		accessmanagement.Config{
			MaxConcurrentPasswordHashes: cfg.Auth.MaxConcurrentPasswordChecks,
		},
	).WithPermissionAuthority(rbacService)
	defaultEndpointProfileID, readyEndpointProfiles, err := platformSettingsService.ListReadyProfiles(ctx)
	if err != nil {
		return fmt.Errorf("resolve default Agent endpoint: %w", err)
	}
	var defaultRegistrationURL string
	for _, profile := range readyEndpointProfiles {
		if profile.ID == defaultEndpointProfileID {
			defaultRegistrationURL = profile.RegistrationURL
			break
		}
	}
	if defaultRegistrationURL == "" {
		return fmt.Errorf("resolve default Agent endpoint: default profile is not ready")
	}
	handler := httpapi.New(
		logger,
		httpapi.Dependencies{
			ReadinessCheck:            database.Ping,
			AuthService:               authenticationService,
			AuditService:              auditService,
			RBACService:               rbacService,
			EnrollmentService:         enrollmentService,
			AgentInstallationService:  agentInstallationService,
			AgentManagementService:    agentManagementService,
			AgentStatusService:        agentStatusService,
			ClusterOverviewService:    clusterOverviewService,
			MetricsCollectorService:   metricsCollectorService,
			MetricsQueryService:       metricsQueryService,
			MetricsSavedQueryService:  metricsSavedQueryService,
			CustomApplicationService:  customApplicationService,
			KubernetesResourceService: kubernetesResourceService,
			HelmService:               helmService,
			PodLogsService:            podLogsService,
			PodExecService:            podExecService,
			ClusterTerminalService:    clusterTerminalService,
			PodAccessService:          podAccessService,
			ResourceWatchService:      resourceWatchService,
			ResourceManagementService: resourceManagementService,
			AccessManagementService:   accessManagementService,
			PlatformSettingsService:   platformSettingsService,
			AIModelSettingsService:    aiModelSettingsService,
			AIRuntimeService:          aiRuntimeService,
			AISessionService:          aiSessionService,
		},
		httpapi.Config{
			ConsoleDirectory: cfg.HTTP.ConsoleDirectory,
			Authentication: httpapi.AuthenticationConfig{
				OperationTimeout:      cfg.Auth.OperationTimeout,
				LoginRateLimitWindow:  cfg.Auth.LoginRateLimit.Window,
				MaxAttemptsPerAccount: cfg.Auth.LoginRateLimit.MaxAttemptsPerAccount,
				MaxAttemptsPerSource:  cfg.Auth.LoginRateLimit.MaxAttemptsPerSource,
			},
			AgentEnrollment: httpapi.AgentEnrollmentHTTPConfig{
				OperationTimeout:     cfg.AgentEnrollment.OperationTimeout,
				RateLimitWindow:      cfg.AgentEnrollment.RateLimit.Window,
				MaxAttemptsPerSource: cfg.AgentEnrollment.RateLimit.MaxAttemptsPerSource,
			},
			ClusterTerminal: httpapi.ClusterTerminalHTTPConfig{
				CreationTimeout: cfg.AgentListener.ResourceRequestTimeout,
			},
			PodLogs: httpapi.PodLogsHTTPConfig{
				SnapshotTimeout:       cfg.Auth.OperationTimeout,
				MaximumFollowDuration: cfg.AgentListener.PodLogsRequestTimeout,
				WriteTimeout:          cfg.AgentListener.WriteTimeout,
			},
			PodExec: httpapi.PodExecHTTPConfig{
				MaximumDuration: cfg.AgentListener.PodExecRequestTimeout,
				WriteTimeout:    cfg.AgentListener.WriteTimeout,
				PublicHTTPURL:   defaultRegistrationURL,
			},
			KubernetesEvents: httpapi.KubernetesEventsHTTPConfig{
				SnapshotTimeout:       cfg.Auth.OperationTimeout,
				MaximumFollowDuration: cfg.AgentListener.ResourceWatchRequestTimeout,
				WriteTimeout:          cfg.AgentListener.WriteTimeout,
			},
			// A manifest runs its documents one at a time, so it is bounded by
			// the Agent's own resource request timeout rather than by the budget
			// for a single write, and by a document count that keeps the total
			// finite.
			KubernetesManifest: httpapi.KubernetesManifestHTTPConfig{
				RequestTimeout: cfg.AgentListener.ResourceRequestTimeout,
				MaxDocuments:   maxManifestDocuments,
			},
		},
	)
	// Background tasks are tracked so that the deferred database.Close below
	// only runs once nothing can still issue queries against the pool.
	var backgroundTasks sync.WaitGroup
	backgroundTasks.Add(1)
	go func() {
		defer backgroundTasks.Done()
		monitorAgentCertificates(
			runContext,
			logger,
			agentStatusStore,
			cfg.AgentPKI.Monitor,
		)
	}()
	backgroundTasks.Add(1)
	go func() {
		defer backgroundTasks.Done()
		sweepRetainedRecords(
			runContext,
			logger,
			store.NewRetentionStore(database),
			auditStore,
			auditService,
			auditArchiver,
			cfg.Retention,
		)
	}()
	if modelEgressPublisher != nil {
		backgroundTasks.Add(1)
		go func() {
			defer backgroundTasks.Done()
			modelEgressPublisher.Run(runContext)
		}()
	}
	if auditArchiver != nil {
		backgroundTasks.Add(1)
		go func() {
			defer backgroundTasks.Done()
			auditArchiver.Run(runContext, cfg.Retention.AuditArchiveInterval)
		}()
	}
	httpServer := &http.Server{
		Addr:              cfg.HTTP.Address,
		Handler:           handler,
		ReadHeaderTimeout: cfg.HTTP.ReadHeaderTimeout,
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
		BaseContext: func(net.Listener) context.Context {
			return runContext
		},
	}
	httpTLSConfig, _, err := tlsconf.ServerTLSConfig(
		cfg.HTTP.TLS.CertificateFile,
		cfg.HTTP.TLS.PrivateKeyFile,
	)
	if err != nil {
		return fmt.Errorf("configure HTTP TLS: %w", err)
	}
	httpServer.TLSConfig = httpTLSConfig
	var podAccessServer *http.Server
	var podAccessTLSConfig *tls.Config
	if podAccessService != nil {
		podAccessTLSConfig, _, err = tlsconf.ServerTLSConfig(
			cfg.PodAccess.TLS.CertificateFile,
			cfg.PodAccess.TLS.PrivateKeyFile,
		)
		if err != nil {
			return fmt.Errorf("configure Pod Access TLS: %w", err)
		}
		podAccessServer = &http.Server{
			Addr:              cfg.PodAccess.Address,
			Handler:           podAccessService,
			ReadHeaderTimeout: cfg.PodAccess.ReadHeaderTimeout,
			IdleTimeout:       cfg.PodAccess.IdleTimeout,
			MaxHeaderBytes:    64 * 1024,
			BaseContext: func(net.Listener) context.Context {
				return runContext
			},
			TLSConfig: podAccessTLSConfig,
		}
	}

	serverErrors := make(chan error, 2)
	backgroundTasks.Add(1)
	go func() {
		defer backgroundTasks.Done()
		logger.Info(
			"HTTP server starting",
			slog.String("address", cfg.HTTP.Address),
			slog.String("scheme", "https"),
		)
		listener, err := net.Listen("tcp", cfg.HTTP.Address)
		if err != nil {
			serverErrors <- err
			return
		}
		serverErrors <- httpServer.Serve(tls.NewListener(listener, httpTLSConfig))
	}()
	if podAccessServer != nil {
		backgroundTasks.Add(1)
		go func() {
			defer backgroundTasks.Done()
			logger.Info("Pod Access server starting",
				slog.String("address", cfg.PodAccess.Address),
				slog.String("external_url", cfg.PodAccess.ExternalURL),
				slog.String("scheme", "https"),
			)
			listener, err := net.Listen("tcp", cfg.PodAccess.Address)
			if err != nil {
				serverErrors <- fmt.Errorf("listen for Pod Access: %w", err)
				return
			}
			serveErr := podAccessServer.Serve(tls.NewListener(listener, podAccessTLSConfig))
			if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				serverErrors <- fmt.Errorf("serve Pod Access HTTPS: %w", serveErr)
				return
			}
			serverErrors <- serveErr
		}()
	}
	agentErrors := make(chan error, 1)
	backgroundTasks.Add(1)
	go func() {
		defer backgroundTasks.Done()
		agentErrors <- agentConnectionManager.Run(runContext)
	}()

	var runError error
	select {
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			runError = fmt.Errorf("serve HTTP: %w", err)
		}
	case err := <-agentErrors:
		runError = err
		if err == nil {
			runError = errors.New("Agent QUIC listener stopped unexpectedly")
		}
	case <-ctx.Done():
		logger.Info("server shutdown requested")
	}

	cancelRun()
	shutdownError := shutdownHTTPServer(httpServer, cfg.ShutdownTimeout)
	if podAccessServer != nil {
		shutdownError = errors.Join(shutdownError, shutdownHTTPServer(podAccessServer, cfg.ShutdownTimeout))
	}
	aiRuntimeService.Wait()
	// Wait before returning: the deferred database.Close runs on return, and
	// Agent heartbeats or the certificate monitor may still be mid-query.
	backgroundTasks.Wait()
	if runError == nil && shutdownError == nil {
		logger.Info("server stopped")
	}
	return errors.Join(runError, shutdownError)
}

func logServerPKIExpiry(
	logger *slog.Logger,
	state store.ServerPKIState,
	warningBefore time.Duration,
) {
	now := time.Now().UTC()
	for _, item := range []struct {
		name      string
		expiresAt time.Time
	}{
		{"agent_client_ca", state.AgentClientCAExpiresAt},
		{"agent_listener_ca", state.AgentListenerCAExpiresAt},
		{"agent_listener_certificate", state.AgentListenerCertificateExpiresAt},
	} {
		remaining := item.expiresAt.Sub(now)
		if remaining <= warningBefore {
			logger.Warn(
				"Server PKI certificate is approaching expiry",
				slog.String("certificate", item.name),
				slog.Time("expires_at", item.expiresAt),
				slog.Duration("remaining", remaining),
			)
		}
	}
}

func monitorAgentCertificates(
	ctx context.Context,
	logger *slog.Logger,
	agentStore *store.AgentStatusStore,
	config AgentPKIMonitorConfig,
) {
	check := func() {
		now := time.Now().UTC()
		operationContext, cancel := context.WithTimeout(ctx, min(config.CheckInterval, time.Minute))
		defer cancel()
		certificates, err := agentStore.ListExpiringAgentCertificates(
			operationContext,
			now.Add(config.WarnBefore),
		)
		if err != nil {
			if ctx.Err() == nil {
				logger.Error("check expiring Agent certificates", slog.String("error", err.Error()))
			}
			return
		}
		for _, certificate := range certificates {
			logger.Warn(
				"Agent certificate is approaching expiry",
				slog.String("tenant_id", certificate.TenantID),
				slog.String("project_id", certificate.ProjectID),
				slog.String("cluster_id", certificate.ClusterID),
				slog.String("agent_id", certificate.AgentID),
				slog.Time("expires_at", certificate.CertificateExpiresAt),
				slog.Duration("remaining", certificate.CertificateExpiresAt.Sub(now)),
			)
		}
	}
	check()
	ticker := time.NewTicker(config.CheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}

// sweepRetainedRecords reclaims finished rows on an interval.
//
// It runs once at startup rather than waiting out the first interval: a Server
// that is restarted more often than the interval would otherwise never sweep at
// all, which is the deployment most likely to be accumulating rows.
//
// A failing sweep is logged and the loop continues. Nothing downstream depends
// on it having run -- the rows it removes are already unusable -- so a database
// that is briefly unavailable should not end the task for the process lifetime.
func sweepRetainedRecords(
	ctx context.Context,
	logger *slog.Logger,
	retentionStore *store.RetentionStore,
	auditStore *store.AuditStore,
	auditService *audit.Service,
	auditArchiver *audit.Archiver,
	config RetentionConfig,
) {
	sweep := func() {
		operationContext, cancel := context.WithTimeout(ctx, min(config.SweepInterval, time.Minute))
		defer cancel()
		result, err := retentionStore.Sweep(
			operationContext,
			store.RetentionPolicy{
				Sessions:    config.Sessions,
				Enrollments: config.Enrollments,
				Credentials: config.Credentials,
			},
			time.Now().UTC(),
		)
		if err != nil {
			if ctx.Err() == nil {
				logger.Error("sweep retained records", slog.String("error", err.Error()))
			}
			return
		}
		total := result.Sessions + result.Enrollments +
			result.EnrollmentAttempts + result.Credentials
		if total == 0 {
			return
		}
		logger.Info(
			"swept retained records",
			slog.Int64("user_sessions", result.Sessions),
			slog.Int64("enrollments", result.Enrollments),
			slog.Int64("enrollment_attempts", result.EnrollmentAttempts),
			slog.Int64("agent_credentials", result.Credentials),
		)
	}

	purgeAudit := func() {
		if auditStore == nil || auditService == nil || config.AuditMonths <= 0 {
			return
		}
		// An archive that is not running has no delivery evidence and no fresh
		// heartbeat. Retention must keep the events rather than fall back to an
		// older ordering watermark.
		if auditArchiver == nil || !auditArchiver.Enabled() {
			return
		}
		operationContext, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		healthy, err := auditArchiver.CheckIntegrity(operationContext)
		if err != nil {
			if ctx.Err() == nil {
				logger.Error("check audit archive before retention",
					slog.String("error", err.Error()))
			}
			return
		}
		if !healthy {
			return
		}
		now := time.Now().UTC()
		cutoff := audit.RetentionCutoff(now, config.AuditMonths)
		purged, err := auditStore.PurgeArchivedAuditBefore(operationContext, cutoff)
		if err != nil {
			if ctx.Err() == nil {
				logger.Error("purge archived audit events", slog.String("error", err.Error()))
			}
			return
		}
		if purged == 0 {
			return
		}
		logger.Info(
			"purged archived audit events",
			slog.Int64("events", purged),
			slog.Time("cutoff", cutoff),
		)
		detail := map[string]string{
			"count":  strconv.FormatInt(purged, 10),
			"cutoff": cutoff.Format(time.RFC3339),
			"months": strconv.Itoa(config.AuditMonths),
		}
		if err := auditService.RecordSystemEvent(operationContext, audit.SystemEventInput{
			Action:     auditaction.AuditRetentionPurge,
			TargetType: auditaction.TargetAuditArchive,
			Result:     "succeeded",
			RequestID:  "retention-" + now.Format("20060102T150405Z"),
			Detail:     detail,
		}); err != nil {
			logger.Error("record audit retention purge", slog.String("error", err.Error()))
		}
	}
	sweep()
	purgeAudit()
	ticker := time.NewTicker(config.SweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep()
			purgeAudit()
		}
	}
}

// platformCollectorSettings reads the collector's image and resource budget at
// the moment they are needed rather than at startup: they are platform
// settings, so an operator can change them and the next install must use the
// new values without a restart.
type platformCollectorSettings struct {
	service *platformsettings.Service
}

func (source platformCollectorSettings) CollectorSettings(
	ctx context.Context,
) (metricscollector.CollectorSettings, error) {
	settings, _, err := source.service.Get(ctx)
	if err != nil {
		return metricscollector.CollectorSettings{}, err
	}
	// Named fields rather than a map, because the three are not interchangeable
	// past this point: each has its own install manifest, and the install path
	// reads them by name.
	return metricscollector.CollectorSettings{
		Collector:        componentSettings(settings.Workload(platformsettings.WorkloadMetricsCollector)),
		KubeStateMetrics: componentSettings(settings.Workload(platformsettings.WorkloadKubeStateMetrics)),
		NodeExporter:     componentSettings(settings.Workload(platformsettings.WorkloadNodeExporter)),
	}, nil
}

func componentSettings(workload platformsettings.WorkloadSettings) metricscollector.ComponentSettings {
	return metricscollector.ComponentSettings{
		Image:           workload.Image,
		ImagePullPolicy: workload.ImagePullPolicy,
		CPURequest:      workload.CPURequest,
		MemoryRequest:   workload.MemoryRequest,
		CPULimit:        workload.CPULimit,
		MemoryLimit:     workload.MemoryLimit,
	}
}

// newMetricsCollectorService builds the install/uninstall path. It is nil when
// metrics are disabled, and the handler reports that plainly rather than the
// routes disappearing from a Console built against this Server.
func newMetricsCollectorService(
	cfg Config,
	agents metricscollector.AgentAccess,
	settings metricscollector.SettingsSource,
	gateway *metricsingest.Gateway,
) (*metricscollector.Service, error) {
	metrics := cfg.Observability.Metrics
	if !metrics.Enabled {
		return nil, nil
	}
	var budget metricscollector.IngestBudget
	if gateway != nil {
		budget = gateway
	}
	return metricscollector.NewService(
		metricscollector.Config{
			ScrapeInterval:     metrics.ScrapeInterval,
			BufferSize:         metrics.CollectorBufferSize,
			KubeletMetricsPort: metrics.KubeletMetricsPort,
		},
		agents,
		settings,
		budget,
	)
}

// newMetricsQueryService builds the read side. Like the sink it is nil when
// metrics are disabled, and the handler reports that plainly rather than the
// route disappearing from a Console built against this Server.
func newMetricsQueryService(
	cfg Config,
	rbacService *rbac.Service,
	clusters *store.MetricsScopeStore,
	gateway *metricsingest.Gateway,
	logger *slog.Logger,
) (*metricsquery.Service, error) {
	metrics := cfg.Observability.Metrics
	if !metrics.Enabled {
		return nil, nil
	}
	var budget metricsquery.IngestBudget
	if gateway != nil {
		budget = gateway
	}
	queryClient, err := tlsconf.HTTPClient(
		metrics.StorageQueryTimeout,
		metrics.StorageCACertificateFile,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("configure metrics storage query trust: %w", err)
	}
	return metricsquery.NewService(
		metricsquery.Config{
			QueryURL:     metrics.StorageQueryURL,
			QueryTimeout: metrics.StorageQueryTimeout,
			MaxPoints:    metrics.MaxQueryPoints,
			MaxSeries:    metrics.MaxQuerySeries,
			MaxRange:     metrics.MaxQueryRange,
			MinStep:      metrics.MinQueryStep,
			Budget:       budget,
			HTTPClient:   queryClient,
		},
		metricsquery.RBACVisibility{Service: rbacService},
		clusters,
		logger,
	)
}

// newMetricsGateway builds the ingest gateway when metrics are enabled. A nil
// gateway is a meaningful value: the Agent connection manager then never
// advertises the ingest capability, so a collecting Agent learns at handshake
// time that this Server stores no metrics.
func newMetricsGateway(
	cfg Config,
	logger *slog.Logger,
) (*metricsingest.Gateway, error) {
	metrics := cfg.Observability.Metrics
	if !metrics.Enabled {
		return nil, nil
	}
	writeClient, err := tlsconf.HTTPClient(
		metrics.StorageWriteTimeout,
		metrics.StorageCACertificateFile,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("configure metrics storage write trust: %w", err)
	}
	staleGrace := metrics.ScrapeInterval
	if staleGrace <= 0 {
		staleGrace = metricscollector.DefaultScrapeInterval
	}
	// One aligned second to start the new scrape worker plus the collector's
	// default 10s scrape timeout, with a bounded margin for queueing.
	staleGrace = min(staleGrace, 10*time.Second) + 5*time.Second
	gateway, err := metricsingest.New(
		metricsingest.Config{
			WriteURL:             metrics.StorageWriteURL,
			HTTPClient:           writeClient,
			WriteTimeout:         metrics.StorageWriteTimeout,
			MaxDecompressedBytes: metrics.MaxDecompressedBytes,
			StaleMarkerGrace:     staleGrace,
			Limits: metricsingest.Limits{
				MaxSeriesPerBatch:  metrics.MaxSeriesPerBatch,
				MaxSamplesPerBatch: metrics.MaxSamplesPerBatch,
				MaxLabelsPerSeries: metrics.MaxLabelsPerSeries,
				MaxLabelNameBytes:  metrics.MaxLabelNameBytes,
				MaxLabelValueBytes: metrics.MaxLabelValueBytes,
				MaxSampleAge:       metrics.MaxSampleAge,
				MaxSampleFuture:    metrics.MaxSampleFuture,
			},
			ClusterLimits: metricsingest.ClusterLimits{
				MaxSamplesPerSecond: metrics.MaxSamplesPerSecondPerCluster,
				SampleBurstWindow:   metrics.SampleBurstWindow,
				MaxActiveSeries:     metrics.MaxActiveSeriesPerCluster,
				ActiveSeriesWindow:  metrics.ActiveSeriesWindow,
			},
		},
		logger,
	)
	if err != nil {
		return nil, err
	}
	logger.Info(
		"metrics ingest enabled",
		slog.String("storage_write_url", metrics.StorageWriteURL),
	)
	return gateway, nil
}

func shutdownHTTPServer(server *http.Server, timeout time.Duration) error {
	shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), timeout)
	defer cancelShutdown()
	if err := server.Shutdown(shutdownContext); err != nil {
		return fmt.Errorf("gracefully shut down HTTP server: %w", err)
	}
	return nil
}

func loadAgentCertificateSigner(
	config AgentIdentityConfig,
	masterKey *secretbox.Keyring,
) (*enrollment.CertificateSigner, error) {
	certificatePath := strings.TrimSpace(config.CACertificateFile)
	privateKeyPath := strings.TrimSpace(config.CAPrivateKeyFile)
	if certificatePath == "" && privateKeyPath == "" {
		return nil, nil
	}
	certificatePEM, err := os.ReadFile(certificatePath)
	if err != nil {
		return nil, fmt.Errorf("read Agent identity CA certificate: %w", err)
	}
	privateKeyPEM, err := pki.ClientCAPrivateKeyPEM(privateKeyPath, masterKey)
	if err != nil {
		return nil, fmt.Errorf("read Agent identity CA private key: %w", err)
	}
	signer, err := enrollment.NewCertificateSigner(
		certificatePEM,
		privateKeyPEM,
		config.CertificateTTL,
	)
	if err != nil {
		return nil, fmt.Errorf("configure Agent identity certificate signer: %w", err)
	}
	return signer, nil
}

// optionalMetricsReader keeps a missing metrics service out of an interface.
//
// A typed nil pointer assigned to an interface field is not nil, and the
// catalogue tests its dependencies for absence to decide what to advertise.
// Converting here is what makes "metrics are not installed" mean "those tools
// do not exist" instead of "those tools always fail".
func optionalMetricsReader(service *metricsquery.Service) aitools.MetricsReader {
	if service == nil {
		return nil
	}
	return service
}
