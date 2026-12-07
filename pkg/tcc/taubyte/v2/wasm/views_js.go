//go:build js && wasm

package main

import (
	"context"
	"syscall/js"

	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/wasm/result"
)

// regionsFrom reads which regions to cut views by:
//
//	(nothing)        the build with no regions: one view, `default`
//	"named"          a preview of every region the project names
//	["eu", "us"]     a preview of exactly these
func regionsFrom(opts js.Value) result.Cut {
	if opts.IsUndefined() || opts.IsNull() || !opts.Truthy() {
		return result.NoRegions{}
	}
	v := opts.Get("regions")
	switch {
	case v.IsUndefined() || v.IsNull():
		return result.NoRegions{}
	case v.Type() == js.TypeString && v.String() == "named":
		return result.Named{}
	case v.Type() == js.TypeString:
		return result.NoRegions{}
	}
	return result.Listed(jsToPath(v))
}

// sessionViews(handle, { branch, environment, regions }) ->
//
//	{ canonical, destinations, named, views, notes, refused? } | { error }
//
// The canonical object travels with the views: an editor still needs all of it.
func (b *bridge) sessionViewsFn(_ js.Value, args []js.Value) any {
	s, e := b.lookup(args)
	if e != nil {
		return e
	}
	opts := compileOpts(args, 1)
	obj, _, err := s.Compile(context.Background(), opts)
	if err != nil {
		return errFrom(err)
	}
	flat := obj.Flat()
	var raw js.Value
	if len(args) > 1 {
		raw = args[1]
	}
	return toJS(canonicalViews{
		ViewsResult: result.Views(flat, opts.Environment, regionsFrom(raw).Regions(flat)),
		Canonical:   flat,
	})
}

// canonicalViews is the views beside the compiled object they were cut from.
type canonicalViews struct {
	result.ViewsResult
	Canonical map[string]any `json:"canonical"`
}
