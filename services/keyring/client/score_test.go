package client

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
)

func TestTheBestRingIsTheOneMostWorthChoosing(t *testing.T) {
	ring := func(id string, threshold, live uint32, age time.Duration) *keyringv1.Ring {
		return &keyringv1.Ring{Id: id, Threshold: threshold, Live: live, Age: age.Nanoseconds()}
	}
	assert.InDelta(t, 1.0, score(ring("a", 1, 2, 0)), 1e-9)
	assert.InDelta(t, 0.6*0.25+0.4, score(ring("a", 1, 1, 0)), 1e-9, "a lone peer is the weakest usable")
	assert.InDelta(t, 0.6*0.75+0.4, score(ring("a", 2, 3, 0)), 1e-9)
	assert.InDelta(t, 0.4, score(ring("a", 0, 3, 0)), 1e-9)
	assert.InDelta(t, 1.0, score(ring("a", 1, 2, -time.Hour)), 1e-9)
	assert.Greater(t, score(ring("a", 1, 2, time.Hour)), score(ring("a", 1, 2, 2*time.Hour)))

	assert.Equal(t, "newer", best([]*keyringv1.Ring{ring("older", 1, 2, time.Hour), ring("newer", 1, 2, 0), ring("lone", 1, 1, 0)}).GetId())
	assert.Equal(t, "first", best([]*keyringv1.Ring{ring("first", 1, 2, 0), ring("tie", 1, 2, 0)}).GetId())
	assert.Nil(t, best(nil))
}
