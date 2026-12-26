package worker

import (
	"github.com/taubyte/tau/services/worker/model"
)

// The inference backing is services/worker/model's; the worker passes its two collaborators as
// functions, since the wasm tier and placement are composed after it.

// inference is this node's model backing.
func (n *Service) inference() (*model.Inferences, error) {
	return model.New(func() model.Secrets { return n.vault }, n.inferenceWorkers)
}

// inferenceWorkers is this node's placement router, naming each workload by its
// handle, or nil when the node has none.
func (n *Service) inferenceWorkers() model.Workers {
	if n.workers == nil {
		return nil
	}
	return placed{node: n}
}
