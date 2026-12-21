package client

import (
	"context"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
)

// Admits decides whether a browser may attach to one instance of a bus.
//
// IT IS THE VOCABULARY'S OWN CONTROL and the only one this kind has. A bus with
// a `host:` is reachable from the internet; `instances:` is where the project
// says WHICH of them may exist and who decides — "the thing attaching is a
// BROWSER, so the instance name is the caller's, and the project has to have a
// point at which it says no". Without this, the only buses a cloud could serve
// were the ones that named nobody.
type Admits interface {
	// AdmitInstance runs the bus's validator for one instance. The handle is
	// the resolved resource; the settings are the compiled `instances:` block.
	//
	// THE METHOD IS NAMED FOR WHAT IT ADMITS rather than being a bare Admit,
	// for the reason KVs.OpenKV is: one type answers this and the tier's own
	// admission at once, and Go cannot have two methods of one name.
	AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error

	// AdmitRequest asks a gateway's guard whether one request may pass, and with
	// what ops. `at` names the FUNCTION the gateway declared.
	//
	// IT ANSWERS WITH A SET rather than a bool because a route to a bus needs
	// "may listen, may not send" to be sayable — an attachment is a standing
	// subscription, and granting it wholesale is not the same decision as
	// letting somebody read.
	AdmitRequest(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Admission, error)
}
