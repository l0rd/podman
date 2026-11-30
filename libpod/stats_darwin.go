//go:build !remote

package libpod

import (
	"fmt"

	"go.podman.io/podman/v6/libpod/define"
)

// getPlatformContainerStats gets the platform-specific running stats for a
// given container. On darwin the stats live in the guest's cgroups, which the
// guest agent does not report yet.
func (c *Container) getPlatformContainerStats(_ *define.ContainerStats, _ *define.ContainerStats) error {
	return fmt.Errorf("container stats on darwin: %w", define.ErrNotImplemented)
}

func getOnlineCPUs(container *Container) (int, error) {
	return -1, fmt.Errorf("online CPUs of container %s: %w", container.ID(), define.ErrNotImplemented)
}
