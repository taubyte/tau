package engine

import (
	"testing"

	"github.com/spf13/afero"
	yaseer "github.com/taubyte/tau/pkg/yaseer"
	"gotest.tools/v3/assert"
)

func loadAttr(t *testing.T, body string, attr *Attribute) (any, error) {
	t.Helper()
	fs := afero.NewMemMapFs()
	assert.NilError(t, fs.MkdirAll("/t", 0755))
	assert.NilError(t, afero.WriteFile(fs, "/t/"+attr.Name+".yaml", []byte(body), 0644))
	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/t"))
	assert.NilError(t, err)
	obj, err := load(&Node{Attributes: []*Attribute{attr}}, sr.Query(), walk{})
	if err != nil {
		return nil, err
	}
	return obj.Get(attr.Name), nil
}

func TestScalarNotationIsTolerated(t *testing.T) {
	t.Run("an unquoted number satisfies a string field", func(t *testing.T) {
		v, err := loadAttr(t, "485476045\n", String("s"))
		assert.NilError(t, err)
		assert.Equal(t, v, "485476045")
	})

	t.Run("a quoted number satisfies an integer field", func(t *testing.T) {
		v, err := loadAttr(t, `"8080"`+"\n", Int("i"))
		assert.NilError(t, err)
		assert.Equal(t, v, 8080)
	})

	t.Run("a non-numeric string in an integer field is still an error", func(t *testing.T) {
		_, err := loadAttr(t, "not_a_number\n", Int("i"))
		assert.Assert(t, err != nil, "a value that is not a number must not be coerced into one")
	})

	t.Run("a number is not a boolean", func(t *testing.T) {
		// Nothing is coerced INTO a bool: 1 is not true. This is the case the
		// notation argument does not cover.
		_, err := loadAttr(t, "1\n", Bool("b"))
		assert.ErrorContains(t, err, "wrong type")
	})

	t.Run("a mistyped value is reported, not dropped", func(t *testing.T) {
		// Present and wrong is an error, though the field is optional.
		_, err := loadAttr(t, "notanumber\n", Int("i"))
		assert.ErrorContains(t, err, "wrong type")
	})

	// NB a bool authored where a string is declared decodes to "true": go-yaml
	// renders any scalar into a string, before any of this. Partial validation
	// is stricter (it rejects a Go bool for a string field), which is the safe
	// direction — an editor warns about something the compiler would accept,
	// never the reverse.
	t.Run("yaml itself renders a bool into a string field", func(t *testing.T) {
		v, err := loadAttr(t, "true\n", String("s"))
		assert.NilError(t, err)
		assert.Equal(t, v, "true")
	})
}

func TestCheckTypeAgreesWithCoercion(t *testing.T) {
	root := []*Node{DefineGroup("g", DefineIter([]*Attribute{
		String("s"), Int("i"), Bool("b"),
	}))}
	assert.NilError(t, ValidateField(root, "g", []string{"s"}, 485476045))
	assert.NilError(t, ValidateField(root, "g", []string{"i"}, "8080"))
	assert.ErrorContains(t, ValidateField(root, "g", []string{"i"}, "eighty"), "expects integer")
	assert.ErrorContains(t, ValidateField(root, "g", []string{"s"}, true), "expects string")
	assert.ErrorContains(t, ValidateField(root, "g", []string{"b"}, 1), "expects boolean")

	// Numeric-ness is decided by kind on both sides.
	for _, n := range []any{int8(5), int16(5), int32(5), int64(5), uint(5), uint32(5), float32(1.5), 5.5} {
		assert.NilError(t, ValidateField(root, "g", []string{"s"}, n),
			"every numeric kind renders into a string field: %T", n)
	}
	for _, n := range []any{int8(5), int16(5), int32(5), uint32(5)} {
		assert.NilError(t, ValidateField(root, "g", []string{"i"}, n),
			"every whole-number kind is an integer: %T", n)
	}
	// ...but a float is not a whole number, however it was written.
	assert.ErrorContains(t, ValidateField(root, "g", []string{"i"}, 5.5), "expects integer")
}

func TestEveryGoNumberIsANumber(t *testing.T) {
	type testCase struct {
		v       any
		text    string
		integer bool
	}
	for _, c := range []testCase{
		{int(-1), "-1", true}, {int8(-8), "-8", true}, {int16(16), "16", true}, {int32(32), "32", true}, {int64(64), "64", true},
		{uint(1), "1", true}, {uint8(8), "8", true}, {uint16(16), "16", true}, {uint32(32), "32", true}, {uint64(64), "64", true},
		{float32(1.5), "1.5", false}, {float64(2.25), "2.25", false},
	} {
		text, ok := numberString(c.v)
		assert.Assert(t, ok, "%T", c.v)
		assert.Equal(t, text, c.text, "%T", c.v)
		assert.Equal(t, isInteger(c.v), c.integer, "%T", c.v)
	}
	_, ok := numberString("7")
	assert.Assert(t, !ok, "a string is not a number")
	assert.Assert(t, !isInteger(true))
}
