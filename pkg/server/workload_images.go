package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/togettoyou/zke/pkg/server/platformsettings"
	"github.com/togettoyou/zke/pkg/server/store"
)

// workloadImageStore is the two operations startup needs: replace the known
// historical default, or count it when no replacement was configured. Keeping
// it narrow makes the startup decision testable without a database.
type workloadImageStore interface {
	ReplaceWorkloadImage(context.Context, store.ReplaceWorkloadImageParams) (int64, error)
	CountWorkloadImage(context.Context, []string, string) (int64, error)
}

var platformAgentImageComponents = []string{
	platformsettings.WorkloadAgent,
	platformsettings.WorkloadClusterTerminal,
}

// reconcilePlatformWorkloadImages moves the built-in workload rows off the
// public default image that the foundation migration seeded, and refuses to
// start while one remains and no replacement was configured.
//
// It is idempotent: once the rows carry the deployment image or an operator's
// own choice, there is nothing left matching the historical value. A database
// that already uses custom images needs no new configuration.
func reconcilePlatformWorkloadImages(
	ctx context.Context,
	settingsStore workloadImageStore,
	configuredAgentImage string,
	now time.Time,
) (int64, error) {
	configuredAgentImage = strings.TrimSpace(configuredAgentImage)
	if configuredAgentImage == "" {
		remaining, err := settingsStore.CountWorkloadImage(
			ctx,
			platformAgentImageComponents,
			platformsettings.HistoricalDefaultAgentImage,
		)
		if err != nil {
			return 0, fmt.Errorf("count platform workloads on the historical default image: %w", err)
		}
		if remaining > 0 {
			return 0, fmt.Errorf(
				"workload_images.agent is required: %d built-in workload setting(s) still use the historical public default image %q; set workload_images.agent or ZKE_WORKLOAD_IMAGES_AGENT to the Agent and Cluster Terminal image this deployment provides",
				remaining,
				platformsettings.HistoricalDefaultAgentImage,
			)
		}
		return 0, nil
	}
	replaced, err := settingsStore.ReplaceWorkloadImage(ctx, store.ReplaceWorkloadImageParams{
		Components: platformAgentImageComponents,
		FromImage:  platformsettings.HistoricalDefaultAgentImage,
		ToImage:    configuredAgentImage,
		Now:        now,
	})
	if err != nil {
		return 0, fmt.Errorf("replace the historical default Agent workload image: %w", err)
	}
	return replaced, nil
}
