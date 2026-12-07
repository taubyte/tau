package object

import (
	"errors"
	"iter"
)

type MatchType int

const (
	ExactMatch MatchType = iota
	PrefixMatch
	SuffixMatch
	SubMatch
	RegExMatch
)

var (
	ErrNotExist = errors.New("does not exist")
)

type DataTypes interface {
	Opaque | Refrence
}

type Object[T DataTypes] interface {
	Children() []string
	// Values is every value set on this object by name, and Objects every child,
	// in no order: a reader that maps an object onto a type walks them once.
	Values() iter.Seq2[string, T]
	Objects() iter.Seq2[string, Object[T]]
	Child(any) Selector[T]
	CreatePath(path ...string) (Object[T], error)
	Fetch(path ...string) (Object[T], error)
	// At is Fetch of one name, which a variadic call through this interface cannot be
	// without allocating its argument.
	At(name string) (Object[T], error)
	Set(string, T)
	Get(string) T
	GetString(string) (string, error)
	GetInt(string) (int, error)
	GetBool(string) (bool, error)
	// DeleteValue drops the value at a name and keeps any subtree under it: a
	// resolved reference nests `{kind: id}` under the name an access block may also
	// sit at.
	DeleteValue(string)
	Delete(string)
	Move(string, string) error // rename attribute
	Map() map[string]any
	Flat() map[string]any
	Clone() Object[T]
	Match(string, MatchType) ([]Object[T], error)
}

type Selector[T DataTypes] interface {
	Name() string
	Exists() bool
	Rename(string) error       // rename self in parent
	Move(string, string) error // rename attribute
	Set(string, T) error
	Get(string) (T, error)
	GetString(string) (string, error)
	GetInt(string) (int, error)
	GetBool(string) (bool, error)
	Delete(string)
	Add(Object[T]) error
	Object() (Object[T], error)
}

type Opaque []byte

type Refrence any

type Resolver[T DataTypes] interface {
	Root() Object[T]
	Resolve(path ...string) (Object[T], error)
}
