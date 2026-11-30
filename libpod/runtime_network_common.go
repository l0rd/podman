//go:build !remote && (linux || freebsd)

package libpod

import (
	"go.podman.io/common/libnetwork/network"
	nettypes "go.podman.io/common/libnetwork/types"
)

// networkBackend returns the network backend configured for this runtime.
func (r *Runtime) networkBackend() (nettypes.NetworkBackend, nettypes.ContainerNetwork, error) {
	return network.NetworkBackend(r.store, r.config, r.syslog)
}
