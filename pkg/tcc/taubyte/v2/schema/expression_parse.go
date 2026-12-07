//go:build !js

package schema

import (
	"errors"
	"fmt"

	"github.com/expr-lang/expr/file"
	"github.com/expr-lang/expr/parser"
)

func checkExpression(s string) error {
	if _, err := parser.Parse(s); err != nil {
		return expressionFault(err)
	}
	return nil
}

// expressionFault turns the parser's positioned error into one positioned in the value.
// The parser counts columns from 0 at the start of what it was given, which IS the value.
func expressionFault(err error) error {
	var located *file.Error
	if !errors.As(err, &located) {
		return fmt.Errorf("invalid expression: %w", err)
	}
	return &ExpressionError{Offset: max(located.Column, 0), Detail: located.Message}
}
