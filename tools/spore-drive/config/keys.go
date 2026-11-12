package config

import (
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/spf13/afero"

	authService "github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/services/cm"
)

// KeysParser is the cloud's own keys (D107): auth's token-signing key, password
// pepper and sealing key under cloud.keys, and cm's domain key where v1 kept it,
// domain.validation.key; files inside the config like the CA's, which every
// deploy seals into the init bundle. Generate mints the ones missing and never
// replaces a file; a user who has their own puts it at the path instead. A key
// is changed by replacing its file and deploying.
type KeysParser interface {
	List() []Key
	// Path is the file k is kept in, inside the config: what the cloud's
	// config says, or the key's default, which it is then set to.
	Path(k Key) (string, error)
	Open(k Key) (io.ReadCloser, error)
	// Read is k's value as the vault holds it.
	Read(k Key) ([]byte, error)
	// Generate mints every key whose file does not open.
	Generate() error
}

// Key is one of the cloud's keys: the service whose cloud scope of the vault
// keeps it, its name there, and how its file holds it: a PEM key as the vault
// holds it, any other in base64.
type Key struct {
	Service string
	Name    string
	PEM     bool

	// at is where the cloud's config names its file, file the file when it
	// names none.
	at   []string
	file string
}

type keys leaf

func (c *cloud) Keys() KeysParser {
	return &keys{root: c.root, Query: c.Query}
}

func (k *keys) List() []Key {
	auth := func(name string, isPEM bool) Key {
		return Key{Service: authService.VaultService, Name: name, PEM: isPEM, at: []string{"keys", authService.VaultService, name}, file: path.Join("keys", authService.VaultService, name)}
	}
	return []Key{
		auth(authService.SigningSecret, true),
		auth(authService.PepperSecret, false),
		auth(authService.SealingSecret, false),
		{Service: cm.VaultService, Name: cm.DomainSecret, PEM: true, at: []string{"domain", "validation", "key", "private"}, file: "keys/dv_private.key"},
	}
}

func (k *keys) Path(key Key) (string, error) {
	q := k.Query
	for _, s := range key.at {
		q = q.Get(s)
	}
	var p string
	q.Value(&p)
	if p != "" {
		return p, nil
	}
	return key.file, q.Set(key.file).Commit()
}

func (k *keys) Open(key Key) (io.ReadCloser, error) {
	p, err := k.Path(key)
	if err != nil {
		return nil, err
	}
	return k.root.fs.Open(p)
}

func (k *keys) Read(key Key) ([]byte, error) {
	p, err := k.Path(key)
	if err != nil {
		return nil, err
	}
	raw, err := afero.ReadFile(k.root.fs, p)
	if err != nil {
		return nil, err
	}
	if key.PEM {
		if block, _ := pem.Decode(raw); block == nil {
			return nil, fmt.Errorf("%s is not PEM", p)
		}
		return raw, nil
	}
	v, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, fmt.Errorf("%s is not base64: %w", p, err)
	}
	return v, nil
}

func (k *keys) Generate() error {
	fresh, err := authService.NewKeys()
	if err != nil {
		return err
	}
	if fresh[cm.DomainSecret], err = cm.NewDomainKey(); err != nil {
		return err
	}
	for _, key := range k.List() {
		if r, err := k.Open(key); err == nil {
			r.Close()
			continue
		}
		file := fresh[key.Name]
		if !key.PEM {
			file = []byte(base64.StdEncoding.EncodeToString(file) + "\n")
		}
		p, err := k.Path(key)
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
