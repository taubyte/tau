package deploy

import (
	"errors"

	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// Option configures a Deploy.
type Option func(*options) error

type options struct {
	generated Generated
	srv       Srv
	checkout  Checkout
	builder   Builder
	cloudFqdn string
	regions   schema.Regions
	domains   Domains

	certificates Certificates
}

// WithCertificates is what reads the certificates cm keeps for a project. Without
// it a project declaring a provided certificate is refused: nothing could say
// whether its upload covers the names it declares.
func WithCertificates(c Certificates) Option {
	return func(o *options) error {
		if c == nil {
			return errors.New("certificates must not be nil")
		}
		o.certificates = c
		return nil
	}
}

// WithSrv is what assigns each proxy of a deployment the id its SRV records are found
// at. Without it a project declaring a proxy is refused.
func WithSrv(s Srv) Option {
	return func(o *options) error {
		if s == nil {
			return errors.New("srv must not be nil")
		}
		o.srv = s
		return nil
	}
}

// WithDomains is what proves a project's zones are its own. Without it a
// project declaring one is refused.
func WithDomains(d Domains) Option {
	return func(o *options) error {
		if d == nil {
			return errors.New("domains must not be nil")
		}
		o.domains = d
		return nil
	}
}

// WithGenerated is what assigns each deployment its generated domain, which a cloud
// with a zone needs.
func WithGenerated(g Generated) Option {
	return func(o *options) error {
		if g == nil {
			return errors.New("generated must not be nil")
		}
		o.generated = g
		return nil
	}
}

// WithCheckout is how a deploy reads a repository at a commit.
func WithCheckout(c Checkout) Option {
	return func(o *options) error {
		if c == nil {
			return errors.New("checkout must not be nil")
		}
		o.checkout = c
		return nil
	}
}

// WithCloudFqdn is the zone this cloud serves, and a cloud with one needs
// WithGenerated. Without it a generated name is reported rather than published:
// half a name in a routing table is one no request will ever carry.
func WithCloudFqdn(fqdn string) Option {
	return func(o *options) error {
		o.cloudFqdn = fqdn
		return nil
	}
}

// WithBuilder is what a push to a CODE repository becomes. A node without one
// refuses such a push by name.
func WithBuilder(b Builder) Option {
	return func(o *options) error {
		if b == nil {
			return errors.New("builder must not be nil")
		}
		o.builder = b
		return nil
	}
}

// WithRegions is what this cloud can do with where a project says it runs. Without
// it a deploy asks schema.WithNoRegions: the build has no regions, everything is placed in
// schema.DefaultRegion, and any region a project names is refused.
func WithRegions(r schema.Regions) Option {
	return func(o *options) error {
		if r == nil {
			return errors.New("regions must not be nil")
		}
		o.regions = r
		return nil
	}
}
