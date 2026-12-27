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
	name := os.Getenv(FaultsEnv)
	if name == "" {
		return peer.NewMocknet(), "", nil
	}
	profile, err := peer.ProfileNamed(name)
	if err != nil {
		return nil, "", err
	}
	seed := drawn
	if s := os.Getenv(SeedEnv); s != "" {
		if seed, err = strconv.ParseUint(s, 10, 64); err != nil {
			return nil, "", fmt.Errorf("%s=%q is not a seed: %w", SeedEnv, s, err)
		}
	}
	h := fnv.New64a()
	h.Write([]byte(test))
	return peer.NewFaultyMocknet(profile, seed^h.Sum64()), fmt.Sprintf("%s=%s %s=%d", FaultsEnv, name, SeedEnv, seed), nil
}
