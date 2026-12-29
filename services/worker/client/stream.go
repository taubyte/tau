package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"google.golang.org/protobuf/encoding/protodelim"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	workerv1 "github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1"
	"github.com/taubyte/tau/pkg/specs"
)

// The connect RPC is unary, which a proxy cannot use: it carries unparsed bytes both
// ways for as long as the socket is open. So this is a second protocol on the same
// host: a length-delimited `Open` header (worker.proto, via protodelim), an `Opened`
// answer, then only the workload's bytes. `Opened` says whether another node is worth
// trying, which a closed stream cannot.

// StreamProtocol is the raw half of the worker, derived from Protocol with a suffix.
var StreamProtocol = protocol.ID(string(Protocol) + "/stream")

// ErrNoConnection is a target that could not be given a connection. It carries
// what the far node said.
var ErrNoConnection = errors.New("worker: that workload gave no connection")

// ErrUnreachableNode is a node that could not give this connection but another
// might. It is the sentinel placement retries on.
var ErrUnreachableNode = errors.New("worker: that node could not reach the workload")

// errNotReached is a connection whose Open never reached the node: it could not be
// dialled, or it refused the protocol. It opened nothing.
var errNotReached = errors.New("worker: that node was not reached")

// ByteReader gives protodelim the ByteReader it needs. It must not buffer past the
// header, or the splice's first bytes are swallowed.
func ByteReader(r io.Reader) protodelim.Reader { return &byteReader{r: r} }

type byteReader struct {
	r   io.Reader
	one [1]byte
}

func (b *byteReader) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *byteReader) ReadByte() (byte, error) {
	if _, err := io.ReadFull(b.r, b.one[:]); err != nil {
		return 0, err
	}
	return b.one[0], nil
}

// dialWorkload opens a connection to a workload on the peer given. This protocol is
// not connect, so there is no node client to hang it on.
func dialWorkload(ctx context.Context, n taupeer.Node, at libp2ppeer.ID, t specs.Address, port string) (net.Conn, error) {
	conn, err := rpc.DialConn(ctx, n.Host(), at, StreamProtocol)
	if err != nil {
		if ctx.Err() == nil {
			err = fmt.Errorf("%w: %w", errNotReached, err)
		}
		return nil, fmt.Errorf("worker: dialling %s: %w", at, err)
	}

	if _, err := protodelim.MarshalTo(conn, &workerv1.Open{Target: TargetWire(t), Port: port}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("worker: opening %s/%s: %w", t.Kind, t.Name, refused(err))
	}

	var opened workerv1.Opened
	if err := protodelim.UnmarshalFrom(ByteReader(conn), &opened); err != nil {
		conn.Close()
		return nil, fmt.Errorf("worker: opening %s/%s: %w", t.Kind, t.Name, refused(err))
	}
	if !opened.GetOk() {
		conn.Close()
		err := fmt.Errorf("%w: %w", ErrNoConnection, refusal(opened.GetError()))
		if opened.GetUnreachable() {
			// The shape placement already retries on.
			return nil, fmt.Errorf("%w: %w", ErrUnreachableNode, err)
		}
		return nil, err
	}
	return conn, nil
}

// refusal is why a node gave no connection, as the sentinel a local worker would
// return. `Opened` carries no code, so every sentinel is a candidate.
func refusal(why string) error {
	for _, among := range sentinels {
		if s := named(why, among); s != nil {
			return s
		}
	}
	return errors.New(why)
}

// refused is err, met sending an Open or reading its answer, as not reached when it
// is the node refusing the protocol. Any other may have come after the Open arrived.
func refused(err error) error {
	if rpc.Refused(err) {
		return fmt.Errorf("%w: %w", errNotReached, err)
	}
	return err
}
