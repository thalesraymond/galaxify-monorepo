package events

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

var (
	// ErrRetryable marks a transient or missing-provisioning failure that should
	// be retried with bounded delayed backoff.
	ErrRetryable = errors.New("retryable error")

	// ErrNonRetryable marks a terminal contract, validation, or domain failure
	// that must route directly to the dead-letter exchange without retrying.
	ErrNonRetryable = errors.New("non-retryable error")
)

type classifiedError struct {
	err       error
	retryable bool
}

func (e *classifiedError) Error() string {
	return e.err.Error()
}

func (e *classifiedError) Unwrap() error {
	return e.err
}

func (e *classifiedError) Is(target error) bool {
	if e.retryable && target == ErrRetryable {
		return true
	}
	if !e.retryable && target == ErrNonRetryable {
		return true
	}
	return false
}

// Retryable wraps err so IsRetryable returns true and errors.Is(err, ErrRetryable)
// matches, overriding any inner classification or default inference.
// Returns nil when err is nil.
func Retryable(err error) error {
	if err == nil {
		return nil
	}
	return &classifiedError{err: err, retryable: true}
}

// NonRetryable wraps err so IsRetryable returns false and errors.Is(err, ErrNonRetryable)
// matches, overriding any inner classification or default inference.
// Returns nil when err is nil.
func NonRetryable(err error) error {
	if err == nil {
		return nil
	}
	return &classifiedError{err: err, retryable: false}
}

// IsRetryable classifies err as retryable or non-retryable.
// Explicit Retryable/NonRetryable wrappers take precedence (outermost wins),
// followed by transient PostgreSQL SQLSTATEs and network/timeout errors.
// Unknown or unmarked errors fail closed (non-retryable).
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}

	var ce *classifiedError
	if errors.As(err, &ce) {
		return ce.retryable
	}

	if errors.Is(err, ErrNonRetryable) {
		return false
	}
	if errors.Is(err, ErrRetryable) {
		return true
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if isNonRetryableSQLState(pgErr.Code) {
			return false
		}
		if isRetryableSQLState(pgErr.Code) {
			return true
		}
		return false
	}

	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return false
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}

	return false
}

func isNonRetryableSQLState(code string) bool {
	return strings.HasPrefix(code, "22") || strings.HasPrefix(code, "23")
}

func isRetryableSQLState(code string) bool {
	if strings.HasPrefix(code, "08") || strings.HasPrefix(code, "53") {
		return true
	}
	switch code {
	case "40001", "40P01", "57P01", "57P02", "57P03":
		return true
	default:
		return false
	}
}
