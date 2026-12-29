package client

import (
	"context"
	"errors"
	"fmt"
	"io"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	storagev1 "github.com/taubyte/tau/pkg/proto/gen/tau/storage/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/storage/v1/storagev1connect"
)

// Protocol is the libp2p protocol id the storage service listens on.
var Protocol = rpc.Protocol(storagev1connect.StorageServiceName)

// UnderHeldMeta marks the one Unavailable that is the service's refusal rather than
// a node that could not be reached.
const UnderHeldMeta = "storage-under-held"

// chunkSize is how much of a put each message carries.
const chunkSize = 256 << 10

// Puts are puts carrying an id, as rpc.Retry.Repeat asks them.
type Puts struct{}

// Again reports whether a put carrying an id may be asked again under it: one that
// never reached the service, one whose answer was lost on the way back, one fewer
// nodes took than the cloud promises, or one the service answered Unavailable.
func (Puts) Again(err error) bool {
	return rpc.Unreached(err) || rpc.Lost(err) || errors.Is(err, ErrUnderHeld) || connect.CodeOf(err) == connect.CodeUnavailable
}

// Store is the store as a caller asks it: the service answers it in its own process,
// *Remote over the wire, and *Client picks a node.
type Store interface {
	// Put stores content as the next version of name, and returns once the
	// cloud's barrier of nodes hold it.
	Put(ctx context.Context, at Address, name string, o Object, content io.Reader) (Version, error)

	// Current is the newest version of name.
	Current(ctx context.Context, at Address, name string) (Version, error)

	// Versions is name's versions, newest first; a limit of zero is all of them.
	Versions(ctx context.Context, at Address, name string, limit int) ([]Version, error)

	// List is the current version of every live name beginning with prefix that
	// sorts after after, in name order; a limit of zero is all of them.
	List(ctx context.Context, at Address, prefix, after string, limit int) ([]Version, error)

	// Delete writes a tombstone over name.
	Delete(ctx context.Context, at Address, name string) (Version, error)

	// Size is the bytes the instance holds: the current version of every name, and
	// every older one its bucket keeps, none expired.
	Size(ctx context.Context, at Address) (uint64, error)

	// Read is the bytes under root, from whichever node holds them.
	Read(ctx context.Context, root string) (io.ReadCloser, error)
}

var (
	_ Store = (*Remote)(nil)
	_ Store = (*Client)(nil)
)

// Remote is one storage node. Any storage node takes any write; which one is the
// caller's routing question.
type Remote struct {
	conn *rpc.Client
	svc  storagev1connect.StorageServiceClient
}

func dial(h host.Host, at libp2ppeer.ID) (*Remote, error) {
	conn, err := rpc.NewClient(h, at, Protocol)
	if err != nil {
		return nil, err
	}
	return &Remote{conn: conn, svc: storagev1connect.NewStorageServiceClient(conn.HTTP(), conn.URL(), codec.Option())}, nil
}

// stores dials storage as a Store.
type stores struct{}

func (stores) Dial(h host.Host, id libp2ppeer.ID) (Store, error) { return dial(h, id) }

func (c *Remote) Close() error { c.conn.Close(); return nil }

// Put stores content as the next version of name, and returns once the cloud's
// barrier of nodes hold it.
func (c *Remote) Put(ctx context.Context, at Address, name string, o Object, content io.Reader) (Version, error) {
	stream := c.svc.Put(ctx)
	head := &storagev1.PutRequest{Part: &storagev1.PutRequest_Head{Head: &storagev1.PutHead{
		At: WireAddress(at), Name: []byte(name), ContentType: o.ContentType, Metadata: o.Metadata,
		Versioned: o.Versioned, ExpireMs: uint64(o.Expire.Milliseconds()), Id: o.ID,
	}}}
	if err := stream.Send(head); err != nil {
		return Version{}, c.closed(stream, err)
	}
	buf := make([]byte, chunkSize)
	var size uint64
	for {
		n, err := content.Read(buf)
		if n > 0 {
			if serr := stream.Send(&storagev1.PutRequest{Part: &storagev1.PutRequest_Chunk{Chunk: buf[:n]}}); serr != nil {
				return Version{}, c.closed(stream, serr)
			}
			size += uint64(n)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// A SOURCE THAT FAILS closes the stream without its end, which the
			// server refuses: only an end says the bytes before it are the object.
			stream.CloseAndReceive()
			return Version{}, err
		}
	}
	if err := stream.Send(&storagev1.PutRequest{Part: &storagev1.PutRequest_End{End: &storagev1.PutEnd{Size: size}}}); err != nil {
		return Version{}, c.closed(stream, err)
	}
	res, err := stream.CloseAndReceive()
	if err != nil {
		return Version{}, Unwire(err)
	}
	return VersionFromWire(at, name, res.Msg.GetVersion())
}

// closed is the server's answer to a stream that stopped taking sends, which is why
// it stopped.
func (c *Remote) closed(stream *connect.ClientStreamForClient[storagev1.PutRequest, storagev1.PutResponse], sent error) error {
	if _, err := stream.CloseAndReceive(); err != nil {
		return Unwire(err)
	}
	return sent
}

// Current is the newest version of name.
func (c *Remote) Current(ctx context.Context, at Address, name string) (Version, error) {
	res, err := c.svc.Current(ctx, connect.NewRequest(&storagev1.CurrentRequest{At: WireAddress(at), Name: []byte(name)}))
	if err != nil {
		return Version{}, Unwire(err)
	}
	return VersionFromWire(at, name, res.Msg.GetVersion())
}

// Versions is name's versions, newest first; a limit of zero is all of them.
func (c *Remote) Versions(ctx context.Context, at Address, name string, limit int) ([]Version, error) {
	res, err := c.svc.Versions(ctx, connect.NewRequest(&storagev1.VersionsRequest{At: WireAddress(at), Name: []byte(name), Limit: uint32(limit)}))
	if err != nil {
		return nil, Unwire(err)
	}
	out := make([]Version, 0, len(res.Msg.GetVersions()))
	for _, w := range res.Msg.GetVersions() {
		v, err := VersionFromWire(at, name, w)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// Delete writes a tombstone over name.
func (c *Remote) Delete(ctx context.Context, at Address, name string) (Version, error) {
	res, err := c.svc.Delete(ctx, connect.NewRequest(&storagev1.DeleteRequest{At: WireAddress(at), Name: []byte(name)}))
	if err != nil {
		return Version{}, Unwire(err)
	}
	return VersionFromWire(at, name, res.Msg.GetVersion())
}

// Size is the bytes the instance holds, every version its bucket keeps counted.
func (c *Remote) Size(ctx context.Context, at Address) (uint64, error) {
	res, err := c.svc.Size(ctx, connect.NewRequest(&storagev1.SizeRequest{At: WireAddress(at)}))
	if err != nil {
		return 0, Unwire(err)
	}
	return res.Msg.GetBytes(), nil
}

// List is the current version of every live name beginning with prefix that sorts
// after after, in name order.
func (c *Remote) List(ctx context.Context, at Address, prefix, after string, limit int) ([]Version, error) {
	res, err := c.svc.List(ctx, connect.NewRequest(&storagev1.ListRequest{
		At: WireAddress(at), Prefix: []byte(prefix), After: []byte(after), Limit: uint32(limit),
	}))
	if err != nil {
		return nil, Unwire(err)
	}
	out := make([]Version, 0, len(res.Msg.GetVersions()))
	for _, w := range res.Msg.GetVersions() {
		v, err := VersionFromWire(at, string(w.GetName()), w)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// Read is the bytes under root, from whichever node holds them.
func (c *Remote) Read(ctx context.Context, root string) (io.ReadCloser, error) {
	ctx, cancel := context.WithCancel(ctx)
	stream, err := c.svc.Read(ctx, connect.NewRequest(&storagev1.ReadRequest{RootCid: root}))
	if err != nil {
		cancel()
		return nil, Unwire(err)
	}
	r := &streamed{stream: stream, cancel: cancel}
	if !stream.Receive() {
		err := stream.Err()
		r.Close()
		if err != nil {
			return nil, Unwire(err)
		}
		r.done = true
		return r, nil
	}
	r.buf = stream.Msg().GetChunk()
	return r, nil
}

// streamed is a Read's chunks as one reader.
type streamed struct {
	stream *connect.ServerStreamForClient[storagev1.ReadResponse]
	cancel context.CancelFunc
	buf    []byte
	done   bool
}

func (r *streamed) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.done || !r.stream.Receive() {
			r.done = true
			if err := r.stream.Err(); err != nil {
				return 0, Unwire(err)
			}
			return 0, io.EOF
		}
		r.buf = r.stream.Msg().GetChunk()
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *streamed) Close() error {
	r.cancel()
	return r.stream.Close()
}

// Unwire is a status as the error it was sent as.
func Unwire(err error) error {
	var e *connect.Error
	switch {
	case connect.CodeOf(err) == connect.CodeNotFound:
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	case errors.As(err, &e) && e.Meta().Get(UnderHeldMeta) != "":
		return fmt.Errorf("%w: %w", ErrUnderHeld, err)
	}
	return err
}

// AddressOf is a wire address as an Address.
func AddressOf(w *storagev1.Address) (Address, error) {
	return NewAddress(w.GetProject(), w.GetEnvironment(), w.GetBucket(), w.GetInstance())
}

// WireAddress is a as it crosses the wire.
func WireAddress(a Address) *storagev1.Address {
	b := a.Bucket()
	return &storagev1.Address{Project: b.Project(), Environment: b.Environment(), Bucket: b.Name(), Instance: a.Instance()}
}

// WireVersion is v as it crosses the wire.
func WireVersion(v Version) *storagev1.Version {
	return &storagev1.Version{
		RootCid: v.Record.RootCID, Stamp: v.Stamp, Writer: v.Writer, Size: v.Record.Size,
		ContentType: v.Record.ContentType, Tombstone: v.Record.Tombstone,
		CreatedMs: v.Record.CreatedMS, Metadata: v.Record.Metadata, Name: []byte(v.Name),
		ExpiresMs: v.Record.ExpiresMS,
	}
}

// VersionFromWire is the wire's version of name at a.
func VersionFromWire(a Address, name string, w *storagev1.Version) (Version, error) {
	return NewVersion(a, name, w.GetStamp(), VersionRecord{
		RootCID: w.GetRootCid(), Size: w.GetSize(), ContentType: w.GetContentType(),
		Writer: w.GetWriter(), Tombstone: w.GetTombstone(), CreatedMS: w.GetCreatedMs(), Metadata: w.GetMetadata(),
		ExpiresMS: w.GetExpiresMs(),
	})
}

// Client is the storage service as a client on a node reaches it: the node itself
// when it runs storage, else a node its discovery finds.
type Client struct {
	node  taupeer.Node
	reach *rpc.Reacher[Store]
}

// New is the storage service as a client on n reaches it.
func New(n taupeer.Node) *Client {
	return &Client{node: n, reach: service.Reach(n, Protocol, stores{})}
}

// At is the storage node id.
func (r *Client) At(id libp2ppeer.ID) (*Remote, error) { return dial(r.node.Host(), id) }

func (r *Client) Put(ctx context.Context, at Address, name string, o Object, content io.Reader) (out Version, err error) {
	err = r.reach.Do(ctx, func(s Store) error {
		out, err = s.Put(ctx, at, name, o, content)
		return err
	})
	return out, err
}

func (r *Client) Current(ctx context.Context, at Address, name string) (out Version, err error) {
	err = r.reach.Repeat(ctx, rpc.Reads{}, func(ctx context.Context, s Store) error {
		out, err = s.Current(ctx, at, name)
		return err
	})
	return out, err
}

func (r *Client) Versions(ctx context.Context, at Address, name string, limit int) (out []Version, err error) {
	err = r.reach.Repeat(ctx, rpc.Reads{}, func(ctx context.Context, s Store) error {
		out, err = s.Versions(ctx, at, name, limit)
		return err
	})
	return out, err
}

func (r *Client) List(ctx context.Context, at Address, prefix, after string, limit int) (out []Version, err error) {
	err = r.reach.Repeat(ctx, rpc.Reads{}, func(ctx context.Context, s Store) error {
		out, err = s.List(ctx, at, prefix, after, limit)
		return err
	})
	return out, err
}

func (r *Client) Delete(ctx context.Context, at Address, name string) (out Version, err error) {
	err = r.reach.Do(ctx, func(s Store) error {
		out, err = s.Delete(ctx, at, name)
		return err
	})
	return out, err
}

func (r *Client) Size(ctx context.Context, at Address) (out uint64, err error) {
	err = r.reach.Repeat(ctx, rpc.Reads{}, func(ctx context.Context, s Store) error {
		out, err = s.Size(ctx, at)
		return err
	})
	return out, err
}

// Read is asked again until its stream opens. The stream outlives the call, so every
// attempt opens it on ctx rather than on the attempt's bound.
func (r *Client) Read(ctx context.Context, root string) (out io.ReadCloser, err error) {
	err = r.reach.Repeat(ctx, rpc.Reads{}, func(_ context.Context, s Store) error {
		out, err = s.Read(ctx, root)
		return err
	})
	return out, err
}

// Held is the storage node calls go to, and whether one is held.
func (r *Client) Held() (libp2ppeer.ID, bool) { return r.reach.At() }

// Close releases the stream to a storage node elsewhere, if one was opened.
func (r *Client) Close() error { return r.reach.Close() }
