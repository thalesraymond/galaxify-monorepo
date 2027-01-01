package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/joho/godotenv"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/rabbitmq"
)

type auditFormat string

const (
	formatJSON  auditFormat = "json"
	formatTable auditFormat = "table"
)

type amqpSession struct {
	dlqCh events.DLQChannel
	pub   events.RetryPublisher
	close func() error
}

type sessionOpener func(amqpURL string, needPublisher bool, logger *slog.Logger) (*amqpSession, error)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr, defaultSessionOpener, logger); err != nil {
		logger.Error("dlq-replay failed", "error", err)
		os.Exit(1)
	}
}

func defaultSessionOpener(amqpURL string, needPublisher bool, logger *slog.Logger) (*amqpSession, error) {
	conn, err := rabbitmq.Connect(amqpURL)
	if err != nil {
		return nil, errors.New("connect to rabbitmq failed")
	}

	dlqCh, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("open rabbitmq DLQ channel: %w", err)
	}

	var pub events.RetryPublisher
	if needPublisher {
		confirmed, err := events.NewConfirmedRetryPublisher(func() (events.PublisherChannel, error) {
			return conn.Channel()
		}, events.WithLogger(logger))
		if err != nil {
			_ = dlqCh.Close()
			_ = conn.Close()
			return nil, fmt.Errorf("open confirmed replay publisher: %w", err)
		}
		pub = confirmed
	}

	return &amqpSession{
		dlqCh: dlqCh,
		pub:   pub,
		close: func() error {
			var errs []error
			if pub != nil {
				errs = append(errs, pub.Close())
			}
			errs = append(errs, conn.Close())
			return errors.Join(errs...)
		},
	}, nil
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, opener sessionOpener, logger *slog.Logger) error {
	_ = godotenv.Load()

	subcommand := "inspect"
	subArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		subcommand = args[0]
		subArgs = args[1:]
	}

	switch subcommand {
	case "inspect":
		return runInspect(ctx, subArgs, stdout, stderr, opener, logger)
	case "replay":
		return runReplay(ctx, subArgs, stdout, stderr, opener, logger)
	default:
		return fmt.Errorf("unknown subcommand %q (want inspect or replay)", subcommand)
	}
}

func runInspect(ctx context.Context, args []string, stdout, stderr io.Writer, opener sessionOpener, logger *slog.Logger) error {
	fs := flag.NewFlagSet("dlq-replay inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		queue       string
		limit       int
		formatStr   string
		rabbitmqURL string
	)
	fs.StringVar(&queue, "queue", events.DefaultDLQQueue, "source queue: galaxify.dead_letters or galaxify.unroutable")
	fs.IntVar(&limit, "limit", events.DefaultInspectLimit, "maximum number of messages to inspect")
	fs.StringVar(&formatStr, "audit-format", string(formatJSON), "output format: json or table")
	fs.StringVar(&rabbitmqURL, "rabbitmq-url", envOr("RABBITMQ_URL", "amqp://guest:guest@localhost:5672/"), "RabbitMQ AMQP URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	if err := validateQueue(queue); err != nil {
		return err
	}
	if limit <= 0 {
		return fmt.Errorf("--limit must be positive (got %d)", limit)
	}
	format, err := validateAuditFormat(formatStr)
	if err != nil {
		return err
	}

	sess, err := opener(rabbitmqURL, false, logger)
	if err != nil {
		return err
	}
	defer func() {
		_ = sess.close()
	}()

	res, err := events.InspectDLQ(ctx, sess.dlqCh, events.InspectOptions{
		Queue: queue,
		Limit: limit,
	})
	if err != nil {
		return err
	}

	return writeInspectResult(stdout, format, res)
}

func runReplay(ctx context.Context, args []string, stdout, stderr io.Writer, opener sessionOpener, logger *slog.Logger) error {
	fs := flag.NewFlagSet("dlq-replay replay", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		queue          string
		targetStr      string
		dryRun         bool
		execute        bool
		eventID        string
		eventType      string
		originQueue    string
		sinceStr       string
		untilStr       string
		all            bool
		confirm        int
		scanLimit      int
		maxAge         time.Duration
		allowStale     bool
		purgeMalformed bool
		formatStr      string
		rabbitmqURL    string
	)
	fs.StringVar(&queue, "queue", events.DefaultDLQQueue, "source queue: galaxify.dead_letters or galaxify.unroutable")
	fs.StringVar(&targetStr, "target", string(events.TargetOrigin), "replay target exchange: origin or events")
	fs.BoolVar(&dryRun, "dry-run", true, "preview matching messages without publishing or acknowledging")
	fs.BoolVar(&execute, "execute", false, "execute confirmed replay (required to publish or purge)")
	fs.StringVar(&eventID, "event-id", "", "select a single event by UUID")
	fs.StringVar(&eventType, "event-type", "", "select events matching event_type / routing key")
	fs.StringVar(&originQueue, "origin-queue", "", "select events matching x-origin-queue (or x-death[0].queue)")
	fs.StringVar(&sinceStr, "since", "", "select events at or after RFC3339/RFC3339Nano timestamp")
	fs.StringVar(&untilStr, "until", "", "select events at or before RFC3339/RFC3339Nano timestamp")
	fs.BoolVar(&all, "all", false, "select all eligible messages (requires --confirm <N> with --execute)")
	fs.IntVar(&confirm, "confirm", 0, "expected eligible message count when using --all --execute")
	fs.IntVar(&scanLimit, "scan-limit", events.DefaultReplayScanLimit, "maximum number of queue messages to scan")
	fs.DurationVar(&maxAge, "max-age", events.DefaultMaxReplayAge, "skip messages older than this duration (aligned with 30d processed_events retention)")
	fs.BoolVar(&allowStale, "allow-stale", false, "explicitly allow replaying messages older than --max-age")
	fs.BoolVar(&purgeMalformed, "purge-malformed", false, "acknowledge and discard malformed messages matching non-body selectors (requires --execute)")
	fs.StringVar(&formatStr, "audit-format", string(formatJSON), "output format: json or table")
	fs.StringVar(&rabbitmqURL, "rabbitmq-url", envOr("RABBITMQ_URL", "amqp://guest:guest@localhost:5672/"), "RabbitMQ AMQP URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	dryRunExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "dry-run" {
			dryRunExplicit = true
		}
	})
	if execute && dryRunExplicit && dryRun {
		return errors.New("cannot specify both --execute and --dry-run=true")
	}
	if !execute && dryRunExplicit && !dryRun {
		return errors.New("--execute is required to replay or purge messages")
	}

	if err := validateQueue(queue); err != nil {
		return err
	}
	targetMode := events.TargetMode(targetStr)
	if targetMode != events.TargetOrigin && targetMode != events.TargetEvents {
		return fmt.Errorf("invalid --target %q (want origin or events)", targetStr)
	}
	if scanLimit <= 0 {
		return fmt.Errorf("--scan-limit must be positive (got %d)", scanLimit)
	}
	if maxAge <= 0 {
		return fmt.Errorf("--max-age must be positive (got %s); use --allow-stale to override", maxAge)
	}
	format, err := validateAuditFormat(formatStr)
	if err != nil {
		return err
	}

	since, err := parseOptionalTime("since", sinceStr)
	if err != nil {
		return err
	}
	until, err := parseOptionalTime("until", untilStr)
	if err != nil {
		return err
	}
	if !since.IsZero() && !until.IsZero() && since.After(until) {
		return errors.New("--since must not be after --until")
	}

	filter := events.ReplayFilter{
		EventID:     strings.TrimSpace(eventID),
		EventType:   strings.TrimSpace(eventType),
		OriginQueue: strings.TrimSpace(originQueue),
		Since:       since,
		Until:       until,
		All:         all,
	}
	if !filter.HasSelector() {
		return errors.New("explicit replay selector required (--event-id, --event-type, --origin-queue, --since/--until, or --all --confirm <N>)")
	}
	if execute && filter.All && confirm <= 0 {
		return errors.New("--all with --execute requires --confirm <expected-count>")
	}

	sess, err := opener(rabbitmqURL, execute, logger)
	if err != nil {
		return err
	}
	defer func() {
		_ = sess.close()
	}()

	res, replayErr := events.ReplayDLQ(ctx, sess.dlqCh, sess.pub, events.ReplayOptions{
		Queue:          queue,
		TargetMode:     targetMode,
		Filter:         filter,
		Execute:        execute,
		ConfirmCount:   confirm,
		ScanLimit:      scanLimit,
		MaxAge:         maxAge,
		AllowStale:     allowStale,
		PurgeMalformed: purgeMalformed,
	})
	if writeErr := writeReplayResult(stdout, format, res); writeErr != nil {
		if replayErr != nil {
			return errors.Join(replayErr, writeErr)
		}
		return writeErr
	}
	return replayErr
}

func validateQueue(queue string) error {
	switch queue {
	case events.DefaultDLQQueue, events.DefaultUnroutableQueue:
		return nil
	default:
		return fmt.Errorf("invalid --queue %q (want %s or %s)", queue, events.DefaultDLQQueue, events.DefaultUnroutableQueue)
	}
}

func validateAuditFormat(s string) (auditFormat, error) {
	switch auditFormat(s) {
	case formatJSON, formatTable:
		return auditFormat(s), nil
	default:
		return "", fmt.Errorf("invalid --audit-format %q (want json or table)", s)
	}
}

func parseOptionalTime(flagName, raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid --%s timestamp %q (want RFC3339 or RFC3339Nano)", flagName, raw)
}

func writeInspectResult(w io.Writer, format auditFormat, res events.InspectResult) error {
	if format == formatJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "EVENT_ID\tEVENT_TYPE\tORIGIN_QUEUE\tRETRIES\tOCCURRED_AT\tMALFORMED\tPAYLOAD\n")
	for _, m := range res.Messages {
		occ := ""
		if !m.OccurredAt.IsZero() {
			occ = m.OccurredAt.UTC().Format(time.RFC3339)
		}
		et := m.EventType
		if et == "" {
			et = m.RoutingKey
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%t\t%s\n",
			m.EventID, et, m.OriginQueue, m.RetryCount, occ, m.Malformed, summarizePayload(m.Payload))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(w, "queue=%s inspected=%d truncated=%t\n", res.Queue, res.Inspected, res.Truncated)
	return nil
}

func writeReplayResult(w io.Writer, format auditFormat, res events.ReplayResult) error {
	if format == formatJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "OUTCOME\tEVENT_ID\tEVENT_TYPE\tTARGET\tRETRIES\tERROR\n")
	for _, e := range res.Entries {
		target := ""
		if e.TargetExchange != "" {
			target = e.TargetExchange + ":" + e.TargetKey
		}
		et := e.EventType
		if et == "" {
			et = e.RoutingKey
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n",
			e.Outcome, e.EventID, et, target, e.RetryCount, e.Error)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(w, "queue=%s execute=%t target=%s scanned=%d truncated=%t would_replay=%d replayed=%d skipped_filter=%d skipped_stale=%d skipped_malformed=%d purged_malformed=%d failed_publish=%d\n",
		res.Queue, res.Execute, res.TargetMode, res.Scanned, res.Truncated,
		res.WouldReplay, res.Replayed, res.SkippedFilter, res.SkippedStale,
		res.SkippedMalformed, res.PurgedMalformed, res.FailedPublish)
	return nil
}

func summarizePayload(p events.RedactedPayload) string {
	if p.Malformed {
		return fmt.Sprintf("malformed(bytes=%d,sha256=%s,preview=%q)", p.ByteLength, p.SHA256Prefix, p.Preview)
	}
	raw, err := json.Marshal(p.Fields)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
