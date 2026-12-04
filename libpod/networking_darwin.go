//go:build !remote

package libpod

import (
	"fmt"

	"go.podman.io/common/libnetwork/types"
	"go.podman.io/podman/v6/libpod/define"
)

// On darwin each container runs in its own microVM, with its own network
// stack. A container has no network namespace on the host: the network backend
// only allocates its addresses, and krunmon attaches the VM to the switch of
// each network when the container starts. The ID of the container stands for
// the namespace.

func (r *Runtime) setupNetNS(ctr *Container) error {
	status, err := r.configureNetNS(ctr, ctr.ID(), false)
	if err != nil {
		return err
	}
	ctr.state.NetNS = ctr.ID()
	ctr.state.NetworkStatus = status
	return nil
}

func (r *Runtime) configureNetNS(ctr *Container, ctrNS string, _ bool) (map[string]types.StatusBlock, error) {
	networks, err := ctr.networks()
	if err != nil {
		return nil, err
	}
	// All networks have been removed from the container: like --network none.
	if len(networks) == 0 {
		return nil, nil
	}
	return r.setUpNetwork(ctrNS, ctr.getNetworkOptions(networks))
}

func (r *Runtime) createNetNS(ctr *Container) (string, map[string]types.StatusBlock, error) {
	status, err := r.configureNetNS(ctr, ctr.ID(), false)
	if err != nil {
		return "", nil, err
	}
	return ctr.ID(), status, nil
}

func (r *Runtime) teardownNetNS(ctr *Container) error {
	if err := r.teardownNetwork(ctr); err != nil {
		return err
	}
	ctr.state.NetNS = ""
	return nil
}

func getContainerNetIO(_ *Container) (map[string]define.ContainerNetworkStats, error) {
	return nil, nil
}

func (c *Container) joinedNetworkNSPath() (string, bool) {
	return c.state.NetNS, false
}

func (c *Container) inspectJoinedNetworkNS(_ string) (types.StatusBlock, error) {
	return types.StatusBlock{}, fmt.Errorf("joining the network of another container on darwin: %w", define.ErrNotImplemented)
}

func (c *Container) reloadRootlessRLKPortMapping() error {
	return nil
}
