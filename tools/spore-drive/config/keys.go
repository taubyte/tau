package config

import (
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"

	"github.com/spf13/afero"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/cm"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// KeysParser is the keys a cloud's genesis.yaml carries, files inside the config
// like the CA's: the genesis key the keyring keeps, which Generate makes once and
// never replaces, and cm's domain key where v1 kept it, domain.validation.key, when
// the config names one, so claims a v1 cloud signed still prove; cm mints one
// otherwise. The cloud's own services mint every other key they hold.
type KeysParser interface {
	List() []Key
	// Path is the file k is kept in, inside the config: what the cloud's config
	// says, or the key's default, which it is then set to. An optional key the
	// config names no file for has none.
	Path(k Key) (string, error)
	Open(k Key) (io.ReadCloser, error)
	// Read is k's value as genesis.yaml carries it.
	Read(k Key) ([]byte, error)
	// Generate makes every key that is not optional whose file does not open.
	Generate() error
}

// Key is one key genesis.yaml carries: the service it is for, its name there, and
// how its file holds it: a PEM key, or text. An optional key is carried only when
// the config names its file.
type Key struct {
	Service  string
	Name     string
	PEM      bool
	Optional bool

	// at is where the cloud's config names its file, file the file when it
	// names none.
	at   []string
	file string
}

// GenesisKey is the name the genesis key is listed under.
const GenesisKey = "genesis"

type keys leaf

func (c *cloud) Keys() KeysParser {
	return &keys{root: c.root, Query: c.Query}
}

func (k *keys) List() []Key {
	return []Key{
		{Service: service.Keyring, Name: GenesisKey, at: []string{"keys", GenesisKey}, file: "keys/genesis.key"},
		{Service: cm.Name, Name: cm.DomainSecret, PEM: true, Optional: true, at: []string{"domain", "validation", "key", "private"}, file: "keys/dv_private.key"},
	}
}

func (k *keys) Path(key Key) (string, error) {
	q := k.Query
	for _, s := range key.at {
		q = q.Get(s)
	}
	var p string
	q.Value(&p)
	switch {
	case p != "":
		return p, nil
	case key.Optional:
		return "", fmt.Errorf("the config names no file for %s: %w", key.Name, fs.ErrNotExist)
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
	text := strings.TrimSpace(string(raw))
	if _, err := base64.StdEncoding.DecodeString(text); err != nil || text == "" {
		return nil, fmt.Errorf("%s is not base64: %w", p, err)
	}
	return []byte(text), nil
}

func (k *keys) Generate() error {
	for _, key := range k.List() {
		if key.Optional {
			continue
		}
		if r, err := k.Open(key); err == nil {
			r.Close()
			continue
		}
		fresh, err := keyring.GenerateGenesis()
		if err != nil {
			return err
		}
		p, err := k.Path(key)
		if err != nil {
			return err
		}
		k.root.fs.MkdirAll(path.Dir(p), 0700)
		if err := afero.WriteFile(k.root.fs, p, []byte(fresh+"\n"), 0600); err != nil {
			return err
		}
	}
	return nil
}
