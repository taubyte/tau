package config

import (
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"gotest.tools/v3/assert"

	authService "github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/services/cm"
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

// Generate mints every key the cloud names, at its default path, recorded in the
// config, and each reads back as the value its service parses.
func TestTheCloudsKeysAreGenerated(t *testing.T) {
	fs := afero.NewMemMapFs()
	p, err := New(fs, "/")
	assert.NilError(t, err)
	k := p.Cloud().Keys()
	for _, key := range k.List() {
		_, err := k.Read(key)
		assert.Assert(t, err != nil, "%s read before it was generated", key.Name)
	}

	assert.NilError(t, k.Generate())
	paths := map[string]string{
		authService.SigningSecret: "keys/auth/signing-key",
		authService.PepperSecret:  "keys/auth/pepper",
		authService.SealingSecret: "keys/auth/sealing-key",
		cm.DomainSecret:           "keys/dv_private.key",
	}
	for _, key := range k.List() {
		v, err := k.Read(key)
		assert.NilError(t, err, key.Name)
		assert.Assert(t, len(v) >= 32, key.Name)
		path, err := k.Path(key)
		assert.NilError(t, err)
		assert.Equal(t, path, paths[key.Name])
	}
	pepper, err := k.Read(keyNamed(t, p, authService.PepperSecret))
	assert.NilError(t, err)
	assert.Equal(t, len(pepper), authService.PepperSize)
	sealing, err := k.Read(keyNamed(t, p, authService.SealingSecret))
	assert.NilError(t, err)
	assert.Equal(t, len(sealing), authService.SealingSize)

	assert.NilError(t, p.Sync())
	cloud, err := afero.ReadFile(fs, "/cloud.yaml")
	assert.NilError(t, err)
	for _, want := range []string{"pepper: keys/auth/pepper", "private: keys/dv_private.key"} {
		assert.Assert(t, strings.Contains(string(cloud), want), string(cloud))
	}
}

// A key a user put at its path is kept: Generate mints only what is missing, and
// a v1 config's domain validation key is cm's.
func TestAKeyAUserProvidedIsKept(t *testing.T) {
	fs := afero.NewMemMapFs()
	assert.NilError(t, afero.WriteFile(fs, "/cloud.yaml", []byte("domain:\n    validation:\n        key:\n            private: keys/dv.pem\nkeys:\n    auth:\n        pepper: mine/pepper\n"), 0600))
	own := make([]byte, 48)
	rand.Read(own)
	assert.NilError(t, afero.WriteFile(fs, "/mine/pepper", []byte(base64.StdEncoding.EncodeToString(own)+"\n"), 0600))
	dv, err := cm.NewDomainKey()
	assert.NilError(t, err)
	assert.NilError(t, afero.WriteFile(fs, "/keys/dv.pem", dv, 0600))
	p, err := New(fs, "/")
	assert.NilError(t, err)

	assert.NilError(t, p.Cloud().Keys().Generate())
	got, err := p.Cloud().Keys().Read(keyNamed(t, p, authService.PepperSecret))
	assert.NilError(t, err)
	assert.DeepEqual(t, got, own)
	got, err = p.Cloud().Keys().Read(keyNamed(t, p, cm.DomainSecret))
	assert.NilError(t, err)
	assert.DeepEqual(t, got, dv)
	_, err = p.Cloud().Keys().Read(keyNamed(t, p, authService.SealingSecret))
	assert.NilError(t, err)
}

// A file that is not the key it is named as is refused, naming the file.
func TestAKeyFileOfTheWrongShapeIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		key  string
		file string
		says string
	}{
		"signing not PEM": {authService.SigningSecret, "keys/auth/signing-key", "is not PEM"},
		"domain not PEM":  {cm.DomainSecret, "keys/dv_private.key", "is not PEM"},
		"pepper":          {authService.PepperSecret, "keys/auth/pepper", "is not base64"},
		"sealing":         {authService.SealingSecret, "keys/auth/sealing-key", "is not base64"},
	} {
		fs := afero.NewMemMapFs()
		assert.NilError(t, afero.WriteFile(fs, "/"+c.file, []byte("!!"), 0600))
		p, err := New(fs, "/")
		assert.NilError(t, err)
		_, err = p.Cloud().Keys().Read(keyNamed(t, p, c.key))
		assert.ErrorContains(t, err, c.says, name)
		assert.ErrorContains(t, err, c.file, name)
	}
}
