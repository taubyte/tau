// Package genesis is genesis.yaml: what a node takes on its first boot and removes
// once its services have kept it. The keyring keeps the genesis key, and each of the
// cloud's own services the secrets it needs before it can make its own.
package genesis

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Name is the file a node looks for in its root.
const Name = "genesis.yaml"

// ErrNoKey is a genesis.yaml without a genesis key.
var ErrNoKey = errors.New("genesis: no genesis key")

// File is genesis.yaml.
type File struct {
	// Key is the cloud's genesis key, as keyring.GenerateGenesis makes one.
	Key string `yaml:"key"`
	// Secrets are what the cloud's own services need to start, under each
	// service's name.
	Secrets map[string]map[string]string `yaml:"secrets,omitempty"`

	path string
}

// Take is the genesis.yaml in a node's root, read on the boot that finds it; nil
// when there is none. Remove it once the node's services have kept what it carries.
func Take(root string) (*File, error) {
	if root == "" {
		return nil, nil
	}
	path := filepath.Join(root, Name)
	f, err := Read(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	}
	f.path = path
	return f, nil
}

// Remove deletes the genesis.yaml f was taken from.
func (f *File) Remove() error {
	if err := os.Remove(f.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("genesis: removing %s: %w", f.path, err)
	}
	return nil
}

// Read is the genesis.yaml at path; os.ErrNotExist when there is none.
func Read(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f := new(File)
	if err := yaml.Unmarshal(data, f); err != nil {
		return nil, fmt.Errorf("genesis: %s: %w", path, err)
	}
	if f.Key == "" {
		return nil, fmt.Errorf("%w in %s", ErrNoKey, path)
	}
	return f, nil
}

// Encode is f as genesis.yaml holds it.
func (f File) Encode() ([]byte, error) {
	if f.Key == "" {
		return nil, ErrNoKey
	}
	return yaml.Marshal(f)
}

// Write puts f at path, readable by its owner only.
func (f File) Write(path string) error {
	data, err := f.Encode()
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// For is the secrets genesis.yaml carries for one service.
func (f *File) For(service string) map[string]string { return f.Secrets[service] }
