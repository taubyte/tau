package service

// The names tau's services give themselves: in a node's service list, as its
// config's sections, and in discovery. Each service's Descriptor carries its own,
// and everything naming a service uses these.
const (
	Keyring    = "keyring"
	CM         = "cm"
	Manifests  = "manifests"
	Placement  = "placement"
	Vault      = "vault"
	Auth       = "auth"
	Primitives = "primitives"
	Database   = "database"
	Storage    = "storage"
	Registry   = "registry"
	Builder    = "builder"
	Worker     = "worker"
	Gateway    = "gateway"
	Proxy      = "proxy"
	DNS        = "dns"
	PLM        = "plm"
	Forge      = "forge"
	Control    = "control"
)
