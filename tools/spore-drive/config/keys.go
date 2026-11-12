package config

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/spf13/afero"

	authService "github.com/taubyte/tau/services/auth"
)

// KeysParser is the cloud's own keys (D107): auth's token-signing key, password
// pepper and sealing key, files inside the config like the CA's, which every
// deploy seals into the init bundle. Generate mints the ones missing and never
// replaces a file; a user who has their own puts it at the path instead. A key
// is changed by replacing its file and deploying.
type KeysParser interface {
	// Names are the keys, by the vault name auth reads each by.
	Names() []string
	// Path is the file name is kept in, inside the config: what cloud.keys
	// names, or keys/<name>, which it is then set to.
	Path(name string) (string, error)
	Open(name string) (io.ReadCloser, error)
	// Read is name's value as the vault holds it: the signing key's ed25519
	// seed, read from a PKCS#8 PEM; the others' bytes, read from base64.
	Read(name string) ([]byte, error)
	// Generate mints every key whose file does not open.
	Generate() error
}

type keys leaf

func (c *cloud) Keys() KeysParser {
	return &keys{root: c.root, Query: c.Query.Get("keys")}
}

func (k *keys) Names() []string {
	return []string{authService.SigningSecret, authService.PepperSecret, authService.SealingSecret}
}

func (k *keys) Path(name string) (string, error) {
	var p string
	k.Query.Get(name).Value(&p)
	if p != "" {
		return p, nil
	}
	p = "keys/" + name
	return p, k.Query.Get(name).Set(p).Commit()
}

func (k *keys) Open(name string) (io.ReadCloser, error) {
	p, err := k.Path(name)
	if err != nil {
		return nil, err
	}
	return k.root.fs.Open(p)
}

func (k *keys) Read(name string) ([]byte, error) {
	p, err := k.Path(name)
	if err != nil {
		return nil, err
	}
	raw, err := afero.ReadFile(k.root.fs, p)
	if err != nil {
		return nil, err
	}
	if name != authService.SigningSecret {
		v, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil {
			return nil, fmt.Errorf("%s is not base64: %w", p, err)
		}
		return v, nil
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("%s is not PEM", p)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	priv, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s is not an ed25519 key", p)
	}
	return priv.Seed(), nil
}

func (k *keys) Generate() error {
	fresh, err := authService.NewKeys()
	if err != nil {
		return err
	}
	for _, name := range k.Names() {
		if r, err := k.Open(name); err == nil {
			r.Close()
			continue
		}
		file, err := encodeKey(name, fresh[name])
		if err != nil {
			return err
		}
		p, err := k.Path(name)
		if err != nil {
			return err
		}
		k.root.fs.MkdirAll(path.Dir(p), 0700)
		if err := afero.WriteFile(k.root.fs, p, file, 0600); err != nil {
			return err
		}
	}
	return nil
}

// encodeKey is a key's value as its file holds it.
func encodeKey(name string, v []byte) ([]byte, error) {
	if name != authService.SigningSecret {
		return []byte(base64.StdEncoding.EncodeToString(v) + "\n"), nil
	}
	if len(v) != ed25519.SeedSize {
		return nil, errors.New("not an ed25519 seed")
	}
	der, err := x509.MarshalPKCS8PrivateKey(ed25519.NewKeyFromSeed(v))
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}
