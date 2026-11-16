// Package genesis is genesis.yaml: what a node takes on its first boot and removes
// once its services have kept it. The keyring keeps the genesis key, and each of the
// cloud's own services the secrets it needs before it can make its own.
package genesis

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"gopkg.in/yaml.v3"
)

// Name is the file a node looks for in its root.
const Name = "genesis.yaml"

// Booted is the file a node's first boot leaves in its root once its services
// have started: a genesis.yaml found beside it is not the first boot's.
const Booted = "booted"

var (
	// ErrNoKey is a genesis.yaml without a genesis key.
	ErrNoKey = errors.New("genesis: no genesis key")
	// ErrBooted is a genesis.yaml in the root of a node that has booted before,
	// removed unread.
	ErrBooted = errors.New("genesis: this node has booted before")
)

// File is genesis.yaml.
type File struct {
	// Key is the cloud's genesis key, as keyring.GenerateGenesis makes one.
	Key string `yaml:"key"`
	// Secrets are what the cloud's own services need to start, under each
	// service's name.
	Secrets map[string]map[string]string `yaml:"secrets,omitempty"`

	path  string
	holds *holds
}

// holds counts the parts of a file held until they are kept, and closes done once
// none is.
type holds struct {
	mu   sync.Mutex
	held int
	done chan struct{}
}

// Take is the genesis.yaml in a node's root, read on its first boot; nil when there
// is none. Remove it once every part held from it is kept (AllKept), then Boot.
// One found after the first boot is removed unread, and Take says so with
// ErrBooted.
func Take(root string) (*File, error) {
	if root == "" {
		return nil, nil
	}
	path := filepath.Join(root, Name)
	booted, err := exists(filepath.Join(root, Booted))
	if err != nil {
		return nil, err
	}
	if booted {
		found, err := exists(path)
		if err != nil || !found {
			return nil, err
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("genesis: removing %s: %w", path, err)
		}
		return nil, fmt.Errorf("%w: %s was removed unread", ErrBooted, path)
	}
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

// Boot records that the node whose root this is has booted, so a genesis.yaml put
// there later is never taken.
func Boot(root string) error {
	if root == "" {
		return nil
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, Booted), nil, 0o600)
}

func exists(path string) (bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	}
	return false, err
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
	f := &File{holds: &holds{}}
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

// Holding is one service's part of a genesis.yaml, held until it is kept.
type Holding struct {
	on   *holds
	once sync.Once
}

// Hold is the secrets genesis.yaml carries for service, held until the Holding is
// kept: a node keeps the file until every part held from it is.
func (f *File) Hold(service string) (map[string]string, *Holding) {
	if f.holds != nil {
		f.holds.mu.Lock()
		f.holds.held++
		f.holds.mu.Unlock()
	}
	return f.Secrets[service], &Holding{on: f.holds}
}

// Kept says the part is kept. Only the first call counts.
func (h *Holding) Kept() {
	h.once.Do(func() {
		if h.on == nil {
			return
		}
		h.on.mu.Lock()
		defer h.on.mu.Unlock()
		if h.on.held--; h.on.held == 0 && h.on.done != nil {
			close(h.on.done)
		}
	})
}

// AllKept closes once every part held from f is kept, which is at once for a file
// nothing holds.
func (f *File) AllKept() <-chan struct{} {
	if f.holds == nil {
		return closed()
	}
	f.holds.mu.Lock()
	defer f.holds.mu.Unlock()
	if f.holds.held == 0 {
		return closed()
	}
	if f.holds.done == nil {
		f.holds.done = make(chan struct{})
	}
	return f.holds.done
}

func closed() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}
