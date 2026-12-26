package client

import (
	"time"

	"github.com/taubyte/tau/pkg/invoke"
	workerv1 "github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1"
)

// CronWire and CronOf carry one Schedule across the worker's protocol.
func CronWire(s Schedule) *workerv1.Cron {
	out := &workerv1.Cron{
		Handle: s.Handle, Id: s.ID, Name: s.Name, Scope: s.Scope, Path: s.Path,
		Spec: s.Spec, Timezone: s.Timezone, OnOverlap: s.OnOverlap, JitterMs: s.Jitter.Milliseconds(),
		Refused: s.Refused,
	}
	for _, c := range s.Fires {
		out.Fires = append(out.Fires, &workerv1.Callee{Target: TargetWire(c.Address), Handle: c.Handle})
	}
	for _, g := range s.Starts {
		out.Starts = append(out.Starts, &workerv1.Grant{
			Kind: g.Kind, Label: g.Label, Handle: g.Handle, Ops: g.Ops, Settings: g.Settings, Refused: g.Refused,
		})
	}
	return out
}

func CronOf(w *workerv1.Cron) Schedule {
	out := Schedule{
		Handle: w.GetHandle(), ID: w.GetId(), Name: w.GetName(), Scope: w.GetScope(), Path: w.GetPath(),
		Spec: w.GetSpec(), Timezone: w.GetTimezone(), OnOverlap: w.GetOnOverlap(),
		Jitter: time.Duration(w.GetJitterMs()) * time.Millisecond, Refused: w.GetRefused(),
	}
	for _, c := range w.GetFires() {
		out.Fires = append(out.Fires, Callee{Address: TargetOf(c.GetTarget()), Handle: c.GetHandle()})
	}
	for _, g := range w.GetStarts() {
		out.Starts = append(out.Starts, invoke.Grant{
			Kind: g.GetKind(), Label: g.GetLabel(), Handle: g.GetHandle(), Ops: g.GetOps(), Settings: g.GetSettings(), Refused: g.GetRefused(),
		})
	}
	return out
}
