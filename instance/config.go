package instance

import (
	"errors"
	"fmt"
	"slices"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/containers"

	"github.com/taubyte/tau/pkg/forge/drivers"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/tenancy"
	"gopkg.in/yaml.v3"
)

// Config is what an operator declared about this node, and ONLY that.
type Config struct {
	// Services this node runs. Empty means all of them, which is the
	// single-node development shape.
	Services []string

	// Root is where this instance keeps what has to be a real directory: its raft
	// snapshots, its keyring shares, volumes, the SQL engine's files, and the
	// genesis.yaml it takes on its first boot. Empty, what needs one is refused by
	// name.
	Root string

	// Cloud scopes what this node gossips with. Two clouds sharing a machine,
	// or bridged by a stray peer, must not pool their load figures and route
	// each other's traffic.
	Cloud string

	// Region is the region this node serves: every project it serves is read as
	// that region's view of it, and nothing placed elsewhere reaches it. Empty is
	// schema.DefaultRegion, the one destination of a build with no regions.
	Region string

	// CloudFqdn is the zone this cloud serves, e.g. "tau.example.io": what completes a
	// generated name. Every node carries it, and the services that complete, serve or
	// certify a name read it.
	CloudFqdn string

	// Tenancy are the forge namespaces this cloud serves, each written
	// host/namespace ("github.com/acme"). A repository outside them is
	// refused by name wherever one is registered, linked to a project or
	// built; empty serves whatever the forges grant. Entries are
	// canonicalised (lowercased) at construction. See pkg/tenancy.
	Tenancy []string

	// Forges are the git hosts this cloud serves, and the driver for each.
	// Empty means drivers.Default. See pkg/forge/drivers.
	Forges []drivers.Forge

	// Container is the container tier this node runs, if any: what its worker builds
	// a tier over. See pkg/containers, and in particular what its Runtime field is
	// for.
	Container containers.Declared

	// Raft is how this node's consensus groups time out: every group a service here
	// opens. Zero is raft's defaults.
	Raft raft.Timing `yaml:"raft,omitempty"`

	// Clients is how every client on this node reaches the services it calls.
	Clients Clients `yaml:"clients,omitempty"`

	// Sections is each service's own configuration, under its name, at the top
	// level of the file beside the instance's own keys. Nothing here reads it: the
	// service decodes its own with Host.Config, and every service the sections of
	// those whose descriptor says CloudWide. A section naming no service is refused,
	// for the reason a misspelled service name is.
	Sections map[string]any `yaml:",inline"`

	// shared is the sections every service reads beside its own, named by
	// withDefaults from what the node was handed.
	shared []string
}

// Clients is one set of settings for every client on the node.
type Clients struct {
	// Retry is how a client waits for a service it cannot reach yet: none found
	// serving it, or one found before it began answering, as while a cloud starts.
	Retry rpc.Retry `yaml:"retry,omitempty"`
}

var ErrNoPeer = errors.New("instance: no peer to be made from")

type Option func(*options) error

type options struct {
	// opener and groups stand in for the peer's own, for a test that has to see
	// what was opened or make an open fail. Nothing outside this package's tests can
	// set them.
	opener opener
	groups raft.Groups

	providers []Provider
}

// withDefaults fills and checks the service list against what the node was handed:
// an empty list runs every service but those run only when named, and what a
// service needs runs beside it.
func (c Config) withDefaults(ships handed) (Config, error) {
	if len(c.Services) == 0 {
		c.Services = ships.running()
	}
	// WHAT A SERVICE CANNOT START WITHOUT RUNS BESIDE IT, so a list naming the
	// service alone still starts.
	for _, name := range slices.Clone(c.Services) {
		for _, need := range ships.needs(name) {
			if !slices.Contains(c.Services, need) {
				c.Services = append(c.Services, need)
			}
		}
	}
	known := ships.names()
	for _, name := range c.Services {
		if !slices.Contains(known, name) {
			return Config{}, fmt.Errorf("node: %q is not a service this node can run; it runs %v", name, known)
		}
	}
	if err := c.Clients.Retry.Check(); err != nil {
		return Config{}, fmt.Errorf("node: clients: %w", err)
	}
	served, err := tenancy.Parse(c.Tenancy)
	if err != nil {
		return Config{}, fmt.Errorf("node: %w", err)
	}
	c.Tenancy = served.Namespaces()
	for name := range c.Sections {
		if !slices.Contains(known, name) {
			return Config{}, fmt.Errorf("node: there is configuration for %q, which is not a service this node can run; it runs %v", name, known)
		}
	}
	c.shared = ships.cloudWide()
	return c, nil
}

func (c Config) runs(name string) bool { return slices.Contains(c.Services, name) }

// cloudWide is what every node carries about its cloud and its machine, one copy
// each, under the keys the node's own configuration spells them with.
type cloudWide struct {
	CloudFqdn string              `yaml:"cloudfqdn,omitempty"`
	Tenancy   []string            `yaml:"tenancy,omitempty"`
	Forges    []drivers.Forge     `yaml:"forges,omitempty"`
	Container containers.Declared `yaml:"container,omitempty"`
}

// Section decodes, into into, the cloud-wide keys a service declares, the sections
// of every service whose descriptor says CloudWide under their names, and then the
// named service's own section, by yaml. What none names is left as into held it,
// so that is the default.
//
// A ROUND TRIP AND NOT A CAST. From a file a section is whatever yaml decoded it
// to; from Go it may be the service's own struct. Either way the service gets what
// its yaml tags say, exactly as an operator wrote it.
func (c Config) Section(name string, into any) error {
	if err := roundTrip(cloudWide{CloudFqdn: c.CloudFqdn, Tenancy: c.Tenancy, Forges: c.Forges, Container: c.Container}, into); err != nil {
		return fmt.Errorf("node: %s: config: %w", name, err)
	}
	shared := map[string]any{}
	for _, wide := range c.shared {
		if section, ok := c.Sections[wide]; ok {
			shared[wide] = section
		}
	}
	if len(shared) > 0 {
		if err := roundTrip(shared, into); err != nil {
			return fmt.Errorf("node: %s: config: %w", name, err)
		}
	}
	// A CLOUD-WIDE SERVICE'S SECTION IS ITS OWN ONLY UNDER ITS NAME, as every other
	// service reads it: decoded flat as well, its keys would land on the node's own,
	// auth's forge apps over the node's forges.
	section, ok := c.Sections[name]
	if !ok || slices.Contains(c.shared, name) {
		return nil
	}
	if err := roundTrip(section, into); err != nil {
		return fmt.Errorf("node: %s: config: %w", name, err)
	}
	return nil
}

// SectionAs is c's section for name as a T, the zero T when it has none: what a
// composer reads, edits, and sets back with SetSection.
func SectionAs[T any](c Config, name string) (T, error) {
	var out T
	section, ok := c.Sections[name]
	if !ok {
		return out, nil
	}
	if err := roundTrip(section, &out); err != nil {
		return out, fmt.Errorf("node: %s: config: %w", name, err)
	}
	return out, nil
}

// SetSection sets name's section to v.
func (c *Config) SetSection(name string, v any) {
	if c.Sections == nil {
		c.Sections = map[string]any{}
	}
	c.Sections[name] = v
}

func roundTrip(from, into any) error {
	raw, err := yaml.Marshal(from)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(raw, into)
}
