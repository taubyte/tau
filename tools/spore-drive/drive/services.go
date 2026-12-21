package drive

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/taubyte/tau/services/forge/client/drivers"

	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/genesis"
	authService "github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/services/cm"
	cmclient "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/tools/spore-drive/config"
)

// cloudServices is what every node is told about sign-in and certificates, and
// genesis what of them its first boot takes: the genesis key, and what the cloud's
// own services need before they make their own keys.
type cloudServices struct {
	auth    authService.Config
	cm      cmclient.Config
	forges  []drivers.Forge
	genesis genesis.File
	// trusted serves every zone a project declares unproven: a builder's.
	trusted bool
}

func servicesOf(p config.Parser) (*cloudServices, error) {
	a, err := p.Cloud().Auth()
	if err != nil {
		return nil, fmt.Errorf("cloud.auth: %w", err)
	}
	m, err := p.Cloud().CM()
	if err != nil {
		return nil, fmt.Errorf("cloud.cm: %w", err)
	}
	keys := p.Cloud().Keys()

	out := &cloudServices{genesis: genesis.File{Secrets: map[string]map[string]string{}}}
	give := func(service, name, value string) {
		if value == "" {
			return
		}
		if out.genesis.Secrets[service] == nil {
			out.genesis.Secrets[service] = map[string]string{}
		}
		out.genesis.Secrets[service][name] = value
	}
	for _, key := range keys.List() {
		v, err := keys.Read(key)
		switch {
		case key.Optional && errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, fmt.Errorf("cloud.keys.%s.%s: %w", key.Service, key.Name, err)
		case key.Name == config.GenesisKey:
			out.genesis.Key = string(v)
		default:
			give(key.Service, key.Name, string(v))
		}
	}
	out.auth.SignUp = authService.SignUp(a.SignUp)
	out.auth.Redirects = a.Redirects
	if a.Admin.Name != "" {
		hash, err := authService.HashAdminPassword(a.Admin.Password)
		if err != nil {
			return nil, fmt.Errorf("cloud.auth.admin: %w", err)
		}
		out.auth.Admin = authService.Admin{Name: a.Admin.Name}
		give(authService.Descriptor.Name, authService.AdminSecret, hash)
	}
	for _, f := range a.Forges {
		if f.Driver != "" {
			out.forges = append(out.forges, drivers.Forge{Host: f.Host, Driver: f.Driver})
		}
		if f.ClientID != "" {
			out.auth.Forges = append(out.auth.Forges, authService.ForgeApp{Host: f.Host, ClientID: f.ClientID})
		}
		give(authService.Descriptor.Name, authService.OAuthSecretName(f.Host), f.ClientSecret)
	}
	for _, o := range a.OIDC {
		out.auth.OIDC = append(out.auth.OIDC, authService.OIDCProvider{Name: o.Name, Issuer: o.Issuer, ClientID: o.ClientID, Scopes: o.Scopes})
		give(authService.Descriptor.Name, authService.OIDCSecretName(o.Name), o.ClientSecret)
	}

	out.trusted = m.Domains.Trusted
	if m.ACME.AccountKey != "" {
		key, err := p.Cloud().AccountKey(m.ACME)
		if err != nil {
			return nil, fmt.Errorf("cloud.cm.acme.accountkey: %w", err)
		}
		out.cm.Certificate.ACME = certificate.ACME{Enabled: true, Directory: m.ACME.Directory, Email: m.ACME.Email, EAB: m.ACME.EAB}
		give(cm.Name, cm.AccountSecret, string(key))
	}
	return out, nil
}
