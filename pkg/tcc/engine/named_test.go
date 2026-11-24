package engine

import (
	"errors"
	"testing"

	"gotest.tools/v3/assert"
)

func namedSchema() Schema {
	lower := Validator(func(s string) error {
		for _, r := range s {
			if r < 'a' || r > 'z' {
				return errors.New("`" + s + "` is not lower case")
			}
		}
		return nil
	})
	return SchemaDefinition(Root(Attributes(String("id")),
		DefineGroup("things", DefineIter([]*Attribute{String("id", Required())}, NamedBy(lower))),
		DefineGroup("table", DefineIter([]*Attribute{String("v")}, NamedBy(lower))),
		DefineGroup("loose", DefineIter([]*Attribute{String("v")})),
	).With(Leaf("config"), Identity("id", "name")))
}

func TestAKeyIsHeldToItsGroupsRule(t *testing.T) {
	ok := map[string]string{
		"/config.yaml":     "id: p\ntable:\n    a:\n        v: x\nloose:\n    Any_Key:\n        v: x\n",
		"/things/one.yaml": "id: one\n",
	}
	_, err := processFiles(t, namedSchema(), nil, nil, ok)
	assert.NilError(t, err, "a group with no rule takes any key")

	// a document's file name
	_, err = processFiles(t, namedSchema(), nil, nil, map[string]string{
		"/config.yaml": "id: p\n", "/things/One.yaml": "id: one\n",
	})
	assert.ErrorContains(t, err, "`One` is not lower case")

	// and a key in a map, located where it is written
	_, err = processFiles(t, namedSchema(), nil, nil, map[string]string{
		"/config.yaml": "id: p\ntable:\n    B:\n        v: x\n",
	})
	assert.ErrorContains(t, err, "`B` is not lower case")
	var at *LocatedError
	assert.Assert(t, errors.As(err, &at), "%v", err)
	assert.Equal(t, at.File, "/config.yaml")
}
