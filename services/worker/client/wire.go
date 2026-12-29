package client

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/pkg/invoke"
	workerv1 "github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// Wire is the one code table. A target naming nothing is the caller's mistake (no
// other node answers differently); an unreachable manifests or a pool at capacity is
// the answering node's problem. A caller must tell them apart to neither retry a typo
// forever nor give up on a blip. Unavailable is only ever a node that ran nothing.
func Wire(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)

	// A workload that ran failed or decided nothing, whatever its failure wraps:
	// what it called may have been at capacity, and running it again elsewhere would
	// run it twice.
	case errors.Is(err, invoke.ErrRan), errors.Is(err, ErrNoOutcome):
		return connect.NewError(connect.CodeInternal, err)

	case errors.Is(err, ErrNoTarget):
		return connect.NewError(connect.CodeInvalidArgument, err)

	case errors.Is(err, manifests.ErrNotPublished),
		errors.Is(err, manifests.ErrNoObject),
		errors.Is(err, specs.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)

	// A deployment missing a piece (tier or artifact); another node will not fix it.
	case errors.Is(err, ErrNoRuntime),
		errors.Is(err, ErrAmbiguous),
		errors.Is(err, ErrNoArtifact),
		errors.Is(err, invoke.ErrNoRuntime):
		return connect.NewError(connect.CodeFailedPrecondition, err)

	case errors.Is(err, invoke.ErrAtCapacity):
		return connect.NewError(connect.CodeResourceExhausted, err)

	// A malformed pointer or object says the store is broken, not the deployment.
	case errors.Is(err, manifests.ErrMalformedPointer),
		errors.Is(err, specs.ErrBadIndex),
		errors.Is(err, specs.ErrNoObject),
		errors.Is(err, specs.ErrNoID):
		return connect.NewError(connect.CodeDataLoss, err)

	default:
		return connect.NewError(connect.CodeUnavailable, err)
	}
}

// sentinels are what a node's answer can name, under the code Wire gives each.
var sentinels = map[connect.Code][]error{
	connect.CodeInvalidArgument:    {ErrNoTarget},
	connect.CodeInternal:           {ErrNoOutcome},
	connect.CodeUnimplemented:      {ErrNoAdmission, ErrNoCrons, ErrNoFiles},
	connect.CodeNotFound:           {manifests.ErrNotPublished, manifests.ErrNoObject, specs.ErrNotFound},
	connect.CodeFailedPrecondition: {ErrNoRuntime, ErrAmbiguous, ErrNoArtifact, invoke.ErrNoRuntime},
	connect.CodeResourceExhausted:  {invoke.ErrAtCapacity},
	connect.CodeDataLoss:           {manifests.ErrMalformedPointer, specs.ErrBadIndex, specs.ErrNoObject, specs.ErrNoID},
}

// named is what a node said, in its words, as the sentinel among those given that
// its words begin with, or nil.
func named(said string, among []error) error {
	for _, s := range among {
		if rest, ok := strings.CutPrefix(said, s.Error()); ok {
			return fmt.Errorf("%w%s", s, rest)
		}
	}
	return nil
}

// Unwire turns a status back into the sentinel a local worker would return. It
// matches the message as well as the code, since several sentinels share a code.
func Unwire(err error) error {
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		return err
	}

	if s := named(cerr.Message(), sentinels[cerr.Code()]); s != nil {
		return s
	}

	// Two codes from the node say what happened there whatever the message says: a
	// workload it ran, and a budget spent there, perhaps by the workload.
	if connect.IsWireError(err) {
		switch cerr.Code() {
		case connect.CodeInternal:
			return fmt.Errorf("%w: %s", invoke.ErrRan, cerr.Message())
		case connect.CodeDeadlineExceeded:
			return fmt.Errorf("%w: %s", context.DeadlineExceeded, cerr.Message())
		}
	}
	return err
}

// TargetWire and TargetOf carry a target across the worker's protocol.
func TargetWire(t Target) *workerv1.Target {
	return &workerv1.Target{
		Project: t.Project, Environment: t.Environment,
		Scope: t.Scope, Kind: t.Kind, Name: t.Name,
	}
}

func TargetOf(t *workerv1.Target) Target {
	return Target{
		Project:     t.GetProject(),
		Environment: t.GetEnvironment(),
		Scope:       t.GetScope(),
		Kind:        t.GetKind(),
		Name:        t.GetName(),
	}
}

// ConnectionWire and ConnectionOf carry the connection every proxy call names.
func ConnectionWire(c *invoke.Connection) *workerv1.Connection {
	if c == nil {
		c = &invoke.Connection{}
	}
	return &workerv1.Connection{
		Source:     c.Source,
		Host:       c.Host,
		Protocol:   c.Protocol,
		Transport:  c.Transport,
		ServerName: c.ServerName,
	}
}

func ConnectionOf(c *workerv1.Connection) *invoke.Connection {
	return &invoke.Connection{
		Source:     c.GetSource(),
		Host:       c.GetHost(),
		Protocol:   c.GetProtocol(),
		Transport:  c.GetTransport(),
		ServerName: c.GetServerName(),
	}
}

// HeadersWire and HeadersOf carry a request's or a response's headers.
func HeadersWire(in map[string][]string) map[string]*workerv1.Headers {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]*workerv1.Headers, len(in))
	held := make([]workerv1.Headers, len(in))
	i := 0
	for name, values := range in {
		held[i].Values = values
		out[name] = &held[i]
		i++
	}
	return out
}

func HeadersOf(in map[string]*workerv1.Headers) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for name, v := range in {
		out[name] = v.GetValues()
	}
	return out
}
