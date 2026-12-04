//go:build !remote

package libpod

import (
	"go.podman.io/common/libnetwork/network"
	nettypes "go.podman.io/common/libnetwork/types"
)

// networkBackend returns the network backend for darwin. Each network is a
// user-space switch, krun-net, that the microVMs of its containers connect to.
func (r *Runtime) networkBackend() (nettypes.NetworkBackend, nettypes.ContainerNetwork, error) {
	return network.NetworkBackend(r.store, r.config, r.syslog)
}
