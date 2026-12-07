package utils

import (
	"errors"
	"fmt"
	"path"

	"github.com/taubyte/tau/pkg/tcc/object"
	"github.com/taubyte/tau/pkg/tcc/transform"
)

// The name->id index is keyed by the path of scopes a resource sits in, so building it
// means reading each scope's name — and which field that is comes from the schema
// (engine.Identity), carried down rather than assumed here.
func objectsPathToStringPath(opath []any, nameField string, rest ...string) (string, error) {
	ret := make([]string, 0, len(opath))
	for _, p := range opath {
		op, ok := p.(object.Object[object.Refrence])
		if !ok {
			return "", fmt.Errorf("path contains invalid type %T", p)
		}
		no := op.Get(nameField)
		if no == nil {
			return "", fmt.Errorf("path contains no name")
		}
		nameStr, ok := no.(string)
		if !ok {
			return "", fmt.Errorf("name is not a string")
		}
		ret = append(ret, nameStr)
	}
	return path.Join(append(ret, rest...)...), nil
}

func IndexById(ct transform.Context[object.Refrence], group, name, id, nameField string) error {
	ctp := ct.Path()
	if len(ctp) == 0 {
		return errors.New("context path is empty")
	}

	op, err := objectsPathToStringPath(ctp[1:], nameField, group, name)
	if err != nil {
		return err
	}

	_, err = ct.Store().String(op).Set(id)

	return err
}

// ScopeName is the scope a context path is at, as slash-joined scope names with "" the
// project root.
func ScopeName(ct transform.Context[object.Refrence], nameField string) (string, error) {
	ctp := ct.Path()
	if len(ctp) == 0 {
		return "", errors.New("context path is empty")
	}
	return objectsPathToStringPath(ctp[1:], nameField)
}

// ResolveName is the id of group's resource called name in scope, and nowhere else.
func ResolveName(store transform.Store[object.Refrence], scope, group, name string) (string, error) {
	key := path.Join(scope, group, name)
	if !store.String(key).Exist() {
		where := "the project root"
		if scope != "" {
			where = "/" + scope
		}
		return "", fmt.Errorf("no %s named %q in %s", group, name, where)
	}
	return store.String(key).Get(), nil
}
