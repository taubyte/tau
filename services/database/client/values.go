package client

import (
	"fmt"
	"time"

	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
)

// ArmHeader names the tier arm a refusal is, where its code also stands for a refusal
// of the service's own: NotFound is a miss and an undeclared database, and
// InvalidArgument a malformed document and a hole in the address.
const ArmHeader = "Tau-Database-Arm"

// The arms ArmHeader names.
const (
	ArmMiss      = "miss"
	ArmMalformed = "malformed"
	ArmStatement = "statement"
	ArmWidth     = "width"
)

// Cell is one wire value as Go holds it.
func Cell(v *databasev1.SQLValue) any {
	switch value := v.GetValue().(type) {
	case *databasev1.SQLValue_Text:
		return value.Text
	case *databasev1.SQLValue_Integer:
		return value.Integer
	case *databasev1.SQLValue_Real:
		return value.Real
	case *databasev1.SQLValue_Boolean:
		return value.Boolean
	case *databasev1.SQLValue_Blob:
		return value.Blob
	default:
		return nil
	}
}

// ValueOf is one Go value on the wire. A type the wire has no case for travels as
// its text, a time as RFC 3339.
func ValueOf(v any) *databasev1.SQLValue {
	out := &databasev1.SQLValue{}
	ValueInto(out, v)
	return out
}

// ValueInto is ValueOf into a value the caller holds.
func ValueInto(out *databasev1.SQLValue, v any) {
	switch value := v.(type) {
	case nil:
		out.Value = &databasev1.SQLValue_Null{Null: true}
	case string:
		out.Value = &databasev1.SQLValue_Text{Text: value}
	case []byte:
		out.Value = &databasev1.SQLValue_Blob{Blob: value}
	case bool:
		out.Value = &databasev1.SQLValue_Boolean{Boolean: value}
	case int64:
		out.Value = &databasev1.SQLValue_Integer{Integer: value}
	case int:
		out.Value = &databasev1.SQLValue_Integer{Integer: int64(value)}
	case int32:
		out.Value = &databasev1.SQLValue_Integer{Integer: int64(value)}
	case float64:
		out.Value = &databasev1.SQLValue_Real{Real: value}
	case float32:
		out.Value = &databasev1.SQLValue_Real{Real: float64(value)}
	case time.Time:
		out.Value = &databasev1.SQLValue_Text{Text: value.Format(time.RFC3339Nano)}
	default:
		out.Value = &databasev1.SQLValue_Text{Text: fmt.Sprint(value)}
	}
}
