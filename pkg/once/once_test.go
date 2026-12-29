package once

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var errLost = errors.New("lost")

// counted is an attempt that counts its runs and answers the next number.
type counted struct{ runs atomic.Int32 }

func (c *counted) attempt(int) (int, error) { return int(c.runs.Add(1)), nil }

func TestAnIdThatSucceededIsAnsweredAndNotRunAgain(t *testing.T) {
	w := &Writes[int]{For: time.Minute}
	c := &counted{}

	for range 3 {
		v, err := w.Do(t.Context(), "a", c.attempt)
		require.NoError(t, err)
		require.Equal(t, 1, v)
	}
	require.EqualValues(t, 1, c.runs.Load())

	v, err := w.Do(t.Context(), "b", c.attempt)
	require.NoError(t, err)
	require.Equal(t, 2, v, "another id is another write")
}

func TestAFailedAttemptIsRunAgainFromWhatItLeft(t *testing.T) {
	w := &Writes[int]{For: time.Minute}

	var seen []int
	failing := func(last int) (int, error) {
		seen = append(seen, last)
		return last + 10, errLost
	}
	_, err := w.Do(t.Context(), "a", failing)
	require.ErrorIs(t, err, errLost)
	_, err = w.Do(t.Context(), "a", failing)
	require.ErrorIs(t, err, errLost)

	v, err := w.Do(t.Context(), "a", func(last int) (int, error) {
		seen = append(seen, last)
		return last + 1, nil
	})
	require.NoError(t, err)
	require.Equal(t, 21, v)
	require.Equal(t, []int{0, 10, 20}, seen)
}

func TestCallsWithOneIdRunOneAttemptAtATime(t *testing.T) {
	w := &Writes[int]{For: time.Minute}
	started, release := make(chan struct{}), make(chan struct{})
	var runs atomic.Int32
	slow := func(int) (int, error) {
		if runs.Add(1) == 1 {
			close(started)
			<-release
		}
		return 7, nil
	}

	var wg sync.WaitGroup
	answers := make(chan int, 4)
	wg.Go(func() {
		v, err := w.Do(t.Context(), "a", slow)
		require.NoError(t, err)
		answers <- v
	})
	<-started
	for range 3 {
		wg.Go(func() {
			v, err := w.Do(t.Context(), "a", slow)
			require.NoError(t, err)
			answers <- v
		})
	}
	close(release)
	wg.Wait()
	close(answers)

	for v := range answers {
		require.Equal(t, 7, v)
	}
	require.EqualValues(t, 1, runs.Load())
}

func TestAWaiterWhoseAttemptFailedRunsItsOwn(t *testing.T) {
	w := &Writes[int]{For: time.Minute}
	started, release := make(chan struct{}), make(chan struct{})
	first := func(int) (int, error) {
		close(started)
		<-release
		return 3, errLost
	}

	failed := make(chan error, 1)
	go func() {
		_, err := w.Do(t.Context(), "a", first)
		failed <- err
	}()
	<-started

	waited := make(chan int, 1)
	go func() {
		v, err := w.Do(t.Context(), "a", func(last int) (int, error) { return last + 1, nil })
		require.NoError(t, err)
		waited <- v
	}()
	close(release)

	require.ErrorIs(t, <-failed, errLost)
	require.Equal(t, 4, <-waited)
}

func TestAWaiterLeavesWhenItsCallerDoes(t *testing.T) {
	w := &Writes[int]{For: time.Minute}
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	go w.Do(t.Context(), "a", func(int) (int, error) {
		close(started)
		<-release
		return 1, nil
	})
	<-started

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := w.Do(ctx, "a", (&counted{}).attempt)
	require.ErrorIs(t, err, context.Canceled)
}

// kept says whether w still holds id once its clock reads now.
func kept[T any](w *Writes[T], id string, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.forget(now)
	_, ok := w.held[id]
	return ok
}

func TestAnIdIsForgottenOnceItsTimeIsUp(t *testing.T) {
	w := &Writes[int]{For: time.Minute}
	c := &counted{}

	_, err := w.Do(t.Context(), "a", c.attempt)
	require.NoError(t, err)
	require.True(t, kept(w, "a", time.Now()))
	require.False(t, kept(w, "a", time.Now().Add(time.Minute)))

	v, err := w.Do(t.Context(), "a", c.attempt)
	require.NoError(t, err)
	require.Equal(t, 2, v, "a forgotten id is a new write")
}

func TestTheZeroWritesKeepsNothingPastAnAttempt(t *testing.T) {
	var w Writes[int]
	c := &counted{}

	_, err := w.Do(t.Context(), "a", c.attempt)
	require.NoError(t, err)
	v, err := w.Do(t.Context(), "a", c.attempt)
	require.NoError(t, err)
	require.Equal(t, 2, v)
}

func TestAnIdTriedAgainIsKeptFromItsLastAttempt(t *testing.T) {
	w := &Writes[int]{For: time.Minute}

	_, err := w.Do(t.Context(), "a", func(int) (int, error) { return 1, errLost })
	require.ErrorIs(t, err, errLost)
	w.mu.Lock()
	first := w.ended[0].until
	w.mu.Unlock()
	// The clock moves on, so the second attempt ends after the first did.
	time.Sleep(time.Millisecond)
	_, err = w.Do(t.Context(), "a", func(last int) (int, error) { return last + 1, errLost })
	require.ErrorIs(t, err, errLost)

	require.True(t, kept(w, "a", first), "the first attempt's time is up, the second's is not")
	v, err := w.Do(t.Context(), "a", func(last int) (int, error) { return last + 1, nil })
	require.NoError(t, err)
	require.Equal(t, 3, v)
}

func TestAnAttemptThatPanicsIsAFailure(t *testing.T) {
	w := &Writes[int]{For: time.Minute}

	require.Panics(t, func() {
		w.Do(t.Context(), "a", func(int) (int, error) { panic("boom") })
	})

	c := &counted{}
	v, err := w.Do(t.Context(), "a", c.attempt)
	require.NoError(t, err)
	require.Equal(t, 1, v)
}
