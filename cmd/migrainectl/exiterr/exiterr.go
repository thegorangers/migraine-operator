// Package exiterr lets RunE handlers signal a specific process exit code
// without giving up cobra's standard error printing.
package exiterr

import "fmt"

type Err struct {
	Code int
	Err  error
}

func (e *Err) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *Err) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func New(code int, format string, a ...any) *Err {
	return &Err{Code: code, Err: fmt.Errorf(format, a...)}
}
