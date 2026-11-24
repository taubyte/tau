package cm

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"

	"github.com/taubyte/tau/pkg/proto/codec"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// The names a project's resources answer on in the cloud's own zone. The compile
// derives each one's portion, "<label>.<project label>"; cm completes it with the
// zone and records who holds it.
//
// Each project asking for a name writes a key of its own,
// /name/generated/<fqdn>/<project>/<when>, and never writes it twice. The holder
// is the project whose first key is oldest, the project id breaking a tie, so every
// node reads the same holder from the same replicated keys.
//
// An answer is read on the asking node before the other nodes' asks have reached
// it, so it is not final: two projects asking for one name at once on two nodes
// are each told it is theirs, and once both asks have replicated the later one is
// refused on its next ask. That takes two project ids deriving one label. The
// holdings are a region's, as cm is, and a name is never released.
//
// The project is what the asking peer says it is: a check here refuses a name the
// project could not have been compiled to answer on, not a peer lying about who
// it asks for.

const generatedPrefix = "/name/generated/"

var (
	// ErrTaken is a generated name another project holds.
	ErrTaken = errors.New("cm: the name is another project's")

	// ErrNotGenerated is a name that is not under the label the cloud derives from
	// the asking project's id, or an ask for no project.
	ErrNotGenerated = errors.New("cm: the name is not the project's to ask for")
)

// allocate is the complete name of each of names, held for project.
func (s *Store) allocate(ctx context.Context, project string, names []string) ([]string, error) {
	id, err := asProject(project)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotGenerated, err)
	}
	label := schema.ProjectLabel(id)
	out := make([]string, 0, len(names))
	for _, name := range names {
		name = normal(name)
		if !schema.IsGeneratedHostOf(name, id) {
			return nil, fmt.Errorf("%w: %q is not a name under %s", ErrNotGenerated, name, label)
		}
		fqdn := name + "." + s.cfg.Zone
		if err := s.hold(ctx, fqdn, id); err != nil {
			return nil, err
		}
		out = append(out, fqdn)
	}
	return out, nil
}

// hold is nil once fqdn is project's: asked for by it before any other project.
func (s *Store) hold(ctx context.Context, fqdn, project string) error {
	holder, asked, err := s.holder(ctx, fqdn, project)
	if err != nil {
		return err
	}
	if !asked {
		key := fmt.Sprintf("%s%s/%s/%020d", generatedPrefix, fqdn, project, s.now().UnixNano())
		if err := s.db.Put(ctx, key, []byte(fqdn)); err != nil {
			return fmt.Errorf("cm: holding %s: %w", fqdn, err)
		}
		if holder, _, err = s.holder(ctx, fqdn, project); err != nil {
			return err
		}
	}
	if holder != project {
		return fmt.Errorf("%w: %s", ErrTaken, fqdn)
	}
	return nil
}

// holder is the project holding fqdn, and whether project has asked for it.
func (s *Store) holder(ctx context.Context, fqdn, project string) (string, bool, error) {
	prefix := generatedPrefix + fqdn + "/"
	keys, err := s.db.List(ctx, prefix)
	if err != nil {
		return "", false, fmt.Errorf("cm: listing who holds %s: %w", fqdn, err)
	}
	var holder, first string
	asked := false
	for _, k := range keys {
		who, at, ok := askOf(strings.TrimPrefix(k, prefix))
		if !ok {
			continue
		}
		asked = asked || who == project
		if holder == "" || at < first || (at == first && who < holder) {
			holder, first = who, at
		}
	}
	return holder, asked, nil
}

// askOf is the project and the stamp an ask's key ends in, or false for a key
// that is not one.
func askOf(rest string) (who, at string, ok bool) {
	who, at, ok = strings.Cut(rest, "/")
	if !ok || len(at) != 20 || strings.Trim(at, "0123456789") != "" {
		return "", "", false
	}
	if id, err := asProject(who); err != nil || id != who {
		return "", "", false
	}
	return who, at, true
}

func (h handler) Allocate(ctx context.Context, req *connect.Request[cmv1.AllocateRequest]) (*connect.Response[cmv1.Allocation], error) {
	fqdns, err := h.s.allocate(ctx, req.Msg.GetProject(), req.Msg.GetNames())
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&cmv1.Allocation{Fqdns: fqdns}), nil
}

// Allocator asks cm for a project's generated names, against whichever cm nodes
// answer.
type Allocator struct {
	*nodes
	locate Locator
}

// NewAllocator builds the allocator over the cm at finds, asked at call time.
func NewAllocator(h host.Host, at Locator) (*Allocator, error) {
	if h == nil {
		return nil, ErrNoHost
	}
	return &Allocator{nodes: newNodes(h), locate: at}, nil
}

// Allocate is the complete name of each of names, in order, held for project; the
// same on every ask, or ErrTaken for one another project holds.
func (a *Allocator) Allocate(ctx context.Context, project string, names []string) ([]string, error) {
	targets := a.locate.Peers()
	if len(targets) == 0 {
		return nil, ErrNoPeers
	}
	var errs []error
	for _, p := range targets {
		conn, err := a.conn(p)
		if err == nil {
			svc := cmv1connect.NewAllocatorServiceClient(conn.HTTP(), conn.URL(), codec.Option())
			var res *connect.Response[cmv1.Allocation]
			if res, err = svc.Allocate(ctx, connect.NewRequest(&cmv1.AllocateRequest{Project: project, Names: names})); err == nil {
				if got := res.Msg.GetFqdns(); len(got) == len(names) {
					return got, nil
				}
				err = fmt.Errorf("cm: %d names allocated of %d asked", len(res.Msg.GetFqdns()), len(names))
			}
			if refused := refusedWith(err); refused != nil {
				return nil, refused
			}
		}
		errs = append(errs, fmt.Errorf("%s: %w", p, err))
	}
	return nil, errors.Join(errs...)
}

// refusedWith is the refusal an allocation came back with, as cm said it; nil for
// a node that did not answer.
func refusedWith(err error) error {
	var refused *connect.Error
	if !errors.As(err, &refused) {
		return nil
	}
	for _, sentinel := range []error{ErrTaken, ErrNotGenerated} {
		if msg, ok := strings.CutPrefix(refused.Message(), sentinel.Error()); ok {
			return fmt.Errorf("%w%s", sentinel, msg)
		}
	}
	return nil
}
