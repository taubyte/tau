package client

import (
	"crypto/rand"
	"encoding/base64"

	"github.com/taubyte/tau/services/keyring/client/tdh"
)

// GenerateGenesis makes a genesis key, as genesis.yaml carries it for the keyring:
// what whoever makes a cloud's genesis.yaml puts there.
func GenerateGenesis() (string, error) {
	raw, err := tdh.Group.RandomNonZeroScalar(rand.Reader).MarshalBinary()
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}
