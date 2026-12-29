package queue

import (
	"fmt"

	"github.com/taubyte/tau/pkg/proto/codec"
	queuev1 "github.com/taubyte/tau/pkg/proto/gen/tau/queue/v1"
)

// record is what a ready or claimed key holds: the payload, so a transition never
// reads a second key, and the attempt count. Stored as queuev1.Record.
type record struct {
	ID        string
	Run       uint64
	Data      []byte
	Attempts  uint32
	DeliverAt int64
	Deadline  int64
	Token     string
	Remember  int64
}

func (r record) encode() ([]byte, error) {
	m := queuev1.Record{Id: r.ID, Run: r.Run, Data: r.Data, Attempts: r.Attempts, DeliverAt: r.DeliverAt, Deadline: r.Deadline, Token: r.Token, Remember: r.Remember}
	return m.MarshalVT()
}

func decodeRecord(key string, raw []byte) (record, error) {
	var m queuev1.Record
	if err := codec.Decode(raw, &m); err != nil {
		return record{}, fmt.Errorf("%w at %q: %w", ErrCorruptRecord, key, err)
	}
	if m.Id == "" {
		return record{}, fmt.Errorf("%w at %q: no id", ErrCorruptRecord, key)
	}
	return record{ID: m.Id, Run: m.Run, Data: m.Data, Attempts: m.Attempts, DeliverAt: m.DeliverAt, Deadline: m.Deadline, Token: m.Token, Remember: m.Remember}, nil
}
