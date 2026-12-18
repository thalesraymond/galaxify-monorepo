package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
)

// BatchDrainer executes one bounded transactional outbox drain.
type BatchDrainer interface {
	DrainBatch(ctx context.Context, maxRows int32) events.DrainResult
}

// StopReason identifies why a scheduled relay invocation stopped.
type StopReason string

const (
	StopReasonEmpty           StopReason = "empty"
	StopReasonBatchCap        StopReason = "batch_cap"
	StopReasonRetryExhaustion StopReason = "retry_exhaustion"
	StopReasonDeadline        StopReason = "deadline"
	StopReasonCanceled        StopReason = "canceled"
)

// Summary records the outcome of a single scheduled relay invocation.
type Summary struct {
	AttemptedBatches int
	PublishedEvents  int
	FailedEvents     int
	CapacityLimited  bool
	StopReason       StopReason
}

// Runner executes bounded outbox drain batches for one service database.
type Runner struct {
	drainer     BatchDrainer
	cfg         Config
	logger      *slog.Logger
	randFloat64 func() float64
	sleep       func(context.Context, time.Duration) error
}

// RunnerOption configures a Runner.
type RunnerOption func(*Runner)

// WithConfig sets the relay execution configuration.
func WithConfig(cfg Config) RunnerOption {
	return func(r *Runner) {
		r.cfg = cfg
	}
}

// WithLogger sets the structured logger for the runner.
func WithLogger(logger *slog.Logger) RunnerOption {
	return func(r *Runner) {
		if logger != nil {
			r.logger = logger
		}
	}
}

// WithRandFloat64 sets the RNG source in [0.0, 1.0) for deterministic backoff tests.
func WithRandFloat64(fn func() float64) RunnerOption {
	return func(r *Runner) {
		if fn != nil {
			r.randFloat64 = fn
		}
	}
}

// WithSleep sets the sleep implementation for deterministic backoff tests.
func WithSleep(fn func(context.Context, time.Duration) error) RunnerOption {
	return func(r *Runner) {
		if fn != nil {
			r.sleep = fn
		}
	}
}

// NewRunner constructs a scheduled outbox relay Runner.
func NewRunner(drainer BatchDrainer, opts ...RunnerOption) *Runner {
	r := &Runner{
		drainer:     drainer,
		cfg:         DefaultConfig(),
		logger:      slog.Default(),
		randFloat64: rand.Float64,
		sleep:       sleepWithContext,
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Run drains pending outbox rows until an empty batch, batch cap, retry exhaustion,
// execution budget deadline, or cancellation (SIGTERM).
// loopCtx controls whether new batches or backoff waits may start; batchCtx bounds
// in-flight database and broker I/O.
func (r *Runner) Run(loopCtx, batchCtx context.Context) (Summary, error) {
	var summary Summary
	consecutiveFailures := 0

	for summary.AttemptedBatches < r.cfg.MaxBatches {
		if err := loopCtx.Err(); err != nil {
			summary.StopReason = stopReasonForContextErr(err)
			return summary, err
		}

		res := r.drainer.DrainBatch(batchCtx, r.cfg.BatchSize)
		summary.AttemptedBatches++
		summary.PublishedEvents += res.Published
		summary.FailedEvents += res.Failed

		if res.Empty() {
			summary.StopReason = StopReasonEmpty
			r.logger.Info("outbox relay completed",
				"service", r.cfg.ServiceName,
				"stop_reason", summary.StopReason,
				"attempted_batches", summary.AttemptedBatches,
				"published_events", summary.PublishedEvents,
			)
			return summary, nil
		}

		if res.HasFailure() {
			consecutiveFailures++
			r.logger.Warn("outbox relay batch failed",
				"service", r.cfg.ServiceName,
				"attempt", summary.AttemptedBatches,
				"consecutive_failures", consecutiveFailures,
				"claimed", res.Claimed,
				"published", res.Published,
				"failed", res.Failed,
				"error", res.Err,
			)

			if err := batchCtx.Err(); err != nil {
				summary.StopReason = stopReasonForContextErr(err)
				return summary, err
			}
			if consecutiveFailures >= r.cfg.MaxConsecutiveFailures {
				summary.StopReason = StopReasonRetryExhaustion
				return summary, fmt.Errorf("outbox relay stopped after %d consecutive failed batches", consecutiveFailures)
			}
			if summary.AttemptedBatches >= r.cfg.MaxBatches {
				break
			}

			wait := r.backoffDuration(consecutiveFailures)
			if err := r.sleep(loopCtx, wait); err != nil {
				summary.StopReason = stopReasonForContextErr(err)
				return summary, err
			}
			continue
		}

		// A fully successful batch resets only the consecutive-failure counter.
		consecutiveFailures = 0
	}

	if err := loopCtx.Err(); err != nil {
		summary.StopReason = stopReasonForContextErr(err)
		return summary, err
	}

	summary.StopReason = StopReasonBatchCap
	if consecutiveFailures > 0 {
		return summary, fmt.Errorf("outbox relay reached batch cap (%d) with unresolved failure", r.cfg.MaxBatches)
	}

	summary.CapacityLimited = true
	r.logger.Warn("outbox relay reached batch cap; remaining rows deferred to next schedule",
		"service", r.cfg.ServiceName,
		"stop_reason", summary.StopReason,
		"capacity_limited", summary.CapacityLimited,
		"attempted_batches", summary.AttemptedBatches,
		"published_events", summary.PublishedEvents,
	)
	return summary, nil
}

func (r *Runner) backoffDuration(consecutiveFailures int) time.Duration {
	capDuration := r.cfg.BaseBackoff
	for i := 1; i < consecutiveFailures; i++ {
		capDuration *= 2
		if capDuration >= r.cfg.MaxBackoff {
			capDuration = r.cfg.MaxBackoff
			break
		}
	}
	if capDuration > r.cfg.MaxBackoff {
		capDuration = r.cfg.MaxBackoff
	}
	jitter := r.randFloat64()
	if jitter < 0 {
		jitter = 0
	} else if jitter > 1 {
		jitter = 1
	}
	return time.Duration(float64(capDuration) * jitter)
}

func stopReasonForContextErr(err error) StopReason {
	if errors.Is(err, context.DeadlineExceeded) {
		return StopReasonDeadline
	}
	return StopReasonCanceled
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
