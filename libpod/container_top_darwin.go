//go:build !remote

package libpod

import (
	"fmt"

	"go.podman.io/podman/v6/libpod/define"
)

// Top gathers statistics about the running processes in a container. On
// darwin the processes run in the container's microVM; listing them needs
// the guest agent and is not implemented yet.
func (c *Container) Top(_ []string) ([]string, error) {
	return nil, fmt.Errorf("top on darwin: %w", define.ErrNotImplemented)
}
