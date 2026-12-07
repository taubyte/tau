package seer

import (
	"fmt"
	"testing"

	"github.com/taubyte/tau/pkg/fsys"
)

func fixtureFS(virtual bool, dir ...string) Option {
	path := ""
	if len(dir) != 0 {
		path = dir[0]
	}

	var newFs fsys.FS
	if virtual {
		newFs = fsys.Sub(fsys.NewMem(), path)
	} else {
		newFs = fsys.Dir(path)
	}

	return func(s *Seer) error {
		_, err := newFs.Stat("/")
		if err != nil {
			return fmt.Errorf("Opening repository failed with %w", err)
		}

		s.fs = newFs
		return nil
	}
}

// newTestSeer creates a Seer instance with VirtualFS using memfs for testing
func newTestSeer(t *testing.T) *Seer {
	t.Helper()
	seer, err := New(VirtualFS(fsys.NewMem(), "/"))
	if err != nil {
		t.Fatalf("Failed to create test seer: %v", err)
	}
	return seer
}
