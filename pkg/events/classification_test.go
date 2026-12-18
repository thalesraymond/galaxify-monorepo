package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

type fakeNetError struct {
	msg     string
	timeout bool
}

func (e fakeNetError) Error() string   { return e.msg }
func (e fakeNetError) Timeout() bool   { return e.timeout }
func (e fakeNetError) Temporary() bool { return true }

var _ net.Error = fakeNetError{}

func TestErrorClassification(t *testing.T) {
	baseErr := errors.New("boom")

	t.Run("nil errors", func(t *testing.T) {
		if Retryable(nil) != nil {
			t.Fatal("expected Retryable(nil) to return nil")
		}
		if NonRetryable(nil) != nil {
			t.Fatal("expected NonRetryable(nil) to return nil")
		}
		if IsRetryable(nil) {
			t.Fatal("expected IsRetryable(nil) to be false")
		}
	})

	t.Run("explicit wrappers and errors.Is sentinels", func(t *testing.T) {
		rErr := Retryable(baseErr)
		if !IsRetryable(rErr) {
			t.Error("expected Retryable(err) to be retryable")
		}
		if !errors.Is(rErr, ErrRetryable) {
			t.Error("expected errors.Is(Retryable(err), ErrRetryable) to be true")
		}
		if !errors.Is(rErr, baseErr) {
			t.Error("expected errors.Is(Retryable(err), baseErr) to be true")
		}

		nrErr := NonRetryable(baseErr)
		if IsRetryable(nrErr) {
			t.Error("expected NonRetryable(err) to be non-retryable")
		}
		if !errors.Is(nrErr, ErrNonRetryable) {
			t.Error("expected errors.Is(NonRetryable(err), ErrNonRetryable) to be true")
		}
		if !errors.Is(nrErr, baseErr) {
			t.Error("expected errors.Is(NonRetryable(err), baseErr) to be true")
		}

		// Wrapped through fmt.Errorf preserves classification.
		wrapped := fmt.Errorf("handler: %w", rErr)
		if !IsRetryable(wrapped) {
			t.Error("expected wrapped Retryable error to stay retryable")
		}
	})

	t.Run("outermost explicit wrapper takes precedence", func(t *testing.T) {
		if IsRetryable(NonRetryable(Retryable(baseErr))) {
			t.Error("expected NonRetryable(Retryable(err)) to be non-retryable")
		}
		if !IsRetryable(Retryable(NonRetryable(baseErr))) {
			t.Error("expected Retryable(NonRetryable(err)) to be retryable")
		}
		if IsRetryable(NonRetryable(&pgconn.PgError{Code: "40001"})) {
			t.Error("expected NonRetryable to override transient SQLSTATE 40001")
		}
		if !IsRetryable(Retryable(&pgconn.PgError{Code: "23514"})) {
			t.Error("expected Retryable to override SQLSTATE 23514")
		}
	})

	t.Run("PostgreSQL SQLSTATE classification", func(t *testing.T) {
		cases := []struct {
			code string
			want bool
		}{
			{code: "08000", want: true},
			{code: "08006", want: true},
			{code: "40001", want: true},
			{code: "40P01", want: true},
			{code: "53100", want: true},
			{code: "53300", want: true},
			{code: "57P01", want: true},
			{code: "57P02", want: true},
			{code: "57P03", want: true},
			{code: "22000", want: false},
			{code: "22P02", want: false},
			{code: "23505", want: false},
			{code: "23514", want: false},
			{code: "42601", want: false},
		}
		for _, tc := range cases {
			err := fmt.Errorf("db query: %w", &pgconn.PgError{Code: tc.code})
			if got := IsRetryable(err); got != tc.want {
				t.Errorf("IsRetryable(PgError %s) = %v, want %v", tc.code, got, tc.want)
			}
		}
	})

	t.Run("network, timeout, JSON, and unmarked errors", func(t *testing.T) {
		if !IsRetryable(context.DeadlineExceeded) {
			t.Error("expected context.DeadlineExceeded to be retryable")
		}
		if !IsRetryable(fakeNetError{msg: "i/o timeout", timeout: true}) {
			t.Error("expected net.Error to be retryable")
		}

		var syntaxErr *json.SyntaxError
		_ = json.Unmarshal([]byte("{bad"), &struct{}{})
		err := json.Unmarshal([]byte("{bad"), &struct{}{})
		if !errors.As(err, &syntaxErr) {
			t.Fatal("expected *json.SyntaxError")
		}
		if IsRetryable(err) {
			t.Error("expected *json.SyntaxError to be non-retryable")
		}

		if IsRetryable(errors.New("unmarked domain rejection")) {
			t.Error("expected unmarked domain error to fail closed (non-retryable)")
		}
	})
}
