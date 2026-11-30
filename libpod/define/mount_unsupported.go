//go:build !linux && !freebsd && !darwin

package define

const (
	// TypeBind is the type for mounting host dir
	TypeBind = "bind"
)
