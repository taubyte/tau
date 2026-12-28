// Package peertest gives a test a network of mock nodes of its own.
package peertest

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"os"
	"strconv"
	"testing"

	"github.com/taubyte/tau/p2p/peer"
)

// The environment a run's networks take their faults from: a profile's name, and
// the seed its faults are drawn from. A run that names no seed draws one.
const (
	FaultsEnv = "TAU_FAULTS"
	SeedEnv   = "TAU_FAULTS_SEED"
)

// drawn is the run's seed when the environment names none.
var drawn = func() uint64 {
	var b [8]byte
	rand.Read(b[:])
	return binary.LittleEndian.Uint64(b[:])
}()

// Net is a network for t, closed when t ends. Only the nodes made on it reach
// each other, so a test hands it to whatever makes its nodes.
//
// When TAU_FAULTS names a profile, the network injects its faults, drawn from
// TAU_FAULTS_SEED and the test's name, and the test logs both: setting them again
// replays the test's faults.
func Net(t testing.TB) *peer.Mocknet {
	m, replay, err := network(t.Name())
	if err != nil {
		t.Fatal(err)
	}
	if replay != "" {
		t.Logf("network faults: %s", replay)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

// network is test's network, as the environment has it, and how to replay its
// faults.
func network(test string) (*peer.Mocknet, string, error) {
	f, named, err := Environment()
	if err != nil {
		return nil, "", err
	}
	if !named {
		return peer.NewMocknet(), "", nil
	}
	return peer.NewFaultyMocknet(f.Profile, f.For(test)), f.String(), nil
}

// Faulting is the faults a run's environment names: a profile, and the run's seed.
type Faulting struct {
	Profile peer.Profile
	Seed    uint64
}

// Environment is the faults the run's environment names; named is false when it
// names none. A run that names no seed has one drawn for the whole run.
func Environment() (f Faulting, named bool, err error) {
	name := os.Getenv(FaultsEnv)
	if name == "" {
		return Faulting{}, false, nil
	}
	if f.Profile, err = peer.ProfileNamed(name); err != nil {
		return Faulting{}, false, err
	}
	f.Seed = drawn
	if s := os.Getenv(SeedEnv); s != "" {
		if f.Seed, err = strconv.ParseUint(s, 10, 64); err != nil {
			return Faulting{}, false, fmt.Errorf("%s=%q is not a seed: %w", SeedEnv, s, err)
		}
	}
	return f, true, nil
}

// For is the seed the network called name draws its faults from: each network draws
// its own, and the run's seed replays them all.
func (f Faulting) For(name string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(name))
	return f.Seed ^ h.Sum64()
}

// String is the environment that replays the faults.
func (f Faulting) String() string {
	return fmt.Sprintf("%s=%s %s=%d", FaultsEnv, f.Profile.Name, SeedEnv, f.Seed)
}
