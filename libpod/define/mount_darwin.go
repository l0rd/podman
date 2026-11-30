package define

// Containers on darwin are Linux guests, so mounts use Linux bind mounts.
const (
	// TypeBind is the type for mounting host dir
	TypeBind = "bind"
)

// Mount potions for bind
var BindOptions = []string{TypeBind}
