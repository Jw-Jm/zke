package aimodel

import (
	"context"
	"log/slog"
	"time"

	"yce/pkg/shared/modelegress"
)

// EgressBaseURLSource is the narrow read surface the publisher is allowed to
// use. It returns only the stored BaseURL; credentials and the rest of the
// model settings never enter the target file or the synchronizer.
type EgressBaseURLSource interface {
	GetAIModelEgressBaseURL(context.Context) (string, error)
}

// ModelEgressPublisher keeps the shared target file current for the dedicated
// synchronizer container. Validity is refreshed periodically so a stopped
// Server cannot leave an old authorization alive indefinitely.
type ModelEgressPublisher struct {
	source   EgressBaseURLSource
	path     string
	logger   *slog.Logger
	validity time.Duration
	refresh  time.Duration
	now      func() time.Time
	trigger  chan struct{}
}

// NewModelEgressPublisher creates a publisher that atomically exchanges only
// the current host, port and expiry.
func NewModelEgressPublisher(
	source EgressBaseURLSource,
	path string,
	logger *slog.Logger,
) *ModelEgressPublisher {
	if logger == nil {
		logger = slog.Default()
	}
	return &ModelEgressPublisher{
		source:   source,
		path:     path,
		logger:   logger,
		validity: modelegress.TargetValidity,
		refresh:  modelegress.TargetRefreshInterval,
		now:      time.Now,
		trigger:  make(chan struct{}, 1),
	}
}

// Trigger asks the background loop to publish immediately after a settings
// update. It never blocks the HTTP request path.
func (publisher *ModelEgressPublisher) Trigger() {
	select {
	case publisher.trigger <- struct{}{}:
	default:
	}
}

// Run publishes at startup and on every trigger or refresh tick until the
// context is cancelled.
func (publisher *ModelEgressPublisher) Run(ctx context.Context) {
	publisher.publishAndLog(ctx)
	ticker := time.NewTicker(publisher.refresh)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			publisher.publishAndLog(ctx)
		case <-publisher.trigger:
			publisher.publishAndLog(ctx)
		}
	}
}

func (publisher *ModelEgressPublisher) publishAndLog(ctx context.Context) {
	if err := publisher.Publish(ctx); err != nil && ctx.Err() == nil {
		publisher.logger.Warn(
			"could not publish model egress target",
			slog.String("error", err.Error()),
		)
	}
}

// Publish reads the current stored BaseURL and atomically replaces the target
// file. A malformed or empty BaseURL writes an explicit cleared target so the
// dynamic policy converges to default deny rather than keeping old addresses.
func (publisher *ModelEgressPublisher) Publish(ctx context.Context) error {
	baseURL, err := publisher.source.GetAIModelEgressBaseURL(ctx)
	if err != nil {
		// Leave the previous target to expire instead of guessing; the Server
		// refreshes before expiry, so a database outage fails closed.
		return err
	}
	now := publisher.now().UTC()
	target, parseErr := modelegress.TargetFromBaseURL(baseURL, now, publisher.validity)
	if writeErr := modelegress.WriteTargetAtomic(publisher.path, target); writeErr != nil {
		return writeErr
	}
	if parseErr != nil {
		return parseErr
	}
	return nil
}
