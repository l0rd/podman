//go:build !remote

package generate

import "go.podman.io/podman/v6/pkg/specgen"

// supportAmbientCapabilities reports whether the container's kernel supports
// ambient capabilities. On darwin containers run on the Kata guest kernel,
// which does.
func supportAmbientCapabilities() bool {
	return true
}

// verifyContainerResources does nothing on darwin: resources are enforced by
// the cgroups of the guest kernel, not the host.
func verifyContainerResources(_ *specgen.SpecGenerator) ([]string, error) {
	return nil, nil
}
