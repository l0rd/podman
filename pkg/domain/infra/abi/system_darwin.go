//go:build !remote

package abi

import (
	"context"
)

// Default path for system runtime state
const defaultRunPath = "/var/run"

// SetupRootless is a NOP on darwin: Podman never uses a user namespace on
// the host, containers run as root of their own guest kernel.
func (ic *ContainerEngine) SetupRootless(_ context.Context, _ bool, _ string) error {
	return nil
}
