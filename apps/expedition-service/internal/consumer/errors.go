package consumer

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
)

// classifyDBError wraps transient database failures as events.Retryable while
// failing closed (events.NonRetryable) on data/integrity SQLSTATEs (22xxx/23xxx)
// or errors already explicitly marked non-retryable.
func classifyDBError(op string, err error) error {
	if err == nil {
		return nil
	}
	wrapped := fmt.Errorf("%s: %w", op, err)
	if errors.Is(err, events.ErrNonRetryable) {
		return wrapped
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23")) {
		return events.NonRetryable(wrapped)
	}
	return events.Retryable(wrapped)
}
