//go:build !remote

package libpod

import (
	"fmt"

	"go.podman.io/common/libnetwork/types"
	"go.podman.io/podman/v6/libpod/define"
)

// On darwin each container runs in its own microVM, whose network is set up
// by the per-container helper through gvisor-tap-vsock. None of it is
// implemented yet; containers are created without a network namespace.

var errDarwinNetNS = fmt.Errorf("container networking on darwin: %w", define.ErrNotImplemented)

func (r *Runtime) setupNetNS(_ *Container) error {
	return errDarwinNetNS
}

func (r *Runtime) configureNetNS(_ *Container, _ string, _ bool) (map[string]types.StatusBlock, error) {
	return nil, errDarwinNetNS
}

func (r *Runtime) createNetNS(_ *Container) (string, map[string]types.StatusBlock, error) {
	return "", nil, errDarwinNetNS
}

func (r *Runtime) teardownNetNS(_ *Container) error {
	return nil
}

func getContainerNetIO(_ *Container) (map[string]define.ContainerNetworkStats, error) {
	return nil, nil
}

func (c *Container) joinedNetworkNSPath() (string, bool) {
	return c.state.NetNS, false
}

func (c *Container) inspectJoinedNetworkNS(_ string) (types.StatusBlock, error) {
	return types.StatusBlock{}, nil
}

func (c *Container) reloadRootlessRLKPortMapping() error {
	return errDarwinNetNS
}
