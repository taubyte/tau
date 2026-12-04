package warp

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/taubyte/tau/pkg/invoke"
)

// interrupter is an engine a deadline can stop mid-call, from any goroutine.
type interrupter interface {
	Interrupt()
}

// slot is what an instance is whatever its language: one caller at a time, a
// deadline that interrupts the engine, and retirement once a call fails.
type slot struct {
	name    string
	timeout time.Duration
	engine  interrupter

	// gate is held by whatever uses the engine: a request, the work it left
	// running, or Close, which takes it for good. alarm is used under it.
	gate  chan struct{}
	alarm alarm

	// life ends when Close starts, and ends whatever holds the gate with it.
	life    context.Context
	end     context.CancelFunc
	closing sync.Once

	// dead is why this instance serves nothing more. It is read and written
	// under the gate.
	dead error
}

func newSlot(spec invoke.Spec) slot {
	life, end := context.WithCancel(context.Background())
	return slot{name: spec.Name, timeout: timeoutOf(spec), gate: make(chan struct{}, 1), life: life, end: end}
}

// enter takes the gate: one request at a time, whatever concurrency the spec
// asks for, since an engine is used from one goroutine at a time.
func (s *slot) enter(ctx context.Context) error {
	select {
	case s.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-s.life.Done():
		return fmt.Errorf("%w: %s is closed", invoke.ErrNotServable, s.name)
	}
	if s.life.Err() != nil {
		<-s.gate
		return fmt.Errorf("%w: %s is closed", invoke.ErrNotServable, s.name)
	}
	if s.dead != nil {
		<-s.gate
		return fmt.Errorf("%w: %w", invoke.ErrNotServable, s.dead)
	}
	return nil
}

// release gives the gate back. A call that failed retires the instance: an
// engine interrupted mid-mutation is not reused, and an interrupt that lands
// after the call would kill the next one.
func (s *slot) release(err error) error {
	if err != nil {
		s.dead = err
	}
	<-s.gate
	return err
}

// shut ends whatever is running and takes the gate for good. It reports
// whether this is the first call, the one that closes the engine.
func (s *slot) shut() bool {
	first := false
	s.closing.Do(func() {
		first = true
		s.end()
		s.gate <- struct{}{}
	})
	return first
}

// deadlineOf is the caller's deadline or the spec's timeout, whichever is
// sooner.
func (s *slot) deadlineOf(ctx context.Context) time.Time {
	deadline := time.Now().Add(s.timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		return d
	}
	return deadline
}

// bound is ctx ended by the deadline and by Close.
func (s *slot) bound(ctx context.Context, deadline time.Time) (context.Context, func()) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	stop := context.AfterFunc(s.life, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// alarm interrupts the engine at the deadline, whatever is running in it. An
// instance has one, armed again for every call: an alarm that went off
// retires the instance, so it never goes off twice.
type alarm struct {
	timer *time.Timer
	fired chan struct{}
}

func (s *slot) arm(deadline time.Time) *alarm {
	a := &s.alarm
	if a.timer != nil {
		a.timer.Reset(time.Until(deadline))
		return a
	}
	a.fired = make(chan struct{})
	a.timer = time.AfterFunc(time.Until(deadline), func() {
		s.engine.Interrupt()
		close(a.fired)
	})
	return a
}

// disarm reports whether the alarm went off, and once it has, waits for its
// interrupt to land, so nothing reaches the engine after the gate is given back.
func (a *alarm) disarm() bool {
	if a.timer.Stop() {
		return false
	}
	<-a.fired
	return true
}
