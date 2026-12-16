package egresssync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"time"

	"yce/pkg/shared/modelegress"
)

const (
	policyAPITimeout = 10 * time.Second
	maxDNSBackoff    = 10 * time.Minute
	maxPolicyBackoff = 30 * time.Second
	minPollInterval  = 10 * time.Millisecond
	maxPollInterval  = 500 * time.Millisecond
)

// Resolver matches *net.Resolver.LookupNetIP and is an interface so tests can
// exercise rotation, timeout, cancellation and failures without touching DNS.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

type Controller struct {
	config        Config
	resolver      Resolver
	reconciler    *Reconciler
	addressPolicy *AddressPolicy
	logger        *slog.Logger
	now           func() time.Time
	pollInterval  time.Duration

	activeHost    string
	activePort    int
	addresses     []netip.Addr
	lastSuccess   time.Time
	nextResolve   time.Time
	resolveErrors int

	hasApplied        bool
	appliedKey        string
	nextVerify        time.Time
	policyErrors      int
	nextPolicyAttempt time.Time
	statusErrors      int
	nextStatusRefresh time.Time

	lastTargetNotice string
	lastLoggedAddrs  string
}

// NewController validates the address policy and builds the synchronizer.
func NewController(
	config Config,
	resolver Resolver,
	reconciler *Reconciler,
	logger *slog.Logger,
) (*Controller, error) {
	if resolver == nil || reconciler == nil {
		return nil, errors.New("model egress controller requires a resolver and policy reconciler")
	}
	if logger == nil {
		logger = slog.Default()
	}
	addressPolicy, err := NewAddressPolicy(config.AllowedPrivateCIDRs)
	if err != nil {
		return nil, err
	}
	poll := min(maxPollInterval, config.ResolveInterval/2)
	if poll < minPollInterval {
		poll = minPollInterval
	}
	return &Controller{
		config:        config,
		resolver:      resolver,
		reconciler:    reconciler,
		addressPolicy: addressPolicy,
		logger:        logger,
		now:           time.Now,
		pollInterval:  poll,
	}, nil
}

// Run reconciles immediately at startup and then on the bounded polling
// cadence until the context is cancelled. Only one Step runs at a time, so a
// slow DNS lookup or stale response cannot overwrite a newer target.
func (controller *Controller) Run(ctx context.Context) {
	if err := controller.Step(ctx); err != nil && ctx.Err() == nil {
		controller.logger.Warn(
			"model egress synchronizer step failed",
			slog.String("error", err.Error()),
		)
	}
	ticker := time.NewTicker(controller.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := controller.Step(ctx); err != nil && ctx.Err() == nil {
				controller.logger.Warn(
					"model egress synchronizer step failed",
					slog.String("error", err.Error()),
				)
			}
		}
	}
}

// Step performs one bounded reconcile iteration: read and validate the shared
// target, resolve when due, and update the dedicated policy when the desired
// state changed or the periodic verification is due.
func (controller *Controller) Step(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	now := controller.now().UTC()
	target, valid, reason := controller.readTarget(now)
	controller.noteTargetReason(reason)

	if valid && target.Host != controller.activeHost ||
		valid && target.Port != controller.activePort {
		// A target switch must not carry previous host addresses or stale DNS
		// state into the new authorization.
		controller.activeHost = target.Host
		controller.activePort = target.Port
		controller.addresses = nil
		controller.lastSuccess = time.Time{}
		controller.nextResolve = time.Time{}
		controller.resolveErrors = 0
		controller.lastLoggedAddrs = ""
	}
	if !valid {
		if controller.activeHost != "" {
			controller.activeHost = ""
			controller.activePort = 0
			controller.addresses = nil
			controller.lastSuccess = time.Time{}
			controller.nextResolve = time.Time{}
			controller.resolveErrors = 0
			controller.lastLoggedAddrs = ""
		}
	} else if controller.activeHost != target.Host || controller.activePort != target.Port {
		controller.activeHost = target.Host
		controller.activePort = target.Port
	}

	if controller.activeHost != "" {
		if controller.nextResolve.IsZero() || !now.Before(controller.nextResolve) {
			if err := controller.resolve(ctx, now); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				// resolution errors are logged and bounded by stale expiry.
			}
			// The target may have changed or expired while DNS was in flight.
			// Re-read before using any newly resolved result; the next Step
			// applies the new target instead of letting an older lookup win.
			latest, latestValid, latestReason := controller.readTarget(controller.now().UTC())
			controller.noteTargetReason(latestReason)
			if latestValid != valid || (latestValid && (latest.Host != target.Host || latest.Port != target.Port)) {
				return nil
			}
		}
	}

	if controller.activeHost != "" && len(controller.addresses) > 0 &&
		!controller.lastSuccess.IsZero() &&
		now.Sub(controller.lastSuccess) > controller.config.MaxStale {
		controller.logger.Warn(
			"revoking stale model egress addresses after resolution failure window",
			slog.String("target_host", controller.activeHost),
			slog.Int("target_port", controller.activePort),
		)
		controller.addresses = nil
	}

	desiredKey := controller.desiredKey()
	needsApply := !controller.hasApplied ||
		desiredKey != controller.appliedKey ||
		controller.policyErrors > 0 ||
		controller.nextVerify.IsZero() ||
		!now.Before(controller.nextVerify)
	if needsApply {
		if !controller.nextPolicyAttempt.IsZero() && now.Before(controller.nextPolicyAttempt) {
			return nil
		}
		if err := controller.reconcilePolicy(ctx, now, desiredKey); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Failures are logged with backoff inside reconcilePolicy; the loop
			// continues so a later Step recovers without exiting the process.
		}
		return nil
	}
	// A running synchronizer keeps its acknowledgement fresh even when the DNS
	// target and policy are unchanged, without writing the NetworkPolicy again.
	if desiredKey != "clear" && controller.appliedKey == desiredKey &&
		(controller.nextStatusRefresh.IsZero() || !now.Before(controller.nextStatusRefresh)) {
		if err := controller.writeStatus(now); err != nil {
			controller.statusErrors++
			backoff := nextBackoff(500*time.Millisecond, controller.statusErrors, maxPolicyBackoff)
			controller.nextStatusRefresh = now.Add(backoff)
			controller.logger.Warn(
				"model egress status refresh failed; Server dynamic requests stay fail-closed once the previous acknowledgement expires",
				slog.String("error", err.Error()),
			)
		} else {
			controller.statusErrors = 0
			controller.nextStatusRefresh = now.Add(modelegress.StatusRefreshInterval)
		}
	}
	return nil
}

func (controller *Controller) readTarget(now time.Time) (modelegress.Target, bool, string) {
	target, err := modelegress.ReadTarget(controller.config.TargetFile)
	if err != nil {
		if os.IsNotExist(err) {
			return modelegress.Target{}, false, ""
		}
		return modelegress.Target{}, false, "model egress target file is unreadable or invalid"
	}
	if target.IsEmpty() {
		return modelegress.Target{}, false, ""
	}
	if target.Expired(now) {
		return modelegress.Target{}, false, "model egress target has expired"
	}
	host, err := modelegress.CanonicalHost(target.Host)
	if err != nil {
		return modelegress.Target{}, false, "model egress target host is invalid"
	}
	if _, approved := controller.config.ApprovedHosts[host]; !approved {
		return modelegress.Target{}, false, "model egress target host is not approved by this deployment"
	}
	if _, allowed := controller.config.AllowedPorts[target.Port]; !allowed {
		return modelegress.Target{}, false, "model egress target port is not approved by this deployment"
	}
	target.Host = host
	return target, true, ""
}

func (controller *Controller) noteTargetReason(reason string) {
	if reason == controller.lastTargetNotice {
		return
	}
	controller.lastTargetNotice = reason
	if reason == "" {
		return
	}
	controller.logger.Warn("model egress dynamic authorization is not active",
		slog.String("reason", reason))
}

func (controller *Controller) resolve(ctx context.Context, now time.Time) error {
	host := controller.activeHost
	port := controller.activePort
	resolveCtx, cancel := context.WithTimeout(ctx, controller.config.ResolveTimeout)
	rawAddresses, err := controller.resolver.LookupNetIP(resolveCtx, "ip", host)
	cancel()
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ctx.Err()
		}
		controller.resolveErrors++
		backoff := nextBackoff(controller.config.ResolveInterval, controller.resolveErrors, maxDNSBackoff)
		controller.nextResolve = now.Add(backoff)
		if len(controller.addresses) == 0 {
			controller.logger.Warn(
				"could not resolve approved model egress host; no new authorization granted",
				slog.String("target_host", host),
				slog.Int("target_port", port),
				slog.String("error", err.Error()),
			)
		} else {
			controller.logger.Warn(
				"could not resolve approved model egress host; retaining previous addresses only until the stale deadline",
				slog.String("target_host", host),
				slog.Int("target_port", port),
				slog.Duration("stale_deadline", controller.config.MaxStale),
				slog.String("error", err.Error()),
			)
		}
		return err
	}
	filtered, filterErr := controller.addressPolicy.FilterAndSort(rawAddresses, controller.config.MaxAddresses)
	if filterErr != nil {
		controller.resolveErrors++
		backoff := nextBackoff(controller.config.ResolveInterval, controller.resolveErrors, maxDNSBackoff)
		controller.nextResolve = now.Add(backoff)
		controller.logger.Warn(
			"resolved model egress addresses failed policy validation; no new authorization granted",
			slog.String("target_host", host),
			slog.Int("target_port", port),
			slog.String("error", filterErr.Error()),
		)
		return filterErr
	}
	controller.resolveErrors = 0
	controller.addresses = filtered
	controller.lastSuccess = now
	controller.nextResolve = now.Add(controller.config.ResolveInterval)
	addressText := addressList(filtered)
	if addressText != controller.lastLoggedAddrs {
		controller.lastLoggedAddrs = addressText
		controller.logger.Info(
			"resolved approved model egress target",
			slog.String("target_host", host),
			slog.Int("target_port", port),
			slog.String("addresses", addressText),
		)
	}
	return nil
}

func (controller *Controller) desiredKey() string {
	if controller.activeHost == "" || len(controller.addresses) == 0 {
		return "clear"
	}
	return fmt.Sprintf("%s|%d|%s", controller.activeHost, controller.activePort, addressList(controller.addresses))
}

func (controller *Controller) reconcilePolicy(ctx context.Context, now time.Time, desiredKey string) error {
	apiCtx, cancel := context.WithTimeout(ctx, policyAPITimeout)
	defer cancel()
	var (
		changed bool
		err     error
	)
	if desiredKey == "clear" {
		changed, err = controller.reconciler.Apply(apiCtx, "", 443, nil)
	} else {
		changed, err = controller.reconciler.Apply(
			apiCtx, controller.activeHost, controller.activePort, controller.addresses,
		)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		controller.policyErrors++
		backoff := nextBackoff(500*time.Millisecond, controller.policyErrors, maxPolicyBackoff)
		controller.nextPolicyAttempt = now.Add(backoff)
		controller.logger.Warn(
			"model egress policy synchronization failed; Kubernetes NetworkPolicy remains the hard boundary",
			slog.String("policy_namespace", controller.config.PolicyNamespace),
			slog.String("policy_name", controller.config.PolicyName),
			slog.String("error", err.Error()),
		)
		return err
	}
	if controller.policyErrors > 0 {
		controller.logger.Info(
			"model egress policy synchronization recovered",
			slog.String("policy_namespace", controller.config.PolicyNamespace),
			slog.String("policy_name", controller.config.PolicyName),
		)
	}
	if err := controller.writeStatus(now); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		controller.policyErrors++
		backoff := nextBackoff(500*time.Millisecond, controller.policyErrors, maxPolicyBackoff)
		controller.nextPolicyAttempt = now.Add(backoff)
		controller.logger.Warn(
			"model egress status publication failed; Server dynamic requests stay fail-closed until it recovers",
			slog.String("error", err.Error()),
		)
		return err
	}
	if changed {
		controller.logger.Info(
			"model egress policy converged",
			slog.String("policy_namespace", controller.config.PolicyNamespace),
			slog.String("policy_name", controller.config.PolicyName),
			slog.String("desired_state", desiredKey),
		)
	}
	controller.policyErrors = 0
	controller.statusErrors = 0
	controller.hasApplied = true
	controller.appliedKey = desiredKey
	controller.nextPolicyAttempt = time.Time{}
	controller.nextVerify = now.Add(controller.config.ResolveInterval)
	controller.nextStatusRefresh = now.Add(modelegress.StatusRefreshInterval)
	return nil
}

func nextBackoff(base time.Duration, failures int, maximum time.Duration) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	delay := base
	for index := 1; index < failures; index++ {
		if delay >= maximum/2 {
			delay = maximum
			break
		}
		delay *= 2
	}
	if delay > maximum {
		delay = maximum
	}
	return delay
}

func addressList(addresses []netip.Addr) string {
	if len(addresses) == 0 {
		return ""
	}
	parts := make([]string, 0, len(addresses))
	for _, address := range addresses {
		parts = append(parts, address.String())
	}
	return strings.Join(parts, ",")
}

func (controller *Controller) writeStatus(now time.Time) error {
	status := modelegress.Status{
		Version:   modelegress.StatusVersion,
		AppliedAt: now.UTC(),
	}
	if controller.activeHost != "" && len(controller.addresses) > 0 {
		status.Host = controller.activeHost
		status.Port = controller.activePort
		status.Addresses = make([]string, 0, len(controller.addresses))
		for _, address := range controller.addresses {
			status.Addresses = append(status.Addresses, address.String())
		}
	}
	if err := modelegress.WriteStatusAtomic(
		modelegress.StatusPathForTarget(controller.config.TargetFile), status,
	); err != nil {
		return err
	}
	return nil
}
