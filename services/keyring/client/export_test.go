package client

import (
	"context"

	"connectrpc.com/connect"

	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
)

// What the tests running a real keyring, outside the package since the keyring
// imports its client, read of its insides.

var (
	ErrNoKey  = errNoKey
	WithClock = withClock
	KeyAAD    = keyAAD
	Best      = best
)

const (
	Recheck    = recheck
	Arrival    = arrival
	WaitingMax = waitingMax
)

func (c *Client) Offered(ctx context.Context) ([]*keyringv1.Ring, error) { return c.offered(ctx) }

// Health is whether the keyring's raft group has a leader, as the first node that
// answers says, or why none answered.
func (c *Client) Health(ctx context.Context) (bool, error) {
	healthy := false
	err := c.first(ctx, func(api keyringv1connect.KeyringServiceClient) error {
		res, err := api.Health(ctx, connect.NewRequest(&keyringv1.Empty{}))
		if err == nil {
			healthy = res.Msg.GetHealthy()
		}
		return err
	})
	return healthy, err
}

// Key is the newest copy of one version of ref, or ref's newest when v is 0, as
// the keyring holds it.
func (s *Secrets) Key(ctx context.Context, ref *keyringv1.KeyRef, v uint64) (*keyringv1.StoredKey, error) {
	return s.kr.key(ctx, ref, v, "")
}

// Hot is whether sk's key is held in memory.
func (s *Secrets) Hot(sk *keyringv1.StoredKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.hot[hotNameOf(sk)]
	return ok
}

// Release releases the copy sk names, as a rotation does.
func (c *Client) Release(ctx context.Context, sk *keyringv1.StoredKey) error {
	return c.release(ctx, sk)
}

// Unreleased is how many copies wait for their release to be answered.
func (s *Secrets) Unreleased() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.unreleased)
}

func (s *Secrets) ForgetIdle(ctx context.Context) { s.forgetIdle(ctx) }

// Cool forgets every key held in memory, and keeps the values opened with them.
func (s *Secrets) Cool() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, h := range s.hot {
		clear(h.key)
		delete(s.hot, name)
	}
}

// Held is how many values are held in memory.
func (s *Secrets) Held() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.values)
}

// OpenGenesisKey opens the key a genesis-sealed secret carries, nothing hot.
func (s *Secrets) OpenGenesisKey(ctx context.Context, sealed *keyringv1.Sealed) ([]byte, error) {
	return s.kr.openGenesis(ctx, &keyringv1.StoredKey{Ref: sealed.GetKey(), Ring: sealed.GetRing(), R: sealed.GetGenesisR(), Encrypted: sealed.GetGenesisKey()})
}

// Waiting is the places of the reads waiting for a version.
func (m *Minted[T]) Waiting() chan struct{} { return m.waiting }
