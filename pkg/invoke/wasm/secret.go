package wasm

import (
	"github.com/samyfodil/warpjs/hostmod"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/secret"
)

// secret.go serves `taubyte:secret/vault` from pkg/invoke/secret, the host module
// every engine attaches.

const secretInterface = secret.Interface

// Secrets reads the value a grant names; the method is named so one type also backs
// services/worker's Secrets seam.
type Secrets = secret.Reader

func secretGrantsOf(spec invoke.Spec) map[string]invoke.Grant { return secret.GrantsOf(spec) }

func (r *Runtime) secretModule(reg *hostmod.Registry, spec invoke.Spec) error {
	return secret.Register(reg, spec, r.backing)
}
