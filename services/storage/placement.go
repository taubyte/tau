package storage

import (
	"fmt"

	"github.com/taubyte/tau/pkg/rendezvous"
)

// Binds pkg/rendezvous to storage's question over one peer set, the storage nodes
// discovery finds: which resource strings to name.

// indexResource is the HRW resource string for a shard's index, and blocksResource
// for one object's bytes. Two namespaces, so a bucket's index holders are unrelated
// to its byte holders and a bucket can exceed one node. Byte placement is per
// object; bitswap walks the DAG from the placement set.
func indexResource(shard uint16) string { return fmt.Sprintf("index/s%03d", shard) }

func blocksResource(rootCID string) (string, error) {
	if rootCID == "" {
		return "", fmt.Errorf("%w: an object with no root cid has no placement", ErrNotThisServicesRow)
	}
	return "blocks/" + rootCID, nil
}

// indexHolders is which nodes hold a shard's index.
func indexHolders(shard uint16, peers []rendezvous.Peer, r int) []string {
	return rendezvous.Desired(indexResource(shard), peers, r)
}

// blockHolders is which nodes hold an object's bytes.
func blockHolders(rootCID string, peers []rendezvous.Peer, r int) ([]string, error) {
	res, err := blocksResource(rootCID)
	if err != nil {
		return nil, err
	}
	return rendezvous.Desired(res, peers, r), nil
}
