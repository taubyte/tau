package wasm

import (
	"fmt"
	"sort"
	"strings"

	"github.com/samyfodil/warpjs/hostmod"
	"github.com/samyfodil/wazy/component"

	"github.com/taubyte/tau/pkg/invoke"
)

// host.go is the register of capabilities this tier serves, one row per world under
// wit/deps; adding a capability is one row and one file. A component's imports
// name only what it calls, but wazy cannot decode them without instantiating,
// so every capability is registered for every
// workload. Registering even ungranted ones matters: a missing import traps and
// kills the instance, while a registered one can refuse per call.

// hostComponent is one capability's host half.
type hostComponent struct {
	// name is the capability as the vocabulary spells it, for a message.
	name string

	// iface is the WIT interface this row serves, as an import section spells it;
	// host_test.go holds the register to wit/handler.wit both ways.
	iface string

	// reaches is the grants this tier must serve; refused grants don't count.
	reaches func(invoke.Spec) map[string]invoke.Grant

	// register is the imports for one instantiation.
	register func(*Runtime, invoke.Spec) []component.Option

	// module, for a capability written as a host module, defines it in the one
	// registry an instantiation's host modules share, in place of register.
	module func(*Runtime, *hostmod.Registry, invoke.Spec) error
}

// hostComponents is every capability served, in the order a guest meets them.
func hostComponents() []hostComponent {
	return []hostComponent{
		{
			name:     "cache",
			iface:    cacheInterface,
			reaches:  grantsOf,
			register: (*Runtime).cacheImports,
		},
		{
			// `sql` is the capability; `database` is the KIND, which has four
			// of them. See wit/deps/taubyte-sql.
			name:     "sql",
			iface:    sqlInterface,
			reaches:  sqlGrantsOf,
			register: (*Runtime).sqlImports,
		},
		{
			name:     "kv",
			iface:    kvInterface,
			reaches:  kvGrantsOf,
			register: (*Runtime).kvImports,
		},
		{
			name:     "document",
			iface:    documentInterface,
			reaches:  documentGrantsOf,
			register: (*Runtime).documentImports,
		},
		{
			name:     "vector",
			iface:    vectorInterface,
			reaches:  vectorGrantsOf,
			register: (*Runtime).vectorImports,
		},
		{
			name:     "storage",
			iface:    storageInterface,
			reaches:  servableStorage,
			register: (*Runtime).storageImports,
		},
		{
			name:     "stream",
			iface:    streamInterface,
			reaches:  streamGrantsOf,
			register: (*Runtime).streamImports,
		},
		{
			name:     "bus",
			iface:    busInterface,
			reaches:  busGrantsOf,
			register: (*Runtime).busImports,
		},
		{
			name:     "queue",
			iface:    queueInterface,
			reaches:  queueGrantsOf,
			register: (*Runtime).queueImports,
		},
		{
			// `log` is the `sync` kind's other type: a queue hands work over,
			// a log keeps history. Different verbs, different backing.
			name:     "log",
			iface:    logInterface,
			reaches:  logGrantsOf,
			register: (*Runtime).logImports,
		},
		{
			// A workflow is STARTED by sending to the first step's queue, so
			// what backs it is the queues — which is why this row's backing is
			// not a field of its own.
			name:     "workflow",
			iface:    workflowInterface,
			reaches:  servableWorkflows,
			register: (*Runtime).workflowImports,
		},
		{
			name:     "channel",
			iface:    channelInterface,
			reaches:  servableChannels,
			register: (*Runtime).channelImports,
		},
		{
			name:    "secret",
			iface:   secretInterface,
			reaches: secretGrantsOf,
			module:  (*Runtime).secretModule,
		},
		{
			name:     "model",
			iface:    modelInterface,
			reaches:  modelGrantsOf,
			register: (*Runtime).modelImports,
		},
		{
			// What the workload is: authority over nothing, so always registered and never
			// refused.
			name:     "workload",
			iface:    workloadInterface,
			register: (*Runtime).workloadImports,
		},
	}
}

// imports is every capability's registration for one instantiation.
func (r *Runtime) imports(spec invoke.Spec) ([]component.Option, error) {
	var out []component.Option
	reg := hostmod.New()
	for _, c := range hostComponents() {
		if c.module != nil {
			if err := c.module(r, reg, spec); err != nil {
				return nil, fmt.Errorf("%s: %s: %w", spec.Name, c.name, err)
			}
			continue
		}
		out = append(out, c.register(r, spec)...)
	}
	modules, err := reg.ComponentOptions()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", spec.Name, err)
	}
	return append(out, modules...), nil
}

// unserved warns about every declared capability no row here answers. The composer
// passes every kind's grant so a tier can see what it cannot do; without this a
// guest would fail at the call with no word at start. A warning, as in the
// container tier; mounts are refused instead (ErrNoMounts).
func (r *Runtime) unserved(spec invoke.Spec) {
	if r.warn == nil {
		return
	}

	served := map[string]bool{}
	for _, c := range hostComponents() {
		if c.reaches == nil {
			continue
		}
		for _, g := range c.reaches(spec) {
			served[g.Kind+"/"+g.Label] = true
		}
	}

	missing := map[string]bool{}
	for _, g := range spec.Reaches {
		if g.Kind == invoke.MountKind || served[g.Kind+"/"+g.Label] {
			continue
		}
		missing[g.Kind] = true
	}
	if len(missing) == 0 {
		return
	}

	kinds := make([]string, 0, len(missing))
	for kind := range missing {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)

	r.warn("wasm: %s declares access this tier has no host interface for (%s); "+
		"nothing is imported for them and the guest will fail where it calls one",
		spec.Name, strings.Join(kinds, ", "))
}
