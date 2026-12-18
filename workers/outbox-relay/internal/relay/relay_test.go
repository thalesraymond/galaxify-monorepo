package relay

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
)

type fakeBatchDrainer struct {
	results []events.DrainResult
	calls   int
	onCall  func(call int, ctx context.Context)
}

func (f *fakeBatchDrainer) DrainBatch(ctx context.Context, _ int32) events.DrainResult {
	f.calls++
	if f.onCall != nil {
		f.onCall(f.calls, ctx)
	}
	if ctx.Err() != nil {
		return events.DrainResult{Err: ctx.Err()}
	}
	idx := f.calls - 1
	if idx < len(f.results) {
		return f.results[idx]
	}
	return events.DrainResult{}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestRunnerIdleDrainingStopsOnEmptyBatch(t *testing.T) {
	drainer := &fakeBatchDrainer{
		results: []events.DrainResult{{Claimed: 0}},
	}
	runner := NewRunner(drainer, WithLogger(discardLogger()))

	summary, err := runner.Run(t.Context(), t.Context())
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}
	if summary.StopReason != StopReasonEmpty {
		t.Errorf("StopReason = %q, want %q", summary.StopReason, StopReasonEmpty)
	}
	if summary.AttemptedBatches != 1 {
		t.Errorf("AttemptedBatches = %d, want 1", summary.AttemptedBatches)
	}
	if summary.CapacityLimited {
		t.Error("CapacityLimited = true, want false")
	}
}

func TestRunnerMultiBatchBacklogStopsOnEmptyBatch(t *testing.T) {
	drainer := &fakeBatchDrainer{
		results: []events.DrainResult{
			{Claimed: 50, Published: 50},
			{Claimed: 50, Published: 50},
			{Claimed: 12, Published: 12},
			{Claimed: 0},
		},
	}
	runner := NewRunner(drainer, WithLogger(discardLogger()))

	summary, err := runner.Run(t.Context(), t.Context())
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}
	if summary.StopReason != StopReasonEmpty {
		t.Errorf("StopReason = %q, want %q", summary.StopReason, StopReasonEmpty)
	}
	if summary.AttemptedBatches != 4 || summary.PublishedEvents != 112 {
		t.Errorf("summary = %+v, want AttemptedBatches=4 PublishedEvents=112", summary)
	}
}

func TestRunnerBatchCapIncludesFailedAttemptsAndReportsCapacityLimited(t *testing.T) {
	results := make([]events.DrainResult, 0, 20)
	// 1 failed attempt + 19 successful full batches = 20 total attempts.
	results = append(results, events.DrainResult{Claimed: 50, Published: 49, Failed: 1})
	for range 19 {
		results = append(results, events.DrainResult{Claimed: 50, Published: 50})
	}
	// Extra batch that must NOT be attempted because MaxBatches=20 is reached.
	results = append(results, events.DrainResult{Claimed: 10, Published: 10})

	drainer := &fakeBatchDrainer{results: results}
	var sleeps []time.Duration
	runner := NewRunner(
		drainer,
		WithLogger(discardLogger()),
		WithRandFloat64(func() float64 { return 0.5 }),
		WithSleep(func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}),
	)

	summary, err := runner.Run(t.Context(), t.Context())
	if err != nil {
		t.Fatalf("Run() error = %v, want nil (capacity-limited completion)", err)
	}
	if summary.StopReason != StopReasonBatchCap {
		t.Errorf("StopReason = %q, want %q", summary.StopReason, StopReasonBatchCap)
	}
	if !summary.CapacityLimited {
		t.Error("CapacityLimited = false, want true")
	}
	if summary.AttemptedBatches != 20 || drainer.calls != 20 {
		t.Errorf("AttemptedBatches=%d calls=%d, want 20", summary.AttemptedBatches, drainer.calls)
	}
	if summary.PublishedEvents != 49+19*50 || summary.FailedEvents != 1 {
		t.Errorf("summary = %+v, unexpected counts", summary)
	}
	if len(sleeps) != 1 || sleeps[0] != 500*time.Millisecond {
		t.Errorf("sleeps = %v, want [500ms]", sleeps)
	}
}

func TestRunnerRetryExhaustionAndExponentialFullJitterBackoff(t *testing.T) {
	// Partial failure counts as a failed batch attempt even when other rows publish.
	drainer := &fakeBatchDrainer{
		results: []events.DrainResult{
			{Claimed: 10, Published: 9, Failed: 1},
			{Claimed: 1, Published: 0, Failed: 1},
			{Claimed: 1, Err: errors.New("db error")},
		},
	}
	var sleeps []time.Duration
	runner := NewRunner(
		drainer,
		WithLogger(discardLogger()),
		WithRandFloat64(func() float64 { return 1.0 }),
		WithSleep(func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}),
	)

	summary, err := runner.Run(t.Context(), t.Context())
	if err == nil {
		t.Fatal("Run() error = nil, want retry exhaustion error")
	}
	if summary.StopReason != StopReasonRetryExhaustion {
		t.Errorf("StopReason = %q, want %q", summary.StopReason, StopReasonRetryExhaustion)
	}
	if summary.AttemptedBatches != 3 {
		t.Errorf("AttemptedBatches = %d, want 3", summary.AttemptedBatches)
	}
	// 1st failure -> cap 1s, 2nd failure -> cap 2s, 3rd failure -> stop without sleep.
	if len(sleeps) != 2 || sleeps[0] != time.Second || sleeps[1] != 2*time.Second {
		t.Errorf("sleeps = %v, want [1s 2s]", sleeps)
	}
}

func TestRunnerSuccessfulBatchResetsConsecutiveFailuresOnly(t *testing.T) {
	drainer := &fakeBatchDrainer{
		results: []events.DrainResult{
			{Claimed: 5, Published: 4, Failed: 1}, // fail #1 (cap 1s)
			{Claimed: 5, Published: 4, Failed: 1}, // fail #2 (cap 2s)
			{Claimed: 5, Published: 5, Failed: 0}, // success -> resets consecutive failures to 0
			{Claimed: 5, Published: 4, Failed: 1}, // fail #1 again (cap 1s)
			{Claimed: 5, Published: 4, Failed: 1}, // fail #2 again (cap 2s)
			{Claimed: 5, Published: 4, Failed: 1}, // fail #3 -> exhaustion
		},
	}
	var sleeps []time.Duration
	runner := NewRunner(
		drainer,
		WithLogger(discardLogger()),
		WithRandFloat64(func() float64 { return 0.5 }),
		WithSleep(func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}),
	)

	summary, err := runner.Run(t.Context(), t.Context())
	if err == nil {
		t.Fatal("Run() error = nil, want retry exhaustion")
	}
	if summary.StopReason != StopReasonRetryExhaustion {
		t.Errorf("StopReason = %q, want %q", summary.StopReason, StopReasonRetryExhaustion)
	}
	if summary.AttemptedBatches != 6 {
		t.Errorf("AttemptedBatches = %d, want 6", summary.AttemptedBatches)
	}
	wantSleeps := []time.Duration{
		500 * time.Millisecond,
		1000 * time.Millisecond,
		500 * time.Millisecond,
		1000 * time.Millisecond,
	}
	if len(sleeps) != len(wantSleeps) {
		t.Fatalf("sleeps = %v, want %v", sleeps, wantSleeps)
	}
	for i := range wantSleeps {
		if sleeps[i] != wantSleeps[i] {
			t.Errorf("sleeps[%d] = %v, want %v", i, sleeps[i], wantSleeps[i])
		}
	}
}

func TestRunnerDeadlineExpiryProducesError(t *testing.T) {
	budgetCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()

	drainer := &fakeBatchDrainer{
		results: []events.DrainResult{{Claimed: 10, Published: 10}},
	}
	runner := NewRunner(drainer, WithLogger(discardLogger()))

	summary, err := runner.Run(budgetCtx, budgetCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run() error = %v, want context.DeadlineExceeded", err)
	}
	if summary.StopReason != StopReasonDeadline {
		t.Errorf("StopReason = %q, want %q", summary.StopReason, StopReasonDeadline)
	}
	if drainer.calls != 0 {
		t.Errorf("drainer.calls = %d, want 0 when deadline already expired", drainer.calls)
	}
}

func TestRunnerSIGTERMAllowsInFlightBatchThenStopsClaiming(t *testing.T) {
	budgetCtx, budgetCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer budgetCancel()
	loopCtx, loopCancel := context.WithCancel(budgetCtx)

	drainer := &fakeBatchDrainer{
		results: []events.DrainResult{
			{Claimed: 50, Published: 50},
			{Claimed: 50, Published: 50},
		},
		onCall: func(call int, ctx context.Context) {
			if call == 1 {
				// Simulate SIGTERM arriving while batch 1 is in flight.
				// batchCtx must remain active so batch 1 can finish.
				loopCancel()
				if ctx.Err() != nil {
					t.Errorf("in-flight batchCtx was canceled on SIGTERM: %v", ctx.Err())
				}
			}
		},
	}
	runner := NewRunner(drainer, WithLogger(discardLogger()))

	summary, err := runner.Run(loopCtx, budgetCtx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	if summary.StopReason != StopReasonCanceled {
		t.Errorf("StopReason = %q, want %q", summary.StopReason, StopReasonCanceled)
	}
	if summary.AttemptedBatches != 1 || summary.PublishedEvents != 50 {
		t.Errorf("summary = %+v, want 1 in-flight batch completed and no second batch claimed", summary)
	}
}

func TestRunnerSleepAbortsOnCancellation(t *testing.T) {
	loopCtx, loopCancel := context.WithCancel(t.Context())
	drainer := &fakeBatchDrainer{
		results: []events.DrainResult{
			{Claimed: 1, Failed: 1},
			{Claimed: 1, Published: 1},
		},
	}
	runner := NewRunner(
		drainer,
		WithLogger(discardLogger()),
		WithSleep(func(ctx context.Context, _ time.Duration) error {
			loopCancel()
			return ctx.Err()
		}),
	)

	summary, err := runner.Run(loopCtx, t.Context())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	if summary.StopReason != StopReasonCanceled {
		t.Errorf("StopReason = %q, want %q", summary.StopReason, StopReasonCanceled)
	}
	if drainer.calls != 1 {
		t.Errorf("drainer.calls = %d, want 1", drainer.calls)
	}
}

func TestRunnerBatchCapEndingOnFailureReturnsError(t *testing.T) {
	drainer := &fakeBatchDrainer{
		results: []events.DrainResult{
			{Claimed: 10, Published: 10},
			{Claimed: 10, Published: 9, Failed: 1},
		},
	}
	cfg := DefaultConfig()
	cfg.MaxBatches = 2
	runner := NewRunner(
		drainer,
		WithConfig(cfg),
		WithLogger(discardLogger()),
		WithSleep(func(context.Context, time.Duration) error { return nil }),
	)

	summary, err := runner.Run(t.Context(), t.Context())
	if err == nil {
		t.Fatal("Run() error = nil, want error when batch cap ends with unresolved failure")
	}
	if summary.CapacityLimited {
		t.Error("CapacityLimited = true, want false when ending on failure")
	}
}
