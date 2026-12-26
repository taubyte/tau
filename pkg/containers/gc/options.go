package gc

import (
	"time"
)

type Option func(o *config) error

func Interval(t time.Duration) Option {
	return func(o *config) error {
		o.interval = t
		return nil
	}
}

func MaxAge(t time.Duration) Option {
	return func(o *config) error {
		o.maxAge = t
		return nil
	}
}

// Reference scopes the sweep to the images a reference pattern names. Without it
// the collector removes every image on the host old enough to qualify, including
// ones that have nothing to do with tau.
func Reference(ref string) Option {
	return func(o *config) error {
		o.reference = ref
		return nil
	}
}

// Sparing leaves, at each sweep, the images s names.
func Sparing(s Spared) Option {
	return func(o *config) error {
		o.spared = s
		return nil
	}
}
