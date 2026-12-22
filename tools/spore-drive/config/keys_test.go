package config

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"gotest.tools/v3/assert"

	"github.com/taubyte/tau/services/cm"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

func keyNamed(t *testing.T, p Parser, name string) Key {
	t.Helper()
	for _, k := range p.Cloud().Keys().List() {
		if k.Name == name {
			return k
		}
	}
	t.Fatalf("no key %s", name)
	return Key{}
}

// Generate makes the genesis key at its default path, recorded in the config; the
// domain key is the config's to name, and nothing is made or recorded for it.
func TestTheGenesisKeyIsGenerated(t *testing.T) {
	fsys := afero.NewMemMapFs()
	p, err := New(fsys, "/")
	assert.NilError(t, err)
	k := p.Cloud().Keys()
	genesisKey := keyNamed(t, p, GenesisKey)
	_, err = k.Read(genesisKey)
	assert.Assert(t, err != nil, "the genesis key read before it was generated")

	assert.NilError(t, k.Generate())
	v, err := k.Read(genesisKey)
	assert.NilError(t, err)
	assert.Assert(t, len(v) > 0)
	path, err := k.Path(genesisKey)
	assert.NilError(t, err)
	assert.Equal(t, path, "keys/genesis.key")
	assert.NilError(t, k.Generate())
	again, err := k.Read(genesisKey)
	assert.NilError(t, err)
	assert.DeepEqual(t, again, v)

	domain := keyNamed(t, p, cm.DomainSecret)
	assert.Assert(t, domain.Optional)
	_, err = k.Read(domain)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	_, err = k.Open(domain)
	assert.ErrorIs(t, err, fs.ErrNotExist)

	assert.NilError(t, p.Sync())
	cloud, err := afero.ReadFile(fsys, "/cloud.yaml")
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(string(cloud), "genesis: keys/genesis.key"), string(cloud))
	assert.Assert(t, !strings.Contains(string(cloud), "dv_private"), "a domain key nobody brought was named: %s", cloud)
}

// A key a user put at its path is kept, and a v1 config's domain validation key is
// what cm gets.
func TestAKeyAUserProvidedIsKept(t *testing.T) {
	fsys := afero.NewMemMapFs()
	assert.NilError(t, afero.WriteFile(fsys, "/cloud.yaml", []byte("domain:\n    validation:\n        key:\n            private: keys/dv.pem\nkeys:\n    genesis: mine/genesis\n"), 0600))
	own, err := keyring.GenerateGenesis()
	assert.NilError(t, err)
	assert.NilError(t, afero.WriteFile(fsys, "/mine/genesis", []byte(own+"\n"), 0600))
	dv, err := cm.NewDomainKey()
	assert.NilError(t, err)
	assert.NilError(t, afero.WriteFile(fsys, "/keys/dv.pem", dv, 0600))
	p, err := New(fsys, "/")
	assert.NilError(t, err)

	assert.NilError(t, p.Cloud().Keys().Generate())
	got, err := p.Cloud().Keys().Read(keyNamed(t, p, GenesisKey))
	assert.NilError(t, err)
	assert.Equal(t, string(got), own)
	got, err = p.Cloud().Keys().Read(keyNamed(t, p, cm.DomainSecret))
	assert.NilError(t, err)
	assert.DeepEqual(t, got, dv)
}

// A file that is not the key it is named as is refused, naming the file.
func TestAKeyFileOfTheWrongShapeIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		key, cloud, file, says string
	}{
		"genesis not base64": {GenesisKey, "", "keys/genesis.key", "is not base64"},
		"domain not PEM":     {cm.DomainSecret, "domain:\n    validation:\n        key:\n            private: keys/dv.pem\n", "keys/dv.pem", "is not PEM"},
	} {
		fsys := afero.NewMemMapFs()
		if c.cloud != "" {
			assert.NilError(t, afero.WriteFile(fsys, "/cloud.yaml", []byte(c.cloud), 0600))
		}
		assert.NilError(t, afero.WriteFile(fsys, "/"+c.file, []byte("!!"), 0600))
		p, err := New(fsys, "/")
		assert.NilError(t, err)
		_, err = p.Cloud().Keys().Read(keyNamed(t, p, c.key))
		assert.ErrorContains(t, err, c.says, name)
		assert.ErrorContains(t, err, c.file, name)
	}
}
