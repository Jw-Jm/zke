package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"yce/pkg/egresssync"
	"yce/pkg/shared/buildinfo"
	"yce/pkg/shared/logging"
)

func main() {
	if err := run(); err != nil {
		logger := slog.New(slog.NewTextHandler(os.Stderr, nil)).With(
			slog.String("component", "yce-model-egress-sync"),
		)
		logger.Error("process exited", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func run() error {
	config, err := egresssync.LoadConfig(os.Getenv)
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	logger, err := logging.New("info", "yce-model-egress-sync")
	if err != nil {
		return fmt.Errorf("configure logging: %w", err)
	}
	restConfig, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("load in-cluster Kubernetes configuration: %w", err)
	}
	restConfig.UserAgent = "yce-model-egress-sync/" + buildinfo.Version()
	restConfig.Timeout = 10 * time.Second
	client, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("build Kubernetes client: %w", err)
	}
	store := egresssync.NewKubePolicyStore(client)
	reconciler := egresssync.NewReconciler(config, store, logger)
	controller, err := egresssync.NewController(
		config,
		net.DefaultResolver,
		reconciler,
		logger,
	)
	if err != nil {
		return fmt.Errorf("configure synchronizer: %w", err)
	}
	logger.Info(
		"model egress synchronizer started",
		slog.String("version", buildinfo.Version()),
		slog.String("policy_namespace", config.PolicyNamespace),
		slog.String("policy_name", config.PolicyName),
		slog.Int("approved_host_count", len(config.ApprovedHosts)),
		slog.Int("allowed_port_count", len(config.AllowedPorts)),
		slog.Duration("resolve_interval", config.ResolveInterval),
		slog.Duration("resolve_timeout", config.ResolveTimeout),
		slog.Duration("max_stale", config.MaxStale),
		slog.Int("max_addresses", config.MaxAddresses),
	)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	controller.Run(ctx)
	logger.Info("model egress synchronizer stopped")
	return nil
}
