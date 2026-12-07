package engine

import (
	"errors"
	"fmt"

	yaseer "github.com/taubyte/tau/pkg/yaseer"
)

// LocatedError is an error carrying the source position it was found at, so a
// consumer attributes it to a file/line/column by reading fields instead of
// parsing the message. Error() renders exactly the "file:line:col: msg" form
// these errors have always had, so message-matching callers are unaffected.
type LocatedError struct {
	File         string
	Line, Column int
	// Field is the authored path of the value at fault, from the document; nil when the
	// error is about no one value.
	Field []string
	Err   error
}

func (e *LocatedError) Error() string {
	switch {
	case e.File == "":
		return e.Err.Error()
	case e.Line > 0 && e.Column > 0:
		return fmt.Sprintf("%s:%d:%d: %s", e.File, e.Line, e.Column, e.Err)
	case e.Line > 0:
		return fmt.Sprintf("%s:%d: %s", e.File, e.Line, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.File, e.Err)
}

func (e *LocatedError) Unwrap() error { return e.Err }

// unparsed is the syntax error of the document q reads, where it breaks. A document that
// does not parse has nothing in it to miss: its first required field or group would be
// reported absent, and the syntax error nowhere.
func unparsed(q *yaseer.Query) error {
	var bad *yaseer.YAMLError
	if errors.As(q.Unreadable(), &bad) {
		return located(bad.FilePath, bad.Line, bad.Column, bad.Err)
	}
	return nil
}

// locatedValue is err about the value q reads, at its position and its field.
func locatedValue(q *yaseer.Query, err error) error {
	filePath, line, column := q.Location()
	if filePath == "" {
		return err
	}
	return &LocatedError{File: filePath, Line: line, Column: column, Field: q.Keys(), Err: err}
}

// locatedMissing is err about a value not written at path under q, whose field is where
// it belongs: as far as the path resolves when it names a choice.
func locatedMissing(q *yaseer.Query, path []StringMatch, err error) error {
	filePath, line, column := q.Location()
	if filePath == "" {
		return err
	}
	field := plainStrings(path)
	if field == nil {
		field = resolvedPath(path, q)
	}
	return &LocatedError{File: filePath, Line: line, Column: column, Field: append(q.Keys(), field...), Err: err}
}

// located attaches a source position to err, or returns it unchanged when there
// is no file to attach.
func located(filePath string, line, column int, err error) error {
	if filePath == "" {
		return err
	}
	return &LocatedError{File: filePath, Line: line, Column: column, Err: err}
}
