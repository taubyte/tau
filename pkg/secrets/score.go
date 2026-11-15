package secrets

import (
	"math"
	"time"

	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
)

// A client chooses the ring it stores a key in by score. More of a ring's members
// in the roster, against twice its threshold, is safer; a newer ring has had less
// time to leak.
const (
	memberWeight = 0.6
	ageWeight    = 0.4

	// ageScale is the age a ring's age score falls to 1/e at.
	ageScale = 7 * 24 * time.Hour

	// loneScore is a ring whose only live member is its threshold: usable, so a
	// one-node cloud still works, but the weakest there is.
	loneScore = 0.25
)

// score is how much a ring is worth choosing, from 0 to 1, as the node offering it
// sees it.
func score(r *keyringv1.Ring) float64 {
	threshold, live := r.GetThreshold(), r.GetLive()
	members := 0.0
	switch {
	case threshold == 0:
	case live == 1 && threshold == 1:
		members = loneScore
	default:
		members = min(1, float64(live)/float64(2*threshold))
	}
	age := time.Duration(max(r.GetAge(), 0))
	return memberWeight*members + ageWeight*math.Exp(-float64(age)/float64(ageScale))
}

// best is the ring most worth choosing; on a tie the first, which is the newest.
// Never the genesis ring: a key goes there only when no ring of the keyring can
// keep it.
func best(rings []*keyringv1.Ring) *keyringv1.Ring {
	var out *keyringv1.Ring
	for _, r := range rings {
		if r.GetGenesis() {
			continue
		}
		if out == nil || score(r) > score(out) {
			out = r
		}
	}
	return out
}
