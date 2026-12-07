package engine

import (
	"errors"
	"testing"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/tcc/object"
	yaseer "github.com/taubyte/tau/pkg/yaseer"
	"gotest.tools/v3/assert"
)

func TestNode_HasRequiredAttributes(t *testing.T) {
	node1 := &Node{
		Attributes: []*Attribute{
			{Name: "attr1", Required: true},
		},
	}
	assert.Equal(t, node1.hasRequiredAttributes(), true)

	node2 := &Node{
		Attributes: []*Attribute{
			{Name: "attr1", Required: false},
		},
	}
	assert.Equal(t, node2.hasRequiredAttributes(), false)

	node3 := &Node{
		Attributes: []*Attribute{},
	}
	assert.Equal(t, node3.hasRequiredAttributes(), false)
}

func TestInferPathQuery_StringPath(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test/path1/path2", 0755)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	query := sr.Query()
	query = query.Get("path1")

	path := []StringMatch{"path2"}
	resultQuery, lastMatch, err := inferPathQuery(path, query)

	assert.NilError(t, err)
	assert.Assert(t, resultQuery != nil)
	// the last segment, and the DECLARED path's segments relative to the query passed in
	assert.Equal(t, lastMatch, "path2")
	assert.DeepEqual(t, resolvedPath(path, query), []string{"path2"})
}

func TestInferPathQuery_StringMatcher(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test/match2", 0755)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	resultQuery, last, err := inferPathQuery([]StringMatch{Either("match1", "match2")}, sr.Query())
	assert.NilError(t, err)
	assert.Assert(t, resultQuery != nil)
	// the RESOLVED segments, so a caller can report where it actually looked
	assert.Equal(t, last, "match2")
	assert.DeepEqual(t, resolvedPath([]StringMatch{"absent", Either("match1", "match2")}, sr.Query()), []string{"absent"})
	assert.DeepEqual(t, resolvedPath([]StringMatch{Either("match1", "match2")}, sr.Query()), []string{"match2"})
}

func TestInferPathQuery_AmbiguousMatchIsRejected(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test/match1", 0755)
	fs.MkdirAll("/test/match2", 0755)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	_, _, err = inferPathQuery([]StringMatch{Either("match1", "match2")}, sr.Query())
	assert.ErrorContains(t, err, "ambiguous path")
	// deterministic message whatever order the keys came back in
	assert.ErrorContains(t, err, "match1 and match2")
}

func TestInferPathQuery_StringMatcherNotFound(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test/other", 0755)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	query := sr.Query()
	matcher := Either("match1", "match2")

	path := []StringMatch{matcher}
	_, _, err = inferPathQuery(path, query)

	assert.ErrorContains(t, err, "can't find match for path")
}

func TestGetValue_AllTypes(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test/type1/it1", 0755)
	fs.WriteFile("/test/type1/it1/name.yaml", []byte("it1"), 0644)
	fs.WriteFile("/test/type1/it1/question.yaml", []byte("really: true"), 0644)
	fs.WriteFile("/test/type1/it1/count.yaml", []byte("1"), 0644)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	query := sr.Query().Get("type1").Get("it1").Get("name")
	val, err := getValue(query, &Attribute{Type: TypeString})
	assert.NilError(t, err)
	assert.Equal(t, val, "it1")

	query = sr.Query().Get("type1").Get("it1").Get("question").Get("really")
	val, err = getValue(query, &Attribute{Type: TypeBool})
	assert.NilError(t, err)
	assert.Equal(t, val, true)

	query = sr.Query().Get("type1").Get("it1").Get("count")
	val, err = getValue(query, &Attribute{Type: TypeInt})
	assert.NilError(t, err)
	assert.Equal(t, val, 1)

	fs.WriteFile("/test/type1/it1/float.yaml", []byte("3.14"), 0644)
	query = sr.Query().Get("type1").Get("it1").Get("float")
	val, err = getValue(query, &Attribute{Type: TypeFloat})
	assert.NilError(t, err)
	assert.Equal(t, val, 3.14)

	fs.WriteFile("/test/type1/it1/slice.yaml", []byte("- item1\n- item2"), 0644)
	query = sr.Query().Get("type1").Get("it1").Get("slice")
	val, err = getValue(query, &Attribute{Type: TypeStringSlice})
	assert.NilError(t, err)
	slice := val.([]string)
	assert.Equal(t, len(slice), 2)
	assert.Equal(t, slice[0], "item1")
	assert.Equal(t, slice[1], "item2")
}

func TestGetValue_UnsupportedType(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test/type1/it1", 0755)
	fs.WriteFile("/test/type1/it1/name.yaml", []byte("it1"), 0644)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	query := sr.Query().Get("type1").Get("it1").Get("name")
	_, err = getValue(query, &Attribute{Name: "name", Type: Type(999)})

	assert.ErrorIs(t, err, errors.ErrUnsupported)
	assert.ErrorContains(t, err, "unsupported type for attribute 'name'")

	fs.WriteFile("/test/type1/it1/block.yaml", []byte("a: 1\n"), 0644)
	block := sr.Query().Get("type1").Get("it1").Get("block")
	for typ, says := range map[Type]string{
		TypeInt: "int", TypeBool: "bool", TypeFloat: "float", TypeString: "string", TypeStringSlice: "string slice",
	} {
		_, err = getValue(block, &Attribute{Name: "block", Type: typ})
		assert.ErrorContains(t, err, "failed to get "+says+" value for attribute 'block'")
	}
}

func TestSetAttributes_KeyAttribute(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test/keyname", 0755)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	node := &Node{
		Attributes: []*Attribute{
			{
				Name:     "keyAttr",
				Type:     TypeString,
				Captures: true,
				Path:     []StringMatch{"keyname"},
			},
		},
	}

	obj := object.New[object.Refrence]()
	query := sr.Query()

	err = setAttributes(node, obj, query, walk{})

	assert.NilError(t, err)
	assert.Equal(t, obj.Get("keyAttr"), object.Refrence("keyname"))
}

func TestSetAttributes_KeyAttributeEmpty(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test/type1", 0755)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	node := &Node{
		Attributes: []*Attribute{
			{
				Name:     "keyAttr",
				Type:     TypeString,
				Captures: true,
				Path:     []StringMatch{"type1"},
			},
		},
	}

	obj := object.New[object.Refrence]()
	query := sr.Query()

	err = setAttributes(node, obj, query, walk{})

	assert.NilError(t, err)
	assert.Equal(t, obj.Get("keyAttr"), object.Refrence("type1"))
}

func TestSetAttributes_WithDefault(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test", 0755)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	node := &Node{
		Attributes: []*Attribute{
			{
				Name:    "attr1",
				Type:    TypeString,
				Default: "default-value",
			},
		},
	}

	obj := object.New[object.Refrence]()
	query := sr.Query().Get("nonexistent")

	err = setAttributes(node, obj, query, walk{})

	assert.NilError(t, err)
	assert.Equal(t, obj.Get("attr1"), "default-value")
}

func TestSetAttributes_WithValidator(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test/type1/it1", 0755)
	fs.WriteFile("/test/type1/it1/name.yaml", []byte("valid"), 0644)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	validator := func(val any) error {
		if val.(string) != "valid" {
			return errors.New("validation failed")
		}
		return nil
	}

	node := &Node{
		Attributes: []*Attribute{
			{
				Name:      "attr1",
				Type:      TypeString,
				Validator: validator,
				Path:      []StringMatch{"type1", "it1", "name"},
			},
		},
	}

	obj := object.New[object.Refrence]()
	query := sr.Query()

	err = setAttributes(node, obj, query, walk{})

	assert.NilError(t, err)
	assert.Equal(t, obj.Get("attr1"), "valid")
}

func TestSetAttributes_RequiredError(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test", 0755)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	node := &Node{
		Attributes: []*Attribute{
			{
				Name:     "attr1",
				Type:     TypeString,
				Required: true,
			},
		},
	}

	obj := object.New[object.Refrence]()
	query := sr.Query().Get("nonexistent")

	err = setAttributes(node, obj, query, walk{})

	assert.ErrorContains(t, err, "")
}

func TestSetAttributes_NoAttributes(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test", 0755)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	node := &Node{
		Attributes: []*Attribute{},
	}

	obj := object.New[object.Refrence]()
	query := sr.Query()

	err = setAttributes(node, obj, query, walk{})

	assert.NilError(t, err)
}

func TestSetAttributes_NoPathUsesName(t *testing.T) {
	fs := fsys.NewMem()
	fs.MkdirAll("/test/type1/it1", 0755)
	fs.WriteFile("/test/type1/it1/name.yaml", []byte("it1"), 0644)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	node := &Node{
		Attributes: []*Attribute{
			{
				Name: "name",
				Type: TypeString,
			},
		},
	}

	obj := object.New[object.Refrence]()
	query := sr.Query().Get("type1").Get("it1")

	err = setAttributes(node, obj, query, walk{})

	assert.NilError(t, err)
	assert.Equal(t, obj.Get("name"), "it1")
}

func TestInferPathQuery_UnlistableParentNamesTheListing(t *testing.T) {
	fs := fsys.NewMem()
	fs.WriteFile("/test/doc.yaml", []byte("m: text\n"), 0644)

	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/test"))
	assert.NilError(t, err)

	_, _, err = inferPathQuery([]StringMatch{"doc", "m", Either("a", "b")}, sr.Query())
	assert.ErrorContains(t, err, "list path matches failed")
}
