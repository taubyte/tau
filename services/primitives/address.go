package primitives

import (
	"fmt"

	"github.com/taubyte/tau/pkg/invoke"
	primitivesv1 "github.com/taubyte/tau/pkg/proto/gen/tau/primitives/v1"
	"github.com/taubyte/tau/services/primitives/client"
)

// An address is parsed once, at the door, so every RPC applies the same check.

// address is one sync resource, in one environment of one project.
type address struct {
	project     string
	environment string
	id          string
	instance    string
}

func addressOf(ref *primitivesv1.Ref) address {
	return address{
		project:     ref.GetProject(),
		environment: ref.GetEnvironment(),
		id:          ref.GetId(),
		instance:    ref.GetInstance(),
	}
}

// addressFrom takes a grant's handle apart, by the client's reading of one.
func addressFrom(handle string) (address, error) {
	ref, err := client.RefOf(invoke.Grant{Handle: handle})
	if err != nil {
		return address{}, err
	}
	return addressOf(ref), nil
}

// valid refuses an address with a hole in it, as the client refuses a Ref: Spec.Prefix
// builds raft keys and queue names from these, and a cache's prefix carries the
// instance.
func (a address) valid() error { return client.Valid(a.ref()) }

// single refuses an instance outright, for a `sync`: the kind carries no `instances:`
// block, so an instance would mint undeclared, unbounded keyspaces.
func (a address) single() error {
	if a.instance != "" {
		return fmt.Errorf("%w: %s asks for instance %q", ErrInstanceUnserved, a.id, a.instance)
	}
	return nil
}

// grant is the address as a grant names it, for a call sent on to another node.
func (a address) grant() invoke.Grant {
	handle := a.project + "/" + a.environment + "/" + a.id
	if a.instance != "" {
		handle += "/" + a.instance
	}
	return invoke.Grant{Handle: handle}
}

func (a address) ref() *primitivesv1.Ref {
	return &primitivesv1.Ref{
		Project: a.project, Environment: a.environment, Id: a.id, Instance: a.instance,
	}
}
