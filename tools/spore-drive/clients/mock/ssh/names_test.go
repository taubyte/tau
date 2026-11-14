package ssh

import (
	"testing"

	"gotest.tools/v3/assert"

	"github.com/taubyte/tau/tools/spore-drive/randname"
)

// A host given no name draws one; with every name randname can draw taken, it
// still gets one of its own rather than refusing as a host that exists.
func TestAHostGivenNoNameNeverDrawsATakenOne(t *testing.T) {
	s := &Service{hosts: map[string]*hostInst{}}
	for range 100_000 {
		s.hosts[randname.Get()] = nil
	}
	name := s.unusedName()
	_, taken := s.hosts[name]
	assert.Assert(t, !taken, "drew %q, which a host already holds", name)
}
