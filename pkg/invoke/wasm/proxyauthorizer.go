package wasm

import (
	"context"
	"errors"
	"fmt"

	"github.com/taubyte/tau/pkg/specs"

	"github.com/samyfodil/wazy/component"

	"github.com/taubyte/tau/pkg/invoke"
)

// proxyauthorizer.go is the host half of `taubyte:proxy-authorizer`, asked once per
// connection, before it is forwarded or routed. The whole question comes on every
// call, so instances stay pooled.

// WorldProxyAuthorizer is `implements: proxy-authorizer`.
const WorldProxyAuthorizer = specs.WorkloadBlockImplementsProxyAuthorizer

// connectionExport is fixed: a proxy names the function, not an export inside it.
const connectionExport = "authorize"

// The verdict variant's arms, in the order the WIT declares them.
const (
	connectionAllow uint32 = iota
	connectionRefuse
)

// ErrNotAProxyAuthorizer is a component answering in a shape this world lacks; never
// read as an allow, which would be a guard silently not guarding.
var ErrNotAProxyAuthorizer = errors.New("wasm: that component did not answer as a proxy authorizer")

// Authorize asks this instance whether one connection may be carried.
func (f *function) Authorize(ctx context.Context, conn *invoke.Connection) (*invoke.Verdict, error) {
	if f.world != WorldProxyAuthorizer {
		return nil, fmt.Errorf("%w: this is a %s and authorizes nothing", ErrUnsupportedWorld, f.world)
	}

	out, err := call(ctx, f.instance, f.export, connectionValue(conn))
	if err != nil {
		return nil, fmt.Errorf("wasm: calling %s: %w", f.export, err)
	}
	if len(out) != 1 {
		return nil, fmt.Errorf("%w: %s returned %d values", ErrNotAProxyAuthorizer, f.export, len(out))
	}
	return connectionVerdictFrom(out[0], f.export)
}

// connectionVerdictFrom lifts the world's `verdict` variant back.
func connectionVerdictFrom(value component.Value, export string) (*invoke.Verdict, error) {
	var variant *component.VariantValue
	switch v := value.(type) {
	case *component.VariantValue:
		variant = v
	case component.VariantValue:
		variant = &v
	default:
		return nil, fmt.Errorf("%w: %s answered with no verdict", ErrNotAProxyAuthorizer, export)
	}

	switch variant.Disc {
	case connectionAllow:
		return &invoke.Verdict{}, nil
	case connectionRefuse:
		// AN EMPTY REASON IS STILL A DECISION, exactly as it is for a router.
		why, _ := variant.Payload.(string)
		if why == "" {
			why = "the authorizer refused it"
		}
		return &invoke.Verdict{Refused: why}, nil
	}
	return nil, fmt.Errorf("%w: %s answered with arm %d", ErrNotAProxyAuthorizer, export, variant.Disc)
}
