package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"gotest.tools/v3/assert"

	authService "github.com/taubyte/tau/services/auth"
)

// Generate mints every key the cloud names, at its default path, recorded in the
// config, and each reads back as the value the vault holds.
func TestTheCloudsKeysAreGenerated(t *testing.T) {
	fs := afero.NewMemMapFs()
	p, err := New(fs, "/")
	assert.NilError(t, err)
	k := p.Cloud().Keys()
	for _, name := range k.Names() {
		_, err := k.Read(name)
		assert.Assert(t, err != nil, "%s read before it was generated", name)
	}

	assert.NilError(t, k.Generate())
	sizes := map[string]int{authService.SigningSecret: 32, authService.PepperSecret: authService.PepperSize, authService.SealingSecret: authService.SealingSize}
	for _, name := range k.Names() {
		v, err := k.Read(name)
		assert.NilError(t, err, name)
		assert.Equal(t, len(v), sizes[name], name)
		path, err := k.Path(name)
		assert.NilError(t, err)
		assert.Equal(t, path, "keys/"+name)
	}
	assert.NilError(t, p.Sync())
	cloud, err := afero.ReadFile(fs, "/cloud.yaml")
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(string(cloud), "pepper: keys/pepper"), string(cloud))
}

// A key a user put at its path is kept: Generate mints only what is missing.
func TestAKeyAUserProvidedIsKept(t *testing.T) {
	fs := afero.NewMemMapFs()
	assert.NilError(t, afero.WriteFile(fs, "/cloud.yaml", []byte("keys:\n    pepper: mine/pepper\n"), 0600))
	own := make([]byte, 48)
	rand.Read(own)
	assert.NilError(t, afero.WriteFile(fs, "/mine/pepper", []byte(base64.StdEncoding.EncodeToString(own)+"\n"), 0600))
	p, err := New(fs, "/")
	assert.NilError(t, err)

	assert.NilError(t, p.Cloud().Keys().Generate())
	got, err := p.Cloud().Keys().Read(authService.PepperSecret)
	assert.NilError(t, err)
	assert.DeepEqual(t, got, own)
	_, err = p.Cloud().Keys().Read(authService.SealingSecret)
	assert.NilError(t, err)
}

// A file that is not the key it is named as is refused, naming the file.
func TestAKeyFileOfTheWrongShapeIsRefused(t *testing.T) {
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	assert.NilError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(ec)
	assert.NilError(t, err)
	for name, c := range map[string]struct {
		key  string
		file []byte
		says string
	}{
		"not PEM":       {authService.SigningSecret, []byte("seed"), "is not PEM"},
		"not PKCS#8":    {authService.SigningSecret, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1}}), "keys/" + authService.SigningSecret},
		"not ed25519":   {authService.SigningSecret, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), "is not an ed25519 key"},
		"not base64":    {authService.PepperSecret, []byte("!!"), "is not base64"},
		"sealing as is": {authService.SealingSecret, []byte("%%%"), "is not base64"},
	} {
		fs := afero.NewMemMapFs()
		assert.NilError(t, afero.WriteFile(fs, "/keys/"+c.key, c.file, 0600))
		p, err := New(fs, "/")
		assert.NilError(t, err)
		_, err = p.Cloud().Keys().Read(c.key)
		assert.ErrorContains(t, err, c.says, name)
	}
}

// encodeKey refuses a signing key that is not an ed25519 seed.
func TestOnlyASeedEncodesAsTheSigningKey(t *testing.T) {
	_, err := encodeKey(authService.SigningSecret, []byte("short"))
	assert.ErrorContains(t, err, "not an ed25519 seed")
}
