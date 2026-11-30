//go:build !remote

package libpod

import (
	"fmt"

	nettypes "go.podman.io/common/libnetwork/types"
	"go.podman.io/podman/v6/libpod/define"
)

// gvproxyBackend names the darwin network backend. Containers run in their
// own microVM and reach the network through gvisor-tap-vsock.
const gvproxyBackend nettypes.NetworkBackend = "gvproxy"

// networkBackend returns the network backend for darwin. Networking is not
// implemented yet: listing works and returns no networks, everything that
// would create or attach a network fails with ErrNotImplemented.
func (r *Runtime) networkBackend() (nettypes.NetworkBackend, nettypes.ContainerNetwork, error) {
	return gvproxyBackend, &darwinNetwork{}, nil
}

type darwinNetwork struct{}

var errDarwinNetwork = fmt.Errorf("networking on darwin: %w", define.ErrNotImplemented)

func (n *darwinNetwork) NetworkCreate(nettypes.Network, *nettypes.NetworkCreateOptions) (nettypes.Network, error) {
	return nettypes.Network{}, errDarwinNetwork
}

func (n *darwinNetwork) NetworkUpdate(string, nettypes.NetworkUpdateOptions) error {
	return errDarwinNetwork
}

func (n *darwinNetwork) NetworkRemove(string) error {
	return errDarwinNetwork
}

func (n *darwinNetwork) NetworkList(...nettypes.FilterFunc) ([]nettypes.Network, error) {
	return nil, nil
}

func (n *darwinNetwork) NetworkInspect(nameOrID string) (nettypes.Network, error) {
	return nettypes.Network{}, fmt.Errorf("unable to find network with name or ID %s: %w", nameOrID, define.ErrNoSuchNetwork)
}

func (n *darwinNetwork) Setup(string, nettypes.SetupOptions) (map[string]nettypes.StatusBlock, error) {
	return nil, errDarwinNetwork
}

func (n *darwinNetwork) Teardown(string, nettypes.TeardownOptions) error {
	return errDarwinNetwork
}

func (n *darwinNetwork) RunInRootlessNetns(func() error) error {
	return errDarwinNetwork
}

func (n *darwinNetwork) RootlessNetnsInfo() (*nettypes.RootlessNetnsInfo, error) {
	return nil, errDarwinNetwork
}

func (n *darwinNetwork) PestoSocketPath() string {
	return ""
}

func (n *darwinNetwork) Drivers() []string {
	return nil
}

func (n *darwinNetwork) DefaultNetworkName() string {
	return "podman"
}

func (n *darwinNetwork) NetworkInfo() nettypes.NetworkInfo {
	return nettypes.NetworkInfo{Backend: gvproxyBackend, DefaultNetwork: n.DefaultNetworkName()}
}
