package binding

import (
	"errors"
	"fmt"
)

// The kinds of failure, for errors.Is. Every error the Binder returns is an *Error whose Kind is one of these.
var (
	ErrInvalidSpec    = errors.New("binding: invalid spec")
	ErrInvalidGraph   = errors.New("binding: invalid binding declaration in the graph")
	ErrUndeclaredPath = errors.New("binding: path is not bound by the spec")
	ErrUnknownSource  = errors.New("binding: unknown source")
	ErrBadRequest     = errors.New("binding: bad data request")
	ErrBadParameter   = errors.New("binding: bad parameter")
	ErrFetchFailed    = errors.New("binding: fetch failed")
	ErrFieldMissing   = errors.New("binding: field missing")
	ErrBadValue       = errors.New("binding: bad value")
	ErrInvariant      = errors.New("binding: invariant violated")
	ErrLimitExceeded  = errors.New("binding: limit exceeded")
)

// Error is a typed binding failure. Its text names the source, path, field and parameter, never a value, and never the
// text of the Fetcher's error.
type Error struct {
	Kind   error
	Source string
	Path   string
	Field  string // a field, a column ("column rows.revenue") or a parameter name
	Detail string // a fixed phrase, never data
	Cause  error  // the Fetcher's error, for the operator's log
}

func (e *Error) Error() string {
	s := e.Kind.Error()
	if e.Source != "" {
		s += " source=" + e.Source
	}
	if e.Path != "" {
		s += " path=" + e.Path
	}
	if e.Field != "" {
		s += " field=" + e.Field
	}
	if e.Detail != "" {
		s += " (" + e.Detail + ")"
	}
	return s
}

// Is makes errors.Is(err, ErrFieldMissing) work.
func (e *Error) Is(target error) bool { return target == e.Kind }

// Unwrap returns the Fetcher's error, if any. Log it; do not show it to a model or a user.
func (e *Error) Unwrap() error { return e.Cause }

func fail(kind error, source, path, field, detail string) *Error {
	return &Error{Kind: kind, Source: source, Path: path, Field: field, Detail: detail}
}
func failf(kind error, source, path, field, format string, args ...any) *Error {
	return fail(kind, source, path, field, fmt.Sprintf(format, args...))
}
