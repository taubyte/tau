package drive

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/taubyte/tau/instance"
	"github.com/taubyte/tau/services/builder"
	"github.com/taubyte/tau/services/control"

	"github.com/taubyte/tau/services/plm/ingress"

	"github.com/taubyte/tau/pkg/clients/git/drivers"
	"github.com/taubyte/tau/pkg/genesis"

	"github.com/spf13/afero"
	"gopkg.in/yaml.v3"
	"gotest.tools/v3/assert"

	"github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/services/auth/password"
	"github.com/taubyte/tau/services/cm"
	cmclient "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/tools/spore-drive/config"
	"github.com/taubyte/tau/tools/spore-drive/config/fixtures"
)

const signIn = `
auth:
    admin: {name: root, password: correct-horse}
    signup: open
    redirects: [https://console.test.com/callback]
    forges:
        - {host: github.com, driver: github, clientid: gh-id, clientsecret: gh-secret}
        - {host: git.test.com, driver: gitea}
    oidc:
        - {name: corp, issuer: https://id.test.com, clientid: corp-id, clientsecret: corp-secret, scopes: [email]}
cm:
    acme: {directory: https://ca.test.com/dir, email: ops@test.com, eab: {kid: k, hmac: aG1hYw}, accountkey: keys/acme.key}
    domains: {trusted: true}
`

func withCloud(t *testing.T, fs afero.Fs, p config.Parser, extra string) config.Parser {
	t.Helper()
	assert.NilError(t, p.Sync())
	f, err := fs.OpenFile("/cloud.yaml", os.O_APPEND|os.O_WRONLY, 0)
	assert.NilError(t, err)
	_, err = f.WriteString(extra)
	assert.NilError(t, err)
	assert.NilError(t, f.Close())
	p, err = config.New(fs, "/")
	assert.NilError(t, err)
	return p
}

func TestSignInAndCertificatesReachEveryNodeAndTheirSecretsOnlyTheBundle(t *testing.T) {
	fs, p := fixtures.VirtConfig()
	assert.NilError(t, afero.WriteFile(fs, "/keys/acme.key", []byte("ACCOUNT KEY"), 0o600))
	p = withCloud(t, fs, p, signIn)

	first, err := driveFor(p).nodesFor("host1")
	assert.NilError(t, err)
	for _, inst := range first.instances {
		n := inst.file.Node
		signIn, err := instance.SectionAs[auth.Config](n, service.Auth)
		assert.NilError(t, err)
		assert.Equal(t, signIn.Admin.Name, "root")
		assert.Equal(t, signIn.SignUp, auth.SignUpOpen)
		assert.DeepEqual(t, signIn.Redirects, []string{"https://console.test.com/callback"})
		assert.DeepEqual(t, signIn.Forges, []auth.ForgeApp{{Host: "github.com", ClientID: "gh-id"}})
		assert.DeepEqual(t, signIn.OIDC, []auth.OIDCProvider{{Name: "corp", Issuer: "https://id.test.com", ClientID: "corp-id", Scopes: []string{"email"}}})
		assert.DeepEqual(t, n.Forges, []drivers.Forge{{Host: "github.com", Driver: "github"}, {Host: "git.test.com", Driver: "gitea"}})
		certs, err := instance.SectionAs[cmclient.Config](n, service.CM)
		assert.NilError(t, err)
		acme := certs.Certificate.ACME
		assert.Assert(t, acme.Enabled)
		assert.Equal(t, acme.Directory, "https://ca.test.com/dir")
		assert.Equal(t, acme.Email, "ops@test.com")
		assert.Equal(t, acme.EAB.KeyID, "k")
		var built builder.Config
		assert.NilError(t, n.Section(service.Builder, &built))
		assert.Assert(t, built.Domains.Trusted, "a trusted cloud's builder serves declared zones unproven")
		var public ingress.Config
		assert.NilError(t, n.Section(service.PLM, &public))
		assert.DeepEqual(t, public.Origins, []string{"https://console.test.com"})
		var face control.Config
		assert.NilError(t, n.Section(service.Control, &face))
		assert.DeepEqual(t, face.Origins, []string{"https://console.test.com"})

		raw, err := yaml.Marshal(inst.file)
		assert.NilError(t, err)
		for _, secret := range []string{"correct-horse", "$argon2id$", "gh-secret", "corp-secret", "ACCOUNT KEY"} {
			assert.Assert(t, !strings.Contains(string(raw), secret), "%s is in %s's file", secret, inst.name)
		}
		assert.Equal(t, strings.Count(string(raw), "driver:"), 2, "a forge's driver is said once, in node.forges")
	}

	d := driveFor(p)
	raw, err := d.genesisFile()
	assert.NilError(t, err)
	var handed genesis.File
	assert.NilError(t, yaml.Unmarshal(raw, &handed))
	key, err := p.Cloud().Keys().Read(keyOf(t, p, config.GenesisKey))
	assert.NilError(t, err)
	assert.Equal(t, handed.Key, string(key), "the genesis key is handed as its file holds it")
	hash, err := password.Parse(handed.Secrets[auth.Descriptor.Name][auth.AdminSecret])
	assert.NilError(t, err)
	assert.NilError(t, hash.Verify("correct-horse", nil))
	assert.Equal(t, hash.Pepper, "", "the admin's hash is kept sealed beside the pepper, so no pepper is in it")
	assert.DeepEqual(t, handed.Secrets[auth.Descriptor.Name], map[string]string{
		auth.AdminSecret:                   handed.Secrets[auth.Descriptor.Name][auth.AdminSecret],
		auth.OAuthSecretName("github.com"): "gh-secret",
		auth.OIDCSecretName("corp"):        "corp-secret",
	})
	assert.DeepEqual(t, handed.Secrets[cm.Name], map[string]string{cm.AccountSecret: "ACCOUNT KEY"})

	again, err := d.genesisFile()
	assert.NilError(t, err)
	var next genesis.File
	assert.NilError(t, yaml.Unmarshal(again, &next))
	assert.Equal(t, next.Key, handed.Key, "every deploy hands the same genesis key")
	assert.Equal(t, len(first.instances), 1, "one node per host")
}

func keyOf(t *testing.T, p config.Parser, name string) config.Key {
	t.Helper()
	for _, k := range p.Cloud().Keys().List() {
		if k.Name == name {
			return k
		}
	}
	t.Fatalf("no key %s", name)
	return config.Key{}
}

// fixedNow is the clock the deploy tests run on.
var fixedNow = time.Date(2026, 10, 22, 9, 30, 0, 0, time.UTC)

func TestGenesisYamlReachesANewNodesRootOnStdinAndNowhereElse(t *testing.T) {
	_, p := fixtures.VirtConfig()
	d := driveFor(p)
	fs := afero.NewMemMapFs()
	var got []string
	var stdin []byte
	booted := false
	h := &fsHost{fs: fs, sudo: func(name string, args ...string) error {
		if name == "test" && booted {
			return nil
		}
		return errors.New("exit 1")
	}, input: func(in []byte, name string, args ...string) error {
		got, stdin = append([]string{name}, args...), in
		return nil
	}}
	inst := unit{name: "shape1"}
	assert.NilError(t, d.handGenesis(t.Context(), h, inst, []byte("genesis")))
	assert.DeepEqual(t, got, []string{"install", "-D", "-m", "0600", "/dev/stdin", "/tb/storage/shape1/genesis.yaml"})
	assert.Equal(t, string(stdin), "genesis")
	files, err := afero.ReadDir(fs, "/")
	assert.NilError(t, err)
	assert.Equal(t, len(files), 0, "nothing else was written on the host")

	// A node that has booted keeps what its first boot took, and is handed nothing.
	got, booted = nil, true
	assert.NilError(t, d.handGenesis(t.Context(), h, inst, []byte("genesis")))
	assert.Assert(t, got == nil, "a node that has booted was handed genesis.yaml again")

	failing := &fsHost{fs: fs, sudo: func(string, ...string) error { return errors.New("exit 1") }, input: func([]byte, string, ...string) error { return errors.New("no install") }}
	assert.ErrorContains(t, d.handGenesis(t.Context(), failing, inst, nil), "handing tau@shape1 its genesis.yaml")
}

func TestAV1NodesDataIsMovedAside(t *testing.T) {
	_, p := fixtures.VirtConfig()
	d := driveFor(p)
	d.now = func() time.Time { return fixedNow }

	type testCase struct {
		storage, v2, fails, moved bool
	}
	for name, tc := range map[string]testCase{
		"no data":       {},
		"v1's data":     {storage: true, moved: true},
		"a v2 node's":   {storage: true, v2: true},
		"a failed move": {storage: true, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			var moved []string
			h := &fsHost{fs: afero.NewMemMapFs(), sudo: func(name string, args ...string) error {
				switch name {
				case "test":
					assert.DeepEqual(t, args, []string{"-d", "/tb/storage/shape1"})
					if !tc.storage {
						return errors.New("absent")
					}
				case "grep":
					assert.DeepEqual(t, args, []string{"-qs", "^node:", "/tb/config/shape1.yaml"})
					if !tc.v2 {
						return errors.New("not a v2 node file")
					}
				case "mv":
					moved = args
					if tc.fails {
						return errors.New("busy")
					}
				}
				return nil
			}}
			err := d.moveAsideV1(t.Context(), h, "shape1")
			if tc.fails {
				assert.ErrorContains(t, err, "moving /tb/storage/shape1 aside")
				return
			}
			assert.NilError(t, err)
			if tc.moved {
				assert.DeepEqual(t, moved, []string{"/tb/storage/shape1", "/tb/storage/shape1.v1-20261022T093000"})
			} else {
				assert.Assert(t, moved == nil)
			}
		})
	}
}

// A cloud with no sign-in or certificates configured hands its nodes the genesis key
// and nothing else.
func TestNoSignInOrCertificatesHandsOnlyTheGenesisKey(t *testing.T) {
	_, p := fixtures.VirtConfig()
	nodes, err := driveFor(p).nodesFor("host1")
	assert.NilError(t, err)
	raw, err := driveFor(p).genesisFile()
	assert.NilError(t, err)
	var handed genesis.File
	assert.NilError(t, yaml.Unmarshal(raw, &handed))
	assert.Assert(t, handed.Key != "")
	assert.Equal(t, len(handed.Secrets), 0)
	certs, err := instance.SectionAs[cmclient.Config](nodes.instances[0].file.Node, service.CM)
	assert.NilError(t, err)
	assert.Assert(t, !certs.Certificate.ACME.Enabled)
	assert.Assert(t, nodes.instances[0].file.Node.Forges == nil)
}

// A domain key the config names, as a v1 cloud's does, is handed to cm, so a claim
// that cloud signed still proves.
func TestADomainKeyTheConfigNamesIsHandedToCm(t *testing.T) {
	fs, p := fixtures.VirtConfig()
	dv, err := cm.NewDomainKey()
	assert.NilError(t, err)
	assert.NilError(t, afero.WriteFile(fs, "/keys/dv.pem", dv, 0o600))
	assert.NilError(t, p.Sync())
	cloud, err := afero.ReadFile(fs, "/cloud.yaml")
	assert.NilError(t, err)
	var doc map[string]any
	assert.NilError(t, yaml.Unmarshal(cloud, &doc))
	doc["domain"].(map[string]any)["validation"] = map[string]any{"key": map[string]any{"private": "keys/dv.pem"}}
	cloud, err = yaml.Marshal(doc)
	assert.NilError(t, err)
	assert.NilError(t, afero.WriteFile(fs, "/cloud.yaml", cloud, 0o600))
	p, err = config.New(fs, "/")
	assert.NilError(t, err)
	raw, err := driveFor(p).genesisFile()
	assert.NilError(t, err)
	var handed genesis.File
	assert.NilError(t, yaml.Unmarshal(raw, &handed))
	assert.Equal(t, handed.Secrets[cm.Name][cm.DomainSecret], string(dv))

	assert.NilError(t, afero.WriteFile(fs, "/keys/dv.pem", []byte("not pem"), 0o600))
	_, err = driveFor(p).genesisFile()
	assert.ErrorContains(t, err, "is not PEM")
}

func TestWhatSignInAndCertificatesRefuse(t *testing.T) {
	for name, extra := range map[string]string{
		"an admin without a password": "auth:\n    admin: {name: root}\n",
		"an account key not there":    "cm:\n    acme: {accountkey: keys/none.key}\n",
		"auth that is not a map":      "auth: [1]\n",
		"cm that is not a map":        "cm: [1]\n",
	} {
		fs, p := fixtures.VirtConfig()
		p = withCloud(t, fs, p, extra)
		_, err := driveFor(p).nodesFor("host1")
		assert.Assert(t, err != nil, name)
	}
}

func TestACertificateNodeKnowsTheZone(t *testing.T) {
	_, p := fixtures.VirtConfig()
	assert.NilError(t, p.Shapes().Shape("shape1").Services().Set("cm"))
	assert.NilError(t, p.Shapes().Shape("shape2").Services().Set("tns"))
	nodes, err := driveFor(p).nodesFor("host1")
	assert.NilError(t, err)
	f := nodes.instances[0].file
	assert.DeepEqual(t, f.Node.Services, []string{service.CM, service.Manifests})
	assert.Equal(t, f.Node.CloudFqdn, "gtest.com")
	assert.Equal(t, f.HTTP, "", "a node running no public service serves no http")
}

// A node running auth and no gateway still serves HTTP: auth attaches its door to
// the node's (D111).
func TestANodeRunningAuthServesHTTP(t *testing.T) {
	_, p := fixtures.VirtConfig()
	assert.NilError(t, p.Shapes().Shape("shape1").Services().Set("auth"))
	assert.NilError(t, p.Shapes().Shape("shape2").Services().Set("tns"))
	nodes, err := driveFor(p).nodesFor("host1")
	assert.NilError(t, err)
	f := nodes.instances[0].file
	assert.Assert(t, slices.Contains(f.Node.Services, service.Auth))
	assert.Assert(t, !slices.Contains(f.Node.Services, service.Gateway))
	assert.Equal(t, f.HTTP, ":80")
	assert.Equal(t, f.HTTPS, ":443")
}

func TestGenesisYamlRefusesAConfigItCannotRead(t *testing.T) {
	fs, p := fixtures.VirtConfig()
	p = withCloud(t, fs, p, "auth: [1]\n")
	_, err := driveFor(p).genesisFile()
	assert.Assert(t, err != nil)
}

func TestConsoleOriginsAreTheCallbacksOrigins(t *testing.T) {
	assert.DeepEqual(t, consoleOrigins([]string{"https://console.example/cb", "https://console.example/other", "http://127.0.0.1:3000/x", "::"}),
		[]string{"https://console.example", "http://127.0.0.1:3000"})
}

func TestSporeDriveOwnsTheBuildSections(t *testing.T) {
	_, err := withBuild(map[string]any{service.Builder: map[string]any{}}, &cloudServices{trusted: true})
	assert.ErrorContains(t, err, "builder")
	kept, err := withBuild(map[string]any{"mail": 1}, &cloudServices{})
	assert.NilError(t, err)
	assert.DeepEqual(t, kept, map[string]any{"mail": 1})
}

// A deploy whose config lacks the genesis key hands nothing: Plan has refused it
// already, and the error says which key.
func TestAMissingGenesisKeyHandsNothing(t *testing.T) {
	fs, p := fixtures.VirtConfig()
	assert.NilError(t, fs.Remove("/keys/genesis.key"))
	_, err := driveFor(p).genesisFile()
	assert.ErrorContains(t, err, "cloud.keys.keyring."+config.GenesisKey)
}
