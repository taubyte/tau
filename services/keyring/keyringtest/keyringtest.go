// Package keyringtest is the keyring on the network for the tests of services that
// seal under it: a real keyring node, found by discovery as the keyring is.
package keyringtest

import (
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring"
	"github.com/taubyte/tau/services/keyring/client"
)

// Keyring is a keyring node a test runs.
type Keyring struct {
	in *servicetest.Instance
	s  service.Service
}

// Option is how a test's keyring differs from a node's.
type Option []keyring.Option

// Rotating is a keyring making a ring every interval and a new version of a key at
// every store, its upkeep running ten times an interval.
func Rotating(every time.Duration) Option {
	return Option{keyring.WithRingEvery(every), keyring.WithMinInterval(0), keyring.WithReconcileEvery(every / 10)}
}

// Serve runs the keyring on in until the test ends. A genesis.File in carries is the
// genesis key it keeps.
func Serve(t testing.TB, in *servicetest.Instance, opts ...Option) *Keyring {
	t.Helper()
	var all []keyring.Option
	for _, o := range opts {
		all = append(all, o...)
	}
	s, err := keyring.New(in.For(t, service.Keyring), all...)
	if err != nil {
		t.Fatal(err)
	}
	in.Start(t, service.Keyring, s)
	return &Keyring{in: in, s: s}
}

// Ringed waits until the keyring offers a ring its nodes made, beside the genesis one.
func (k *Keyring) Ringed(t testing.TB) {
	t.Helper()
	nodes := client.New(k.in)
	defer nodes.Close()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if api, err := nodes.At(k.in.ID()); err == nil {
			res, err := api.Rings(t.Context(), connect.NewRequest(&keyringv1.Empty{}))
			if err == nil && slices.ContainsFunc(res.Msg.GetRings(), func(r *keyringv1.Ring) bool { return !r.GetGenesis() }) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("keyringtest: the keyring never made a ring")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Close stops the keyring for good, as when it loses its quorum.
func (k *Keyring) Close() error { return k.s.Close() }
