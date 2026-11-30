//go:build !remote

package libpod

import (
	"fmt"

	"go.podman.io/podman/v6/libpod/define"
)

// GetPodPidInformation returns process-related data of all processes in the
// pod. Pods are not implemented on darwin yet.
func (p *Pod) GetPodPidInformation(_ []string) ([]string, error) {
	return nil, fmt.Errorf("pod top on darwin: %w", define.ErrNotImplemented)
}
