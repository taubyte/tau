package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A proxy is named as the configuration declares it, and asked for by its id.
func TestDomainSrvPrintsTheProxysSrvName(t *testing.T) {
	x := newTester(t)
	x.login()
	x.link("proj-1")

	require.Contains(t, x.run("domain", "srv", "pgwire", "--env", "prod", "--dir", x.dir).stderr, "named in the project's configuration")
	x.ok("init", "shop", "--dir", x.dir)
	require.NoError(t, os.MkdirAll(filepath.Join(x.dir, "proxy"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(x.dir, "proxy", "pgwire.yaml"),
		[]byte("id: "+testProxyID+"\nforward:\n    service:\n        name: db\n        port: pg\n"), 0o644))

	require.Contains(t, x.ok("domain", "srv", "pgwire", "--env", "prod", "--dir", x.dir), "s7v2k4qa.srv.tau.example.io")
	var s map[string]string
	require.NoError(t, json.Unmarshal([]byte(x.ok("domain", "srv", "pgwire", "--env", "prod", "--dir", x.dir, "-o", "json")), &s))
	require.Equal(t, map[string]string{"id": "s7v2k4qa", "fqdn": "s7v2k4qa.srv.tau.example.io"}, s)

	require.Contains(t, x.run("domain", "srv", "pgwire", "--env", "staging", "--dir", x.dir).stderr, "pgwire has no SRV name in staging")
	require.Contains(t, x.run("domain", "srv", "nosuch", "--env", "prod", "--dir", x.dir).stderr, `declares no proxy "nosuch"`)
	require.Contains(t, x.run("domain", "srv", "--env", "prod", "--dir", x.dir).stderr, "a proxy is required")
	require.Contains(t, x.run("domain", "srv", "pgwire", "--dir", x.dir).stderr, "--env is required")
}

func TestDomainClaimPrintsTheTXTRecord(t *testing.T) {
	x := newTester(t)
	x.login()
	x.link("proj-1")

	out := x.ok("domain", "claim", "Shop.Example.com.", "--dir", x.dir)
	require.Contains(t, out, "proj-1xx.shop.example.com")
	require.Contains(t, out, "TXT")
	require.Contains(t, out, "signed")

	var c map[string]string
	require.NoError(t, json.Unmarshal([]byte(x.ok("domain", "claim", "shop.example.com", "--dir", x.dir, "-o", "json")), &c))
	require.Equal(t, map[string]string{"entry": "proj-1xx.shop.example.com", "type": "txt", "token": "signed"}, c)

	require.Contains(t, x.run("domain", "claim", "--dir", x.dir).stderr, "a domain is required")
	require.Contains(t, x.run("domain", "claim", "shop.example.com", "--project", "proj-other").stderr, "not found")
	require.Contains(t, x.run("domain", "claim", "shop.example.com", "--dir", t.TempDir()).stderr, "not bound to a project")
	require.NotZero(t, x.run("domain", "claim", "shop.example.com", "--project", "proj-1", "--control", "::").code)
}

func TestDomainGeneratedPrintsTheDeploymentsDomain(t *testing.T) {
	x := newTester(t)
	x.login()
	x.link("proj-1")

	require.Contains(t, x.ok("domain", "generated", "--env", "prod", "--dir", x.dir), "k3x9q2mf.g.example.io")

	var d map[string]string
	require.NoError(t, json.Unmarshal([]byte(x.ok("domain", "generated", "--env", "prod", "--dir", x.dir, "-o", "json")), &d))
	require.Equal(t, map[string]string{"label": "k3x9q2mf", "fqdn": "k3x9q2mf.g.example.io"}, d)

	require.Contains(t, x.run("domain", "generated", "--env", "staging", "--dir", x.dir).stderr, "staging has no generated domain")
	require.Contains(t, x.run("domain", "generated", "--dir", x.dir).stderr, "--env is required")
	require.Contains(t, x.run("domain", "generated", "--env", "prod", "--dir", t.TempDir()).stderr, "not bound to a project")
}

func TestDomainCertificatePrintsWhatANameIsServedWith(t *testing.T) {
	x := newTester(t)
	x.login()
	x.link("proj-1")

	out := x.ok("domain", "certificate", "API.k3x9q2mf.g.example.io.", "--env", "prod", "--dir", x.dir)
	require.Contains(t, out, "*.k3x9q2mf.g.example.io")
	require.Contains(t, out, "expires 2027-01-15T08:00:00Z")
	require.Equal(t, testChain, x.ok("domain", "certificate", "api.k3x9q2mf.g.example.io", "--env", "prod", "--dir", x.dir, "--chain"))

	var c map[string]string
	require.NoError(t, json.Unmarshal([]byte(x.ok("domain", "certificate", "api.k3x9q2mf.g.example.io", "--env", "prod", "--dir", x.dir, "-o", "json")), &c))
	require.Equal(t, "*.k3x9q2mf.g.example.io", c["name"])
	require.Equal(t, testChain, c["chain"])

	require.Contains(t, x.run("domain", "certificate", "shop.example.com", "--env", "prod", "--dir", x.dir).stderr, "no certificate it keeps")
	require.Contains(t, x.run("domain", "certificate", "--env", "prod", "--dir", x.dir).stderr, "a name is required")
	require.Contains(t, x.run("domain", "certificate", "api.k3x9q2mf.g.example.io", "--dir", x.dir).stderr, "--env is required")
}
