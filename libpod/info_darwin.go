//go:build !remote

package libpod

import (
	"go.podman.io/podman/v6/libpod/define"
)

func (r *Runtime) setPlatformHostInfo(_ *define.HostInfo) error {
	return nil
}

// getCPUUtilization returns the host CPU usage. macOS exposes it only
// through Mach host_statistics, which is not wired up yet, so it reports
// zero usage.
func getCPUUtilization() (*define.CPUUsage, error) {
	return &define.CPUUsage{}, nil
}
