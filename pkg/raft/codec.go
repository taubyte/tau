package raft

import (
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/taubyte/tau/pkg/proto/codec"
	raftv1 "github.com/taubyte/tau/pkg/proto/gen/tau/raft/v1"
)

// pool reuses messages of one type; a message is Reset before it goes back, so it
// holds nothing of the last caller's.
type pool[M any, P interface {
	*M
	proto.Message
}] struct{ p sync.Pool }

func (q *pool[M, P]) get() P {
	if m, ok := q.p.Get().(P); ok {
		return m
	}
	return P(new(M))
}

func (q *pool[M, P]) put(m P) {
	proto.Reset(m)
	q.p.Put(m)
}

var (
	entries  pool[raftv1.Entry, *raftv1.Entry]
	commands pool[raftv1.Command, *raftv1.Command]
	sets     = sync.Pool{New: func() any { return new(setCommand) }}
)

// setCommand is the three messages a set is written as, reused together.
type setCommand struct {
	cmd raftv1.Command
	op  raftv1.Command_Set
	set raftv1.Set
}

// encodeSet writes a set for the log; the hot path, so its messages are reused.
func encodeSet(key string, value []byte) ([]byte, error) {
	b := sets.Get().(*setCommand)
	b.set.Key, b.set.Value = key, value
	b.op.Set = &b.set
	b.cmd.Op = &b.op
	out, err := b.cmd.MarshalVT()
	proto.Reset(&b.set)
	proto.Reset(&b.cmd)
	b.op.Set = nil
	sets.Put(b)
	return out, err
}

// encodeCommand writes a command for the log. A shape the FSM refuses is written as
// one it still refuses: no operation, or an empty batch or merge.
func encodeCommand(cmd Command) ([]byte, error) {
	if cmd.Type == CommandSet && cmd.Set != nil {
		return encodeSet(cmd.Set.Key, cmd.Set.Value)
	}
	return commandProto(cmd).MarshalVT()
}

func commandProto(cmd Command) *raftv1.Command {
	switch cmd.Type {
	case CommandSet:
		if cmd.Set != nil {
			return &raftv1.Command{Op: &raftv1.Command_Set{Set: setProto(cmd.Set)}}
		}
	case CommandDelete:
		if cmd.Delete != nil {
			return &raftv1.Command{Op: &raftv1.Command_Delete{Delete: &raftv1.Delete{Key: cmd.Delete.Key}}}
		}
	case CommandBatch:
		writes := make([]*raftv1.Write, len(cmd.Batch))
		for i, c := range cmd.Batch {
			writes[i] = &raftv1.Write{}
			switch {
			case c.Type == CommandSet && c.Set != nil:
				writes[i].Op = &raftv1.Write_Set{Set: setProto(c.Set)}
			case c.Type == CommandDelete && c.Delete != nil:
				writes[i].Op = &raftv1.Write_Delete{Delete: &raftv1.Delete{Key: c.Delete.Key}}
			}
		}
		return &raftv1.Command{Op: &raftv1.Command_Batch{Batch: &raftv1.Batch{Writes: writes}}}
	case CommandMerge:
		if cmd.Merge != nil {
			return &raftv1.Command{Op: &raftv1.Command_Merge{Merge: &raftv1.Merge{Delta: entriesProto(cmd.Merge.Delta)}}}
		}
	case CommandEntry:
		return &raftv1.Command{Op: &raftv1.Command_Entry{Entry: cmd.Entry}}
	}
	return &raftv1.Command{}
}

func setProto(s *SetCommand) *raftv1.Set { return &raftv1.Set{Key: s.Key, Value: s.Value} }

// decodeCommand reads a log command. One that names no operation, or a batch member
// that names none, decodes to a type the FSM refuses.
func decodeCommand(raw []byte) (Command, error) {
	m := commands.get()
	defer commands.put(m)
	if err := codec.Decode(raw, m); err != nil {
		return Command{}, err
	}
	switch op := m.Op.(type) {
	case *raftv1.Command_Set:
		return Command{Type: CommandSet, Set: &SetCommand{Key: op.Set.GetKey(), Value: op.Set.GetValue()}}, nil
	case *raftv1.Command_Delete:
		return Command{Type: CommandDelete, Delete: &DeleteCommand{Key: op.Delete.GetKey()}}, nil
	case *raftv1.Command_Batch:
		writes := op.Batch.GetWrites()
		batch := make([]Command, len(writes))
		for i, w := range writes {
			switch wop := w.Op.(type) {
			case *raftv1.Write_Set:
				batch[i] = Command{Type: CommandSet, Set: &SetCommand{Key: wop.Set.GetKey(), Value: wop.Set.GetValue()}}
			case *raftv1.Write_Delete:
				batch[i] = Command{Type: CommandDelete, Delete: &DeleteCommand{Key: wop.Delete.GetKey()}}
			}
		}
		return Command{Type: CommandBatch, Batch: batch}, nil
	case *raftv1.Command_Merge:
		return Command{Type: CommandMerge, Merge: &MergeCommand{Delta: entriesFrom(op.Merge.GetDelta())}}, nil
	case *raftv1.Command_Entry:
		return Command{Type: CommandEntry, Entry: op.Entry}, nil
	}
	return Command{}, nil
}

func entryProto(e CRDTEntry) *raftv1.Entry {
	return &raftv1.Entry{Value: e.Value, Timestamp: e.Timestamp, WallClock: e.WallClock, Deleted: e.Deleted}
}

func entryFrom(m *raftv1.Entry) CRDTEntry {
	return CRDTEntry{Value: m.GetValue(), Timestamp: m.GetTimestamp(), WallClock: m.GetWallClock(), Deleted: m.GetDeleted()}
}

func encodeFSMEntry(e CRDTEntry) ([]byte, error) {
	m := entries.get()
	defer entries.put(m)
	m.Value, m.Timestamp, m.WallClock, m.Deleted = e.Value, e.Timestamp, e.WallClock, e.Deleted
	return m.MarshalVT()
}

// decodeFSMEntry reads one FSM value. Every entry carries a timestamp, so empty bytes
// are not one.
func decodeFSMEntry(raw []byte) (CRDTEntry, error) {
	m := entries.get()
	defer entries.put(m)
	if err := codec.DecodeNonEmpty(raw, m); err != nil {
		return CRDTEntry{}, err
	}
	return entryFrom(m), nil
}

func entriesProto(entries map[string]CRDTEntry) map[string]*raftv1.Entry {
	out := make(map[string]*raftv1.Entry, len(entries))
	for k, e := range entries {
		out[k] = entryProto(e)
	}
	return out
}

func entriesFrom(entries map[string]*raftv1.Entry) map[string]CRDTEntry {
	out := make(map[string]CRDTEntry, len(entries))
	for k, e := range entries {
		out[k] = entryFrom(e)
	}
	return out
}

func encodeSnapshot(entries map[string]CRDTEntry, clock uint64, mark []byte) ([]byte, error) {
	return (&raftv1.Snapshot{Entries: entriesProto(entries), Clock: clock, EntriesMark: mark}).MarshalVT()
}

// decodeSnapshot reads a snapshot. An empty FSM at clock zero encodes to nothing.
func decodeSnapshot(raw []byte) (map[string]CRDTEntry, uint64, []byte, error) {
	var m raftv1.Snapshot
	if err := codec.Decode(raw, &m); err != nil {
		return nil, 0, nil, err
	}
	return entriesFrom(m.GetEntries()), m.GetClock(), m.GetEntriesMark(), nil
}
