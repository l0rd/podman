//go:build !remote

package generate

import (
	spec "github.com/opencontainers/runtime-spec/specs-go"
	"go.podman.io/common/libimage"
	"go.podman.io/podman/v6/pkg/specgen"
)

// getSeccompConfig returns no seccomp profile on darwin yet. The profile
// would be enforced by crun in the guest; loading it needs the c/common
// seccomp package, which is built for Linux only.
func getSeccompConfig(_ *specgen.SpecGenerator, _ *spec.Spec, _ *libimage.Image) (*spec.LinuxSeccomp, error) {
	return nil, nil
}
