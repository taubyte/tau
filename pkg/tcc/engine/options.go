package engine

import (
	"errors"

	yaseer "github.com/taubyte/tau/pkg/yaseer"
)

func Path(path ...StringMatch) Option {
	return func(a *Attribute) {
		a.Path = path
	}
}

func Captures() Option {
	return func(a *Attribute) {
		a.Captures = true
	}
}

func Required() Option {
	return func(a *Attribute) {
		a.Required = true
	}
}

// NamedBy holds the key each instance of a group is written under, its file name
// or its key in a map, to the options' validators, as an attribute's value is.
func NamedBy(opts ...Option) NodeOption {
	return func(n *Node) {
		key := &Attribute{Name: "key", Type: TypeString}
		for _, opt := range opts {
			opt(key)
		}
		n.Key = key
	}
}

// checkKey refuses a key this node's NamedBy rule does not admit.
func (n *Node) checkKey(key string, at *yaseer.Query) error {
	if n.Key == nil || n.Key.Validator == nil {
		return nil
	}
	if err := n.Key.Validator(key); err != nil {
		filePath, line, column := at.Location()
		return located(filePath, line, column, err)
	}
	return nil
}

// RequiredGroup refuses a document that leaves this group out or declares it with
// no entries.
func RequiredGroup() NodeOption {
	return func(n *Node) {
		n.Required = true
	}
}

func Default[T any](val T) Option {
	return func(a *Attribute) {
		a.Default = val
	}
}

func Validator[T any](validator func(T) error) Option {
	return func(a *Attribute) {
		a.Validator = func(a any) error {
			switch b := a.(type) {
			case T:
				return validator(b)
			default:
				return errors.New("invalid type passed to validator")
			}
		}
	}
}
