package schema

import (
	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
)

// DSL builder re-exports, so definition.go reads as bare String(...)/DefineGroup(...)
// without a dot-import (which would collide with this package's own New/Option).
type (
	Node      = engine.Node
	Attribute = engine.Attribute
	// AttrOption is engine.Option under a name that does not collide with this
	// package's own compiler Option. It is here so a shared attribute helper can
	// take one caller's demand as an argument — wasmAttributesEntrypoint does,
	// because a worker's entrypoint is required only on the wasm tier.
	AttrOption = engine.Option
	NodeOption = engine.NodeOption
	// StringMatch is a path segment: a literal, or an Either(...) matcher. Re-exported
	// so a shared attribute helper can be handed the prefix its caller's block hangs
	// off, rather than each caller spelling the same five attributes again.
	StringMatch = engine.StringMatch
)

const GenUUID = engine.GenUUID

var (
	Accessor        = engine.Accessor
	DefineGroup     = engine.DefineGroup
	DefineIter      = engine.DefineIter
	DefineIterGroup = engine.DefineIterGroup
	DefineScope     = engine.DefineScope

	EveryResourceHolds = engine.EveryResourceHolds
	DefineList         = engine.DefineList
	DefineBlock        = engine.DefineBlock

	// The lowering terms. They live in interp rather than engine because the
	// interpreter is what carries them out; they are re-exported here so a vocabulary
	// reads in one language.
	Lowers     = interp.Lowers
	Inherited  = interp.Inherited
	Into       = interp.Into
	PerEach    = interp.PerEach
	Acts       = interp.Acts
	Named      = interp.Named
	Carries    = interp.Carries
	Writes     = interp.Writes
	On         = interp.On
	At         = interp.At
	AtProduced = interp.AtProduced

	Text             = interp.Text
	Concat           = interp.Concat
	Scope            = interp.Scope
	Rooted           = interp.Rooted
	RefPath          = engine.RefPath
	Base             = interp.Base
	Doc              = engine.Doc
	Either           = engine.Either
	ByName           = engine.ByName
	NameFrom         = engine.NameFrom
	ScopeOf          = engine.ScopeOf
	Serves           = engine.Serves
	Inbound          = engine.Inbound
	EmitValidation   = engine.EmitValidation
	Field            = engine.Field
	Generated        = engine.Generated
	Given            = engine.Given
	GroupAnnotate    = engine.GroupAnnotate
	GroupDoc         = engine.GroupDoc
	HttpMethods      = engine.HttpMethods
	Icon             = engine.Icon
	IsUUID           = engine.IsUUID
	IsFqdn           = engine.IsFqdn
	IsDNSLabel       = engine.IsDNSLabel
	IsDNSLabelString = engine.IsDNSLabelString
	IsVariableName   = engine.IsVariableName
	Captures         = engine.Captures
	MinInt           = engine.MinInt
	MinBytes         = engine.MinBytes
	Nested           = engine.Nested
	Path             = engine.Path
	Ref              = engine.Ref
	Required         = engine.Required
	RequiredGroup    = engine.RequiredGroup
	NamedBy          = engine.NamedBy
	Resource         = engine.Resource
	Root             = engine.Root
	Definition       = engine.SchemaDefinition
	InSection        = engine.InSection
	Section          = engine.Section
	Singular         = engine.Singular
	Identity         = engine.Identity
	Varying          = engine.Varying
	Leaf             = engine.Leaf
	Derived          = engine.Derived
	WireDrop         = engine.WireDrop
)

// Generic builders can't be re-exported as plain values.
func Default[T any](val T) engine.Option                      { return engine.Default(val) }
func Validator[T any](validator func(T) error) engine.Option  { return engine.Validator(validator) }
func InSet[T string | int | float64](elms ...T) engine.Option { return engine.InSet(elms...) }

// The typed attribute constructors take EITHER a plain string key or a multi-segment
// Key(...), so they are generic and cannot be re-exported as values like the rest.
type AKey = engine.AKey

func Key(segments ...string) AKey { return engine.Key(segments...) }

// When gates a lowering on one of the lowered kind's attributes, by key.
func When[T string | AKey](field T) interp.LoweringOption { return interp.When(field) }

// Sets names one of the produced kind's attributes, by key.
func Sets[T string | AKey](field T, value interp.Term) interp.LoweringOption {
	return interp.Sets(field, value)
}

// Attr, Each and Next name an attribute a lowering READS — of the resource being lowered,
// of the element it iterates, and of the element after that one. They take the same two
// spellings every other term that names an attribute takes, a plain key or Key(...)
// segments, so they are generic and cannot be re-exported as values.
func Attr[T string | AKey](field T) interp.Term { return interp.Attr(field) }
func Each[T string | AKey](field T) interp.Term { return interp.Each(field) }
func Next[T string | AKey](field T) interp.Term { return interp.Next(field) }

func String[T string | AKey](name T, o ...engine.Option) *Attribute { return engine.String(name, o...) }
func StringSlice[T string | AKey](name T, o ...engine.Option) *Attribute {
	return engine.StringSlice(name, o...)
}
func Int[T string | AKey](name T, o ...engine.Option) *Attribute   { return engine.Int(name, o...) }
func Bool[T string | AKey](name T, o ...engine.Option) *Attribute  { return engine.Bool(name, o...) }
func Float[T string | AKey](name T, o ...engine.Option) *Attribute { return engine.Float(name, o...) }
func Bytes[T string | AKey](name T, o ...engine.Option) *Attribute { return engine.Bytes(name, o...) }

// Duration is a span of time that may be counted in days (S6): "30d", "1d12h".
func Duration[T string | AKey](name T, o ...engine.Option) *Attribute {
	return engine.DayDuration(name, o...)
}

// The terms that NAME another attribute take either a plain key or a multi-segment
// Key(...), so they are generic and cannot be re-exported as values.
func ShowWhen[T string | AKey](field T, in ...string) engine.Option {
	return engine.ShowWhen(field, in...)
}
func RequiredWhen[T string | AKey](field T, in ...string) engine.Option {
	return engine.RequiredWhen(field, in...)
}
func NotBelow[T string | AKey](field T) engine.Option { return engine.NotBelow(field) }
func DefaultWhen[T string | AKey](field T, in ...string) engine.Option {
	return engine.DefaultWhen(field, in...)
}
func KindFrom[T string | AKey](field T) engine.RefOpt { return engine.KindFrom(field) }

// EnvironmentVar is THE NAME OF THIS VOCABULARY'S ONE VARIABLE. The engine has no such
// word — it learns its axes from the root — so the word is declared here, once, and
// every place that spells it reads this constant.
const EnvironmentVar = "environment"

func PerEnv() AttrOption { return engine.Varies(EnvironmentVar) }

// Delegable marks a value that may be written in the repository the resource's
// content comes from instead of here. See source.config.
func Delegable() AttrOption { return engine.Delegable() }

// Inlined marks an attribute that names a file whose CONTENT belongs in the
// compiled object, under the key given -- see engine.Inlined. The vocabulary
// chooses the key; a consumer reads that key and never learns there was a file.
func Inlined(into string) AttrOption { return engine.Inlined(into) }
