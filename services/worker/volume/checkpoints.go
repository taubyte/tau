package volume

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/taubyte/tau/pkg/specs"
	storage "github.com/taubyte/tau/services/storage/client"
)

// checkpointInstance is the instance of a volume's bucket its checkpoints live in.
const checkpointInstance = "checkpoints"

// checkpointName is the one name a volume's checkpoints are versions of.
const checkpointName = "checkpoint"

// pointerName is the object naming the checkpoint a restore reads, beside them.
// It is written only when a checkpoint's content changed, so a node whose
// workload moved away, putting the same bytes again, never moves it back.
const pointerName = "pointer"

// pointerKey is the pointer's metadata holding the checkpoint's root.
const pointerKey = "checkpoint"

// Checkpoints keeps a volume's checkpoints in the storage service, as versions of one
// name in the volume's own bucket, and the pointer to the last one beside them.
func Checkpoints(store storage.Store) *Stored { return &Stored{store: store} }

// Stored is a volume's checkpoints and pointer in the storage service.
type Stored struct{ store storage.Store }

var (
	_ Assets   = (*Stored)(nil)
	_ Pointers = (*Stored)(nil)
)

func address(handle string) (storage.Address, error) {
	project, environment, id := specs.SplitHandle(handle)
	at, err := storage.NewAddress(project, environment, id, checkpointInstance)
	if err != nil {
		return storage.Address{}, fmt.Errorf("volume: %s: %w", handle, err)
	}
	return at, nil
}

func (c *Stored) Put(ctx context.Context, handle string, content io.Reader) (string, error) {
	at, err := address(handle)
	if err != nil {
		return "", err
	}
	v, err := c.store.Put(ctx, at, checkpointName, storage.Object{ContentType: "application/x-tar"}, content)
	if err != nil {
		return "", err
	}
	return v.Record.RootCID, nil
}

func (c *Stored) Read(ctx context.Context, id string) (io.ReadCloser, error) {
	return c.store.Read(ctx, id)
}

func (c *Stored) Recorded(ctx context.Context, handle string) (string, bool, error) {
	at, err := address(handle)
	if err != nil {
		return "", false, err
	}
	v, err := c.store.Current(ctx, at, pointerName)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return "", false, nil
	case err != nil:
		return "", false, err
	case v.Tombstone():
		return "", false, nil
	}
	id := v.Record.Metadata[pointerKey]
	return id, id != "", nil
}

func (c *Stored) Record(ctx context.Context, handle, id string) error {
	at, err := address(handle)
	if err != nil {
		return err
	}
	_, err = c.store.Put(ctx, at, pointerName, storage.Object{ContentType: "text/plain", Metadata: map[string]string{pointerKey: id}}, strings.NewReader(id))
	return err
}
