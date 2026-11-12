package raft

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/ipfs/go-datastore"
	dsync "github.com/ipfs/go-datastore/sync"
	"github.com/taubyte/tau/pkg/pebbleds"
)

func newTestStore() datastore.Batching {
	return dsync.MutexWrap(datastore.NewMapDatastore())
}

func TestKVFSM_Apply_Set(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	cmd := Command{
		Type: CommandSet,
		Set:  &SetCommand{Key: "mykey", Value: []byte("myvalue")},
	}
	data, err := encodeCommand(cmd)
	if err != nil {
		t.Fatalf("failed to marshal command: %v", err)
	}

	resp := fsm.Apply(1, data)
	fsmResp := resp

	if fsmResp.Error != nil {
		t.Errorf("expected no error, got %v", fsmResp.Error)
	}

	val, ok := fsm.Get("mykey")
	if !ok {
		t.Error("expected key to exist")
	}
	if !bytes.Equal(val, []byte("myvalue")) {
		t.Errorf("expected value 'myvalue', got '%s'", val)
	}
}

func TestKVFSM_Apply_Delete(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	setCmd := Command{
		Type: CommandSet,
		Set:  &SetCommand{Key: "mykey", Value: []byte("myvalue")},
	}
	setData, _ := encodeCommand(setCmd)
	fsm.Apply(1, setData)

	val, ok := fsm.Get("mykey")
	if !ok || !bytes.Equal(val, []byte("myvalue")) {
		t.Fatal("key should exist before delete")
	}

	delCmd := Command{
		Type:   CommandDelete,
		Delete: &DeleteCommand{Key: "mykey"},
	}
	delData, _ := encodeCommand(delCmd)
	resp := fsm.Apply(2, delData)
	fsmResp := resp
	if fsmResp.Error != nil {
		t.Errorf("expected no error, got %v", fsmResp.Error)
	}

	_, ok = fsm.Get("mykey")
	if ok {
		t.Error("expected key to be deleted")
	}
}

func TestKVFSM_Apply_InvalidCommand(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	resp := fsm.Apply(1, []byte("invalid"))
	fsmResp := resp
	if fsmResp.Error != ErrInvalidCommand {
		t.Errorf("expected ErrInvalidCommand, got %v", fsmResp.Error)
	}
}

func TestKVFSM_Apply_UnknownCommandType(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	cmd := Command{
		Type: CommandType(99), // Unknown type
	}
	data, _ := encodeCommand(cmd)
	resp := fsm.Apply(1, data)
	fsmResp := resp
	if fsmResp.Error != ErrInvalidCommand {
		t.Errorf("expected ErrInvalidCommand, got %v", fsmResp.Error)
	}
}

func TestKVFSM_Apply_SetWithNilPayload(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	cmd := Command{
		Type: CommandSet,
		Set:  nil, // Missing payload
	}
	data, _ := encodeCommand(cmd)
	resp := fsm.Apply(1, data)
	fsmResp := resp
	if fsmResp.Error != ErrInvalidCommand {
		t.Errorf("expected ErrInvalidCommand, got %v", fsmResp.Error)
	}
}

func TestKVFSM_Get_NotFound(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	val, ok := fsm.Get("nonexistent")
	if ok {
		t.Error("expected key to not exist")
	}
	if val != nil {
		t.Error("expected nil value")
	}
}

func TestKVFSM_Keys(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	keys := []string{"config/a", "config/b", "data/x"}
	for i, key := range keys {
		cmd := Command{
			Type: CommandSet,
			Set:  &SetCommand{Key: key, Value: []byte("value")},
		}
		data, _ := encodeCommand(cmd)
		fsm.Apply(uint64(i+1), data)
	}

	allKeys := keysOf(t, fsm, "")
	if len(allKeys) != 3 {
		t.Errorf("expected 3 keys, got %d", len(allKeys))
	}

	configKeys := keysOf(t, fsm, "config/")
	if len(configKeys) != 2 {
		t.Errorf("expected 2 config keys, got %d", len(configKeys))
	}
}

func TestKVFSM_Snapshot_Restore(t *testing.T) {
	store1 := newTestStore()
	fsm1 := newKVFSM(t.Context(), store1, "/raft/test", nil)

	for i, key := range []string{"key1", "key2", "key3"} {
		cmd := Command{
			Type: CommandSet,
			Set:  &SetCommand{Key: key, Value: []byte("value" + key)},
		}
		data, _ := encodeCommand(cmd)
		fsm1.Apply(uint64(i+1), data)
	}

	snap, err := fsm1.Snapshot()
	if err != nil {
		t.Fatalf("failed to create snapshot: %v", err)
	}

	store2 := newTestStore()
	fsm2 := newKVFSM(t.Context(), store2, "/raft/test", nil)

	if err := fsm2.Restore(snap); err != nil {
		t.Fatalf("failed to restore snapshot: %v", err)
	}

	for _, key := range []string{"key1", "key2", "key3"} {
		val, ok := fsm2.Get(key)
		if !ok {
			t.Errorf("expected key %s to exist after restore", key)
			continue
		}
		expected := []byte("value" + key)
		if !bytes.Equal(val, expected) {
			t.Errorf("expected value '%s', got '%s'", expected, val)
		}
	}
}

func TestKVFSM_Apply_Batch(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	cmd := Command{
		Type: CommandBatch,
		Batch: []Command{
			{Type: CommandSet, Set: &SetCommand{Key: "a", Value: []byte("1")}},
			{Type: CommandSet, Set: &SetCommand{Key: "b", Value: []byte("2")}},
		},
	}
	data, err := encodeCommand(cmd)
	if err != nil {
		t.Fatalf("failed to marshal batch: %v", err)
	}

	resp := fsm.Apply(1, data)
	fsmResp := resp
	if fsmResp.Error != nil {
		t.Errorf("unexpected error: %v", fsmResp.Error)
	}

	val, ok := fsm.Get("a")
	if !ok || !bytes.Equal(val, []byte("1")) {
		t.Errorf("expected key a = 1, got %s, %v", val, ok)
	}
	val, ok = fsm.Get("b")
	if !ok || !bytes.Equal(val, []byte("2")) {
		t.Errorf("expected key b = 2, got %s, %v", val, ok)
	}
}

func TestKVFSM_Apply_Batch_SetAndDelete(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	setCmd := Command{
		Type: CommandSet,
		Set:  &SetCommand{Key: "x", Value: []byte("val")},
	}
	setData, _ := encodeCommand(setCmd)
	fsm.Apply(1, setData)

	batch := Command{
		Type: CommandBatch,
		Batch: []Command{
			{Type: CommandSet, Set: &SetCommand{Key: "y", Value: []byte("new")}},
			{Type: CommandDelete, Delete: &DeleteCommand{Key: "x"}},
		},
	}
	data, _ := encodeCommand(batch)
	resp := fsm.Apply(2, data)
	fsmResp := resp
	if fsmResp.Error != nil {
		t.Errorf("unexpected error: %v", fsmResp.Error)
	}

	_, ok := fsm.Get("x")
	if ok {
		t.Error("expected x to be deleted")
	}
	val, ok := fsm.Get("y")
	if !ok || !bytes.Equal(val, []byte("new")) {
		t.Errorf("expected y = new, got %s, %v", val, ok)
	}
}

func TestKVFSM_Apply_Batch_Empty(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	cmd := Command{
		Type:  CommandBatch,
		Batch: nil,
	}
	data, _ := encodeCommand(cmd)
	resp := fsm.Apply(1, data)
	fsmResp := resp
	if fsmResp.Error != ErrInvalidCommand {
		t.Errorf("expected ErrInvalidCommand for empty batch, got %v", fsmResp.Error)
	}
}

func TestKVFSM_Apply_Batch_NestedBatchRejected(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	cmd := Command{
		Type: CommandBatch,
		Batch: []Command{
			{Type: CommandBatch, Batch: []Command{
				{Type: CommandSet, Set: &SetCommand{Key: "a", Value: []byte("1")}},
			}},
		},
	}
	data, _ := encodeCommand(cmd)
	resp := fsm.Apply(1, data)
	fsmResp := resp
	if fsmResp.Error != ErrInvalidCommand {
		t.Errorf("expected ErrInvalidCommand for nested batch, got %v", fsmResp.Error)
	}
}

func TestEncodeBatchCommand(t *testing.T) {
	cmds := []Command{
		{Type: CommandSet, Set: &SetCommand{Key: "k1", Value: []byte("v1")}},
		{Type: CommandDelete, Delete: &DeleteCommand{Key: "k2"}},
	}
	data, err := encodeBatchCommand(cmds)
	if err != nil {
		t.Fatalf("failed to encode: %v", err)
	}

	cmd, err := decodeCommand(data)
	if err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if cmd.Type != CommandBatch {
		t.Errorf("expected CommandBatch, got %d", cmd.Type)
	}
	if len(cmd.Batch) != 2 {
		t.Fatalf("expected 2 sub-commands, got %d", len(cmd.Batch))
	}
	if cmd.Batch[0].Type != CommandSet || cmd.Batch[0].Set.Key != "k1" {
		t.Errorf("sub-command 0 mismatch")
	}
	if cmd.Batch[1].Type != CommandDelete || cmd.Batch[1].Delete.Key != "k2" {
		t.Errorf("sub-command 1 mismatch")
	}
}

func TestEncodeSetCommand(t *testing.T) {
	data, err := encodeSetCommand("testkey", []byte("testvalue"))
	if err != nil {
		t.Fatalf("failed to encode: %v", err)
	}

	cmd, err := decodeCommand(data)
	if err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if cmd.Type != CommandSet {
		t.Errorf("expected CommandSet, got %d", cmd.Type)
	}
	if cmd.Set == nil {
		t.Fatal("expected Set to be non-nil")
	}
	if cmd.Set.Key != "testkey" {
		t.Errorf("expected key 'testkey', got '%s'", cmd.Set.Key)
	}
	if !bytes.Equal(cmd.Set.Value, []byte("testvalue")) {
		t.Errorf("expected value 'testvalue', got '%s'", cmd.Set.Value)
	}
}

func TestEncodeDeleteCommand(t *testing.T) {
	data, err := encodeDeleteCommand("testkey")
	if err != nil {
		t.Fatalf("failed to encode: %v", err)
	}

	cmd, err := decodeCommand(data)
	if err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if cmd.Type != CommandDelete {
		t.Errorf("expected CommandDelete, got %d", cmd.Type)
	}
	if cmd.Delete == nil {
		t.Fatal("expected Delete to be non-nil")
	}
	if cmd.Delete.Key != "testkey" {
		t.Errorf("expected key 'testkey', got '%s'", cmd.Delete.Key)
	}
}

func TestFsmAdapter_Apply(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	cmd := Command{
		Type: CommandSet,
		Set:  &SetCommand{Key: "testkey", Value: []byte("testvalue")},
	}
	data, _ := encodeCommand(cmd)

	result := fsm.Apply(1, data)
	resp := result
	if resp.Error != nil {
		t.Errorf("unexpected error: %v", resp.Error)
	}

	val, found := fsm.Get("testkey")
	if !found {
		t.Error("expected key to exist")
	}
	if string(val) != "testvalue" {
		t.Errorf("expected 'testvalue', got '%s'", val)
	}
}

func TestFsmAdapter_Snapshot(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	cmd := Command{
		Type: CommandSet,
		Set:  &SetCommand{Key: "snapkey", Value: []byte("snapvalue")},
	}
	data, _ := encodeCommand(cmd)
	fsm.Apply(1, data)

	snap, err := fsm.Snapshot()
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	if snap == nil {
		t.Error("expected non-nil snapshot")
	}
}

func TestFsmAdapter_Restore(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	payload := snapshotPayload{
		Data: map[string]CRDTEntry{
			"restored-key": {Value: []byte("restored-value"), Timestamp: 1},
		},
		Clock: 1,
	}
	raw, err := marshalPayload(payload)
	if err != nil {
		t.Fatalf("failed to encode snapshot: %v", err)
	}

	err = fsm.Restore(raw)
	if err != nil {
		t.Fatalf("restore failed: %v", err)
	}

	val, found := fsm.Get("restored-key")
	if !found {
		t.Error("expected key to exist after restore")
	}
	if string(val) != "restored-value" {
		t.Errorf("expected 'restored-value', got '%s'", val)
	}
}

func TestKVFSM_Restore_EmptyStore(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	cmd := Command{
		Type: CommandSet,
		Set:  &SetCommand{Key: "oldkey", Value: []byte("oldvalue")},
	}
	data, _ := encodeCommand(cmd)
	fsm.Apply(1, data)

	emptyData, _ := marshalPayload(snapshotPayload{Data: map[string]CRDTEntry{}})
	if err := fsm.Restore(emptyData); err != nil {
		t.Fatalf("failed to restore: %v", err)
	}

	_, ok := fsm.Get("oldkey")
	if ok {
		t.Error("expected old key to be cleared after restore")
	}
}

func TestNewKVFSM(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	if fsm == nil {
		t.Fatal("expected non-nil FSM")
	}
	kvFSM, ok := fsm.(*kvFSM)
	if !ok {
		t.Fatal("expected *kvFSM type")
	}
	if kvFSM.store != store {
		t.Error("expected store to be set")
	}
	if kvFSM.prefix != "/raft/test" {
		t.Errorf("expected prefix '/raft/test', got '%s'", kvFSM.prefix)
	}
}

func TestKVFSM_DataKey(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	kvFSM, ok := fsm.(*kvFSM)
	if !ok {
		t.Fatal("expected *kvFSM type")
	}

	key := kvFSM.dataKey("mykey")
	expected := datastore.NewKey("/raft/test/data/mykey")

	if key != expected {
		t.Errorf("expected key %s, got %s", expected, key)
	}
}

func TestKVFSM_Concurrent(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	done := make(chan bool)

	go func() {
		for i := 0; i < 100; i++ {
			cmd := Command{
				Type: CommandSet,
				Set:  &SetCommand{Key: "key", Value: []byte("value")},
			}
			data, _ := encodeCommand(cmd)
			fsm.Apply(uint64(i+1), data)
		}
		done <- true
	}()

	go func() {
		for i := 0; i < 100; i++ {
			fsm.Get("key")
		}
		done <- true
	}()

	<-done
	<-done
}

func TestKVFSM_Apply_DeleteWithNilPayload(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	cmd := Command{
		Type:   CommandDelete,
		Delete: nil, // Missing payload
	}
	data, _ := encodeCommand(cmd)
	resp := fsm.Apply(1, data)
	fsmResp := resp
	if fsmResp.Error != ErrInvalidCommand {
		t.Errorf("expected ErrInvalidCommand, got %v", fsmResp.Error)
	}
}

func TestKVFSM_Keys_Empty(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	keys := keysOf(t, fsm, "")
	if len(keys) != 0 {
		t.Errorf("expected 0 keys, got %d", len(keys))
	}
}

func TestKVFSM_Restore_RefusesWhatIsNotASnapshot(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	err := fsm.Restore([]byte("not a snapshot"))
	if err == nil {
		t.Error("expected error for bytes that are not a snapshot")
	}
}

type failingWriter struct {
	failOnWrite bool
	failOnClose bool
}

func (f *failingWriter) Write(p []byte) (n int, err error) {
	if f.failOnWrite {
		return 0, fmt.Errorf("write error")
	}
	return len(p), nil
}

func (f *failingWriter) Close() error {
	if f.failOnClose {
		return fmt.Errorf("close error")
	}
	return nil
}

func (f *failingWriter) Cancel() error {
	return nil
}

func (f *failingWriter) ID() string {
	return "test-id"
}

func TestKVFSM_Keys_Error(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	keys := keysOf(t, fsm, "nonexistent/")
	if len(keys) != 0 {
		t.Errorf("expected 0 keys, got %d", len(keys))
	}
}

func TestKVFSM_Multiple_Set_Delete(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	for i := 0; i < 10; i++ {
		cmd := Command{
			Type: CommandSet,
			Set:  &SetCommand{Key: fmt.Sprintf("key%d", i), Value: []byte(fmt.Sprintf("value%d", i))},
		}
		data, _ := encodeCommand(cmd)
		fsm.Apply(uint64(i+1), data)
	}

	keys := keysOf(t, fsm, "")
	if len(keys) != 10 {
		t.Errorf("expected 10 keys, got %d", len(keys))
	}

	for i := 0; i < 10; i++ {
		key := fmt.Sprintf("key%d", i)
		val, ok := fsm.Get(key)
		if !ok {
			t.Errorf("expected key %s to exist", key)
			continue
		}
		expected := fmt.Sprintf("value%d", i)
		if string(val) != expected {
			t.Errorf("expected value %s, got %s", expected, val)
		}
	}

	for i := 0; i < 5; i++ {
		cmd := Command{
			Type:   CommandDelete,
			Delete: &DeleteCommand{Key: fmt.Sprintf("key%d", i)},
		}
		data, _ := encodeCommand(cmd)
		fsm.Apply(uint64(i+11), data)
	}

	keys = keysOf(t, fsm, "")
	if len(keys) != 5 {
		t.Errorf("expected 5 keys after delete, got %d", len(keys))
	}
}

func TestKVFSM_Keys_EmptyPrefix(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	for i := 0; i < 3; i++ {
		cmd := Command{
			Type: CommandSet,
			Set:  &SetCommand{Key: fmt.Sprintf("key-%d", i), Value: []byte("value")},
		}
		data, _ := encodeCommand(cmd)
		fsm.Apply(uint64(i+1), data)
	}

	keys := keysOf(t, fsm, "")
	if len(keys) != 3 {
		t.Errorf("expected 3 keys with empty prefix, got %d", len(keys))
	}
}

func TestKVFSM_Keys_NoMatch(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	cmd := Command{
		Type: CommandSet,
		Set:  &SetCommand{Key: "key-1", Value: []byte("value")},
	}
	data, _ := encodeCommand(cmd)
	fsm.Apply(1, data)

	keys := keysOf(t, fsm, "nonexistent")
	if len(keys) != 0 {
		t.Errorf("expected 0 keys for nonexistent prefix, got %d", len(keys))
	}
}

func TestKVFSM_Restore_WithExistingData(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	for _, key := range []string{"key1", "key2", "key3"} {
		cmd := Command{
			Type: CommandSet,
			Set:  &SetCommand{Key: key, Value: []byte("original-" + key)},
		}
		data, _ := encodeCommand(cmd)
		fsm.Apply(1, data)
	}

	val, ok := fsm.Get("key1")
	if !ok {
		t.Fatal("expected key1 to exist before restore")
	}
	if string(val) != "original-key1" {
		t.Fatalf("expected original-key1, got %s", val)
	}

	payload := snapshotPayload{
		Data: map[string]CRDTEntry{
			"newkey1": {Value: []byte("newvalue1"), Timestamp: 1},
			"newkey2": {Value: []byte("newvalue2"), Timestamp: 2},
		},
		Clock: 2,
	}
	restoreData, _ := marshalPayload(payload)

	if err := fsm.Restore(restoreData); err != nil {
		t.Fatalf("failed to restore: %v", err)
	}

	_, ok = fsm.Get("key1")
	if ok {
		t.Error("expected old key1 to be cleared after restore")
	}

	val, ok = fsm.Get("newkey1")
	if !ok {
		t.Error("expected newkey1 to exist after restore")
	}
	if string(val) != "newvalue1" {
		t.Errorf("expected newvalue1, got %s", val)
	}
}

func TestKVFSM_SnapshotAndRestore_RoundTrip(t *testing.T) {
	store := newTestStore()
	fsm := newKVFSM(t.Context(), store, "/raft/test", nil)

	testData := map[string]string{
		"config/host": "localhost",
		"config/port": "8080",
		"users/admin": "admin-data",
		"users/guest": "guest-data",
	}
	for key, value := range testData {
		cmd := Command{
			Type: CommandSet,
			Set:  &SetCommand{Key: key, Value: []byte(value)},
		}
		data, _ := encodeCommand(cmd)
		fsm.Apply(1, data)
	}

	snap, err := fsm.Snapshot()
	if err != nil {
		t.Fatalf("failed to snapshot: %v", err)
	}

	store2 := newTestStore()
	fsm2 := newKVFSM(t.Context(), store2, "/raft/test2", nil)

	if err := fsm2.Restore(snap); err != nil {
		t.Fatalf("failed to restore: %v", err)
	}

	for key, expectedValue := range testData {
		val, ok := fsm2.Get(key)
		if !ok {
			t.Errorf("expected key %s to exist after restore", key)
			continue
		}
		if string(val) != expectedValue {
			t.Errorf("key %s: expected %s, got %s", key, expectedValue, val)
		}
	}
}

// A store that honours its context, as pebbleds does, still takes a log raft
// committed once the cluster's context is cancelled: Close cancels it while
// the state machine may be inside an apply.
func TestKVFSM_AppliesACommittedLogPastCancellation(t *testing.T) {
	store, err := pebbleds.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx, cancel := context.WithCancel(t.Context())
	fsm := newKVFSM(ctx, store, "/raft/test", nil)
	cancel()
	data, err := encodeCommand(Command{Type: CommandSet, Set: &SetCommand{Key: "k", Value: []byte("v")}})
	if err != nil {
		t.Fatal(err)
	}
	if resp := fsm.Apply(1, data); resp.Error != nil {
		t.Fatalf("a committed log failed to apply after cancellation: %v", resp.Error)
	}
	if v, ok := fsm.Get("k"); !ok || string(v) != "v" {
		t.Fatalf("got %q %v", v, ok)
	}
}
