package main

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
)

type chainDiagnosticError struct {
	value string
	cause error
}

func (e *chainDiagnosticError) Error() string {
	return e.value
}

func (e *chainDiagnosticError) Unwrap() error {
	return e.cause
}

func (e *chainDiagnosticError) Diagnostic() string {
	return e.value
}

func TestWalkErrorChainVisitsWrappedAndJoinedDiagnostics(t *testing.T) {
	first := &chainDiagnosticError{value: "first"}
	second := &chainDiagnosticError{value: "second"}
	err := fmt.Errorf("outer: %w", errors.Join(
		fmt.Errorf("left: %w", first),
		fmt.Errorf("right: %w", second),
	))
	var got []string
	walkErrorChain(err, func(current error) {
		if diagnosticErr, ok := current.(interface{ Diagnostic() string }); ok {
			got = append(got, diagnosticErr.Diagnostic())
		}
	})
	if want := []string{"first", "second"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("nested diagnostic traversal = %v, want %v", got, want)
	}
}
