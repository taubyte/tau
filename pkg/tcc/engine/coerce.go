package engine

import (
	"strconv"
	"strings"
)

// Notation tolerance. YAML infers a scalar's type from how it was written, but
// the DSL declares what a field MEANS — and the two disagree over quoting all
// the time. A repository id is a string field routinely authored unquoted
// (`id: 485476045`), and a numeric field is just as routinely authored quoted.
// Rejecting either would be pedantry about notation, not a real disagreement
// about the value, so a scalar is converted to its declared type wherever the
// conversion is unambiguous.
//
// Booleans deliberately do NOT take part. `true` where a string is declared, or
// 1 where a bool is, is a mistake about the field rather than a notation
// choice — and a numeric field given a non-numeric string is a genuine error,
// which is exactly what it stays.
//
// The conversion side and the check side have to agree about what counts as a
// number, and two hand-written lists drift: they once disagreed about int32, so a
// value a numeric field accepted was rejected by a string one. So isInteger asks
// numberString, and numberString is the one list.

// numberString renders any numeric value as its decimal text, reporting false
// for anything that is not a number. The value arrives decoded, as any, so this one
// switch finds its type; the text is the generic helpers'.
func numberString(v any) (string, bool) {
	switch n := v.(type) {
	case int:
		return signedText(n), true
	case int8:
		return signedText(n), true
	case int16:
		return signedText(n), true
	case int32:
		return signedText(n), true
	case int64:
		return signedText(n), true
	case uint:
		return unsignedText(n), true
	case uint8:
		return unsignedText(n), true
	case uint16:
		return unsignedText(n), true
	case uint32:
		return unsignedText(n), true
	case uint64:
		return unsignedText(n), true
	case float32:
		return floatText(n), true
	case float64:
		return floatText(n), true
	}
	return "", false
}

func signedText[N ~int | ~int8 | ~int16 | ~int32 | ~int64](n N) string {
	return strconv.FormatInt(int64(n), 10)
}

func unsignedText[N ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64](n N) string {
	return strconv.FormatUint(uint64(n), 10)
}

func floatText[N ~float32 | ~float64](n N) string {
	return strconv.FormatFloat(float64(n), 'f', -1, 64)
}

// isInteger reports a whole-number value. A float is NOT one: `5.0` was written
// as a float and a field declared integer should say so.
func isInteger(v any) bool {
	switch v.(type) {
	case float32, float64:
		return false
	}
	_, ok := numberString(v)
	return ok
}

// coerceScalar converts an authored scalar to the declared type, reporting
// whether the conversion applied. A value already of the right type never
// reaches here — this is the fallback after a typed read fails.
func coerceScalar(raw any, t Type) (any, bool) {
	switch t {
	case TypeString:
		if s, ok := numberString(raw); ok {
			return s, true
		}
	case TypeInt:
		if s, ok := raw.(string); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
				return n, true
			}
		}
	case TypeFloat:
		if s, ok := raw.(string); ok {
			if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				return f, true
			}
		}
	}
	return nil, false
}

// convertible reports whether a value of the wrong Go type is nonetheless an
// acceptable notation for the declared type — the check-side twin of
// coerceScalar, used by partial validation so it agrees with what will compile.
func convertible(value any, t Type) bool {
	_, ok := coerceScalar(value, t)
	return ok
}
