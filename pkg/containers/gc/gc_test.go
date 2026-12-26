package gc

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// sweeps is a backend recording each sweep it was asked for, as its age, its
// reference and what it spares.
type sweeps struct {
	mu   sync.Mutex
	seen []string
	err  error
}

func (s *sweeps) Clean(_ context.Context, age time.Duration, reference string, spare ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, strings.Join(append([]string{age.String(), reference}, spare...), " "))
	return s.err
}

func (s *sweeps) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

// running is what is still run, or why that is not known.
type running struct {
	images []string
	err    error
}

func (r running) Spared(context.Context) ([]string, error) { return r.images, r.err }

// A SWEEP IS ITS AGE, ITS SCOPE AND WHAT IS STILL RUN, asked each time.
func TestASweepSparesWhatIsStillRun(t *testing.T) {
	backend := &sweeps{}
	c, err := New(backend, MaxAge(time.Hour), Reference("registry.tau.invalid/*"),
		Sparing(running{images: []string{"registry.tau.invalid/held:latest"}}))
	require.NoError(t, err)
	require.NoError(t, c.Sweep(t.Context()))
	require.Equal(t, []string{"1h0m0s registry.tau.invalid/* registry.tau.invalid/held:latest"}, backend.seen)

	plain, err := New(backend)
	require.NoError(t, err)
	require.NoError(t, plain.Sweep(t.Context()))
	require.Equal(t, DefaultMaxAge.String()+" ", backend.seen[1], "unscoped and sparing nothing, by default")
}

// WHAT IS STILL RUN NOT BEING KNOWN IS NO SWEEP: one made from part of the answer
// would remove an image something runs.
func TestASweepThatCannotTellWhatIsRunRemovesNothing(t *testing.T) {
	backend := &sweeps{}
	c, err := New(backend, Sparing(running{err: errors.New("the registry is unreachable")}))
	require.NoError(t, err)
	err = c.Sweep(t.Context())
	require.ErrorContains(t, err, "the registry is unreachable")
	require.Zero(t, backend.count(), "nothing was swept")
}

// A COLLECTOR SWEEPS EVERY INTERVAL, a failed sweep included, and stops when its
// context ends.
func TestACollectorSweepsEveryIntervalUntilItsContextEnds(t *testing.T) {
	backend := &sweeps{err: errors.New("no space left on device")}
	c, err := New(backend, Interval(time.Millisecond))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	require.Eventually(t, func() bool { return backend.count() >= 2 }, 5*time.Second, time.Millisecond,
		"a failed sweep does not stop the next")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the collector outlived its context")
	}
}

func TestACollectorNeedsAnInterval(t *testing.T) {
	_, err := New(&sweeps{}, Interval(0))
	require.ErrorContains(t, err, "sweeps without end")
}
