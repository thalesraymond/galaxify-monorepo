package events

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rabbitmq/amqp091-go"
)

const (
	// DefaultDLQQueue is the global dead-letter queue declared per ADR-0009.
	DefaultDLQQueue = "galaxify.dead_letters"
	// DefaultUnroutableQueue is the global alternate-exchange queue declared per ADR-0009.
	DefaultUnroutableQueue = "galaxify.unroutable"
	// DefaultEventsExchange is the primary Galaxify topic exchange (ADR-0005).
	DefaultEventsExchange = "galaxify.events"

	// DefaultInspectLimit bounds read-only inspection calls.
	DefaultInspectLimit = 50
	// DefaultReplayScanLimit bounds how many queue deliveries ReplayDLQ examines.
	DefaultReplayScanLimit = 1000
	// DefaultMaxReplayAge matches the 30-day processed_events deduplication retention.
	DefaultMaxReplayAge = 30 * 24 * time.Hour

	// RedactedValue replaces non-allowlisted payload fields in redacted output.
	RedactedValue = "[REDACTED]"

	headerDeath      = "x-death"
	headerReplayedAt = "x-replayed-at"
	headerReplayID   = "x-replay-id"

	maxMalformedPreviewLen = 128
)

// safePayloadFields is an explicit allowlist of non-PII payload field names
// permitted to appear unredacted in operator inspection and audit output.
// All other fields (including email, username, tokens, and future PII fields)
// are redacted by default.
var safePayloadFields = map[string]struct{}{
	"version":            {},
	"user_id":            {},
	"daily_id":           {},
	"expedition_id":      {},
	"difficulty":         {},
	"outcome":            {},
	"resolve_at":         {},
	"reward_materials":   {},
	"damage_amount":      {},
	"hull_health":        {},
	"materials_balance":  {},
	"revision":           {},
	"materials_invested": {},
	"success_chance":     {},
	"materials_reward":   {},
}

// TargetMode controls where replayed messages are published.
type TargetMode string

const (
	// TargetOrigin routes replayed messages to <service>.retry when the origin
	// service can be resolved from x-origin-queue or x-death[0].queue, falling
	// back to galaxify.events when origin is absent.
	TargetOrigin TargetMode = "origin"
	// TargetEvents forces replayed messages back to galaxify.events.
	TargetEvents TargetMode = "events"
)

// ReplayOutcome describes the per-message result recorded in ReplayAuditEntry.
type ReplayOutcome string

const (
	ReplayOutcomeWouldReplay         ReplayOutcome = "WOULD_REPLAY"
	ReplayOutcomeReplayed            ReplayOutcome = "REPLAYED"
	ReplayOutcomeSkippedStale        ReplayOutcome = "SKIPPED_STALE"
	ReplayOutcomeSkippedMalformed    ReplayOutcome = "SKIPPED_MALFORMED"
	ReplayOutcomeWouldPurgeMalformed ReplayOutcome = "WOULD_PURGE_MALFORMED"
	ReplayOutcomePurgedMalformed     ReplayOutcome = "PURGED_MALFORMED"
	ReplayOutcomeFailedPublish       ReplayOutcome = "FAILED_PUBLISH"
)

// DLQChannel is the subset of amqp091.Channel required for bounded manual-ack
// inspection and replay. *amqp091.Channel satisfies it directly.
type DLQChannel interface {
	Get(queue string, autoAck bool) (msg amqp091.Delivery, ok bool, err error)
	Close() error
}

// Compile-time assertion that *amqp091.Channel satisfies DLQChannel.
var _ DLQChannel = (*amqp091.Channel)(nil)

// RedactedPayload holds either allowlist-redacted JSON payload fields or safe
// forensic metadata for malformed/non-object payloads.
type RedactedPayload struct {
	Malformed    bool           `json:"malformed"`
	Fields       map[string]any `json:"fields,omitempty"`
	RedactedKeys []string       `json:"redacted_keys,omitempty"`
	ByteLength   int            `json:"byte_length,omitempty"`
	SHA256Prefix string         `json:"sha256_prefix,omitempty"`
	Preview      string         `json:"preview,omitempty"`
}

// DeathSummary captures operator-relevant metadata from RabbitMQ's x-death header.
type DeathSummary struct {
	Queue       string    `json:"queue,omitempty"`
	Exchange    string    `json:"exchange,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	Count       int64     `json:"count,omitempty"`
	Time        time.Time `json:"time,omitzero"`
	RoutingKeys []string  `json:"routing_keys,omitempty"`
}

// DLQMessage is the redacted operator view of a dead-lettered or unroutable delivery.
type DLQMessage struct {
	EventID        string          `json:"event_id,omitempty"`
	EventType      string          `json:"event_type,omitempty"`
	RoutingKey     string          `json:"routing_key,omitempty"`
	OccurredAt     time.Time       `json:"occurred_at,omitzero"`
	Version        int             `json:"version,omitempty"`
	OriginQueue    string          `json:"origin_queue,omitempty"`
	OriginService  string          `json:"origin_service,omitempty"`
	RetryCount     int             `json:"retry_count"`
	FirstFailureAt string          `json:"first_failure_at,omitempty"`
	LastError      string          `json:"last_error,omitempty"`
	RequestID      string          `json:"request_id,omitempty"`
	Death          []DeathSummary  `json:"death,omitempty"`
	Malformed      bool            `json:"malformed"`
	Payload        RedactedPayload `json:"payload"`
}

// InspectOptions configures InspectDLQ.
type InspectOptions struct {
	Queue string
	Limit int
}

// InspectResult summarizes a read-only DLQ inspection pass.
type InspectResult struct {
	Queue     string       `json:"queue"`
	Inspected int          `json:"inspected"`
	Truncated bool         `json:"truncated"`
	Messages  []DLQMessage `json:"messages"`
}

// ReplayFilter selects which messages are eligible for replay.
type ReplayFilter struct {
	EventID     string
	EventType   string
	OriginQueue string
	Since       time.Time
	Until       time.Time
	All         bool
}

// HasSelector reports whether at least one explicit replay selector is configured.
func (f ReplayFilter) HasSelector() bool {
	return f.EventID != "" ||
		f.EventType != "" ||
		f.OriginQueue != "" ||
		!f.Since.IsZero() ||
		!f.Until.IsZero() ||
		f.All
}

// ReplayOptions configures ReplayDLQ. Execute defaults to false (dry-run).
type ReplayOptions struct {
	Queue          string
	TargetMode     TargetMode
	Filter         ReplayFilter
	Execute        bool
	ConfirmCount   int
	ScanLimit      int
	MaxAge         time.Duration
	AllowStale     bool
	PurgeMalformed bool
	Now            time.Time
}

// ReplayAuditEntry records the decision and redacted metadata for one DLQ message.
type ReplayAuditEntry struct {
	Outcome        ReplayOutcome   `json:"outcome"`
	EventID        string          `json:"event_id,omitempty"`
	EventType      string          `json:"event_type,omitempty"`
	RoutingKey     string          `json:"routing_key,omitempty"`
	OriginQueue    string          `json:"origin_queue,omitempty"`
	TargetExchange string          `json:"target_exchange,omitempty"`
	TargetKey      string          `json:"target_routing_key,omitempty"`
	OccurredAt     time.Time       `json:"occurred_at,omitzero"`
	RetryCount     int             `json:"retry_count"`
	ReplayID       string          `json:"replay_id,omitempty"`
	ReplayedAt     string          `json:"replayed_at,omitempty"`
	Error          string          `json:"error,omitempty"`
	Payload        RedactedPayload `json:"payload"`
}

// ReplayResult summarizes a dry-run or executed DLQ replay pass.
type ReplayResult struct {
	Queue            string             `json:"queue"`
	Execute          bool               `json:"execute"`
	TargetMode       TargetMode         `json:"target_mode"`
	Scanned          int                `json:"scanned"`
	Truncated        bool               `json:"truncated"`
	WouldReplay      int                `json:"would_replay"`
	Replayed         int                `json:"replayed"`
	SkippedFilter    int                `json:"skipped_filter"`
	SkippedStale     int                `json:"skipped_stale"`
	SkippedMalformed int                `json:"skipped_malformed"`
	PurgedMalformed  int                `json:"purged_malformed"`
	FailedPublish    int                `json:"failed_publish"`
	Entries          []ReplayAuditEntry `json:"entries"`
}

// RedactPayload applies allowlist-based redaction to a JSON object payload.
// Malformed, empty, or non-object bodies return byte length, a SHA-256 prefix,
// and a sanitized, truncated ASCII preview.
func RedactPayload(_ string, body []byte) RedactedPayload {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return malformedPayloadMetadata(body)
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return malformedPayloadMetadata(body)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return malformedPayloadMetadata(body)
	}

	fields := make(map[string]any, len(obj))
	var redactedKeys []string
	for k, v := range obj {
		if _, allowed := safePayloadFields[k]; allowed && isSafePrimitive(v) {
			fields[k] = v
			continue
		}
		fields[k] = RedactedValue
		redactedKeys = append(redactedKeys, k)
	}
	slices.Sort(redactedKeys)

	return RedactedPayload{
		Malformed:    false,
		Fields:       fields,
		RedactedKeys: redactedKeys,
	}
}

func isSafePrimitive(v any) bool {
	switch v.(type) {
	case nil, bool, string, json.Number:
		return true
	default:
		return false
	}
}

func malformedPayloadMetadata(body []byte) RedactedPayload {
	sum := sha256.Sum256(body)
	preview := sanitizeASCIIPreview(body, maxMalformedPreviewLen)
	return RedactedPayload{
		Malformed:    true,
		ByteLength:   len(body),
		SHA256Prefix: fmt.Sprintf("%x", sum[:8]),
		Preview:      preview,
	}
}

func sanitizeASCIIPreview(body []byte, maxLen int) string {
	var b strings.Builder
	limit := min(len(body), maxLen)
	b.Grow(limit)
	for i := range limit {
		c := body[i]
		if c >= 0x20 && c <= 0x7e {
			b.WriteByte(c)
		} else {
			b.WriteByte('.')
		}
	}
	return b.String()
}

// ResolveReplayTarget determines the exchange and routing key for replaying msg.
// It resolves origin queue from x-origin-queue first, falling back to
// x-death[0].queue, and parses the service name with dot-safe strings.Cut.
// When origin service is absent or mode is TargetEvents, it routes to galaxify.events.
func ResolveReplayTarget(msg amqp091.Delivery, mode TargetMode) (exchange, routingKey string, err error) {
	if mode == "" {
		mode = TargetOrigin
	}
	if mode != TargetOrigin && mode != TargetEvents {
		return "", "", fmt.Errorf("invalid target mode %q (want %q or %q)", mode, TargetOrigin, TargetEvents)
	}

	routingKey = strings.TrimSpace(msg.RoutingKey)
	if routingKey == "" {
		var env Envelope
		if unmarshalErr := json.Unmarshal(msg.Body, &env); unmarshalErr == nil {
			routingKey = strings.TrimSpace(env.EventType)
		}
	}
	if routingKey == "" {
		return "", "", errors.New("missing routing key and envelope event_type")
	}

	if mode == TargetEvents {
		return DefaultEventsExchange, routingKey, nil
	}

	originQueue := resolveOriginQueue(msg.Headers)
	if service := parseOriginService(originQueue); service != "" {
		return retryExchangeName(service), routingKey, nil
	}
	return DefaultEventsExchange, routingKey, nil
}

// InspectDLQ performs a bounded, read-only inspection using ch.Get(queue, false).
// It never calls Ack or Nack and always closes ch on return so all inspected
// messages remain untouched on the broker.
func InspectDLQ(ctx context.Context, ch DLQChannel, opts InspectOptions) (InspectResult, error) {
	if ch == nil {
		return InspectResult{}, errors.New("DLQ channel is required")
	}
	defer ch.Close()

	queue := opts.Queue
	if queue == "" {
		queue = DefaultDLQQueue
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultInspectLimit
	}

	res := InspectResult{
		Queue:    queue,
		Messages: make([]DLQMessage, 0),
	}

	for len(res.Messages) < limit {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		msg, ok, err := ch.Get(queue, false)
		if err != nil {
			return res, fmt.Errorf("get from %s: %w", queue, err)
		}
		if !ok {
			return res, nil
		}
		parsed := parseDLQDelivery(msg)
		res.Messages = append(res.Messages, parsed.view)
		res.Inspected++
	}

	res.Truncated = true
	return res, nil
}

type scannedDelivery struct {
	raw        amqp091.Delivery
	view       DLQMessage
	refTime    time.Time
	targetEx   string
	targetKey  string
	purgeable  bool
	isEligible bool
}

// ReplayDLQ scans up to opts.ScanLimit messages from opts.Queue using
// ch.Get(queue, false) and either previews (Execute=false, default) or executes
// targeted publisher-confirmed replays. It never calls Nack(false, true)
// mid-loop and always closes ch on return so skipped or failed messages remain
// safely requeued in the source queue.
func ReplayDLQ(ctx context.Context, ch DLQChannel, pub RetryPublisher, opts ReplayOptions) (ReplayResult, error) {
	if ch == nil {
		return ReplayResult{}, errors.New("DLQ channel is required")
	}
	defer ch.Close()

	queue := opts.Queue
	if queue == "" {
		queue = DefaultDLQQueue
	}
	mode := opts.TargetMode
	if mode == "" {
		mode = TargetOrigin
	}
	res := ReplayResult{
		Queue:      queue,
		Execute:    opts.Execute,
		TargetMode: mode,
		Entries:    make([]ReplayAuditEntry, 0),
	}

	if mode != TargetOrigin && mode != TargetEvents {
		return res, fmt.Errorf("invalid target mode %q (want %q or %q)", mode, TargetOrigin, TargetEvents)
	}
	if !opts.Filter.HasSelector() {
		return res, errors.New("explicit replay selector required (--event-id, --event-type, --origin-queue, --since/--until, or --all --confirm <N>)")
	}
	if opts.Execute && opts.Filter.All && opts.ConfirmCount <= 0 {
		return res, errors.New("--all with --execute requires --confirm <expected-count>")
	}
	if opts.Execute && pub == nil {
		return res, errors.New("confirmed publisher is required when execute=true")
	}

	scanLimit := opts.ScanLimit
	if scanLimit <= 0 {
		scanLimit = DefaultReplayScanLimit
	}
	maxAge := opts.MaxAge
	if maxAge <= 0 {
		maxAge = DefaultMaxReplayAge
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var candidates []scannedDelivery
	var toPurge []scannedDelivery

	for res.Scanned < scanLimit {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		msg, ok, err := ch.Get(queue, false)
		if err != nil {
			return res, fmt.Errorf("get from %s: %w", queue, err)
		}
		if !ok {
			break
		}
		res.Scanned++

		parsed := parseDLQDelivery(msg)
		if parsed.view.Malformed {
			if opts.PurgeMalformed && matchesMalformedFilter(parsed.view, opts.Filter) {
				parsed.purgeable = true
				if !opts.Execute {
					res.Entries = append(res.Entries, newAuditEntry(ReplayOutcomeWouldPurgeMalformed, parsed.view, "", "", "", "", ""))
				} else {
					toPurge = append(toPurge, parsed)
				}
				continue
			}
			res.SkippedMalformed++
			res.Entries = append(res.Entries, newAuditEntry(ReplayOutcomeSkippedMalformed, parsed.view, "", "", "", "", ""))
			continue
		}

		if !matchesReplayFilter(parsed, opts.Filter) {
			res.SkippedFilter++
			continue
		}

		if !opts.AllowStale && !parsed.refTime.IsZero() && now.Sub(parsed.refTime) > maxAge {
			res.SkippedStale++
			res.Entries = append(res.Entries, newAuditEntry(ReplayOutcomeSkippedStale, parsed.view, "", "", "", "", ""))
			continue
		}

		targetEx, targetKey, err := ResolveReplayTarget(msg, mode)
		if err != nil {
			res.SkippedMalformed++
			res.Entries = append(res.Entries, newAuditEntry(ReplayOutcomeSkippedMalformed, parsed.view, "", "", "", "", sanitizeHeaderError(err)))
			continue
		}
		parsed.targetEx = targetEx
		parsed.targetKey = targetKey
		parsed.isEligible = true

		if !opts.Execute {
			res.WouldReplay++
			res.Entries = append(res.Entries, newAuditEntry(ReplayOutcomeWouldReplay, parsed.view, targetEx, targetKey, "", "", ""))
			continue
		}
		candidates = append(candidates, parsed)
	}

	if res.Scanned == scanLimit {
		res.Truncated = true
	}

	if !opts.Execute {
		return res, nil
	}

	// Enforce exact count confirmation before mutating any message during --all.
	if opts.Filter.All && len(candidates) != opts.ConfirmCount {
		return res, fmt.Errorf("confirm count mismatch: --confirm=%d, matched eligible messages=%d (no messages replayed)", opts.ConfirmCount, len(candidates))
	}

	for _, item := range toPurge {
		if err := item.raw.Ack(false); err != nil {
			return res, fmt.Errorf("ack malformed message during purge: %w", err)
		}
		res.PurgedMalformed++
		res.Entries = append(res.Entries, newAuditEntry(ReplayOutcomePurgedMalformed, item.view, "", "", "", "", ""))
	}

	for _, item := range candidates {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		replayID := uuid.New().String()
		replayedAt := now.UTC().Format(time.RFC3339Nano)
		publishing := buildReplayPublishing(item.raw, item.view.OriginQueue, replayID, replayedAt)

		if err := pub.PublishRetry(ctx, item.targetEx, item.targetKey, publishing); err != nil {
			sanitized := sanitizeHeaderError(err)
			res.FailedPublish++
			res.Entries = append(res.Entries, newAuditEntry(ReplayOutcomeFailedPublish, item.view, item.targetEx, item.targetKey, replayID, replayedAt, sanitized))
			return res, fmt.Errorf("replay publish failed for event %q: %w", item.view.EventID, err)
		}

		if err := item.raw.Ack(false); err != nil {
			sanitized := sanitizeHeaderError(err)
			res.Entries = append(res.Entries, newAuditEntry(ReplayOutcomeReplayed, item.view, item.targetEx, item.targetKey, replayID, replayedAt, "published but source ack failed: "+sanitized))
			return res, fmt.Errorf("ack source DLQ message for event %q after confirmed replay: %w", item.view.EventID, err)
		}

		res.Replayed++
		res.Entries = append(res.Entries, newAuditEntry(ReplayOutcomeReplayed, item.view, item.targetEx, item.targetKey, replayID, replayedAt, ""))
	}

	return res, nil
}

func buildReplayPublishing(msg amqp091.Delivery, originQueue, replayID, replayedAt string) amqp091.Publishing {
	var headers amqp091.Table
	if msg.Headers != nil {
		headers = maps.Clone(msg.Headers)
	} else {
		headers = make(amqp091.Table)
	}

	headers[headerRetryCount] = int32(0)
	if originQueue != "" {
		if existing := headerStringValue(headers, headerOriginQueue); existing == "" {
			headers[headerOriginQueue] = originQueue
		}
	}
	headers[headerReplayedAt] = replayedAt
	headers[headerReplayID] = replayID

	contentType := msg.ContentType
	if contentType == "" {
		contentType = "application/json"
	}

	return amqp091.Publishing{
		ContentType:  contentType,
		DeliveryMode: amqp091.Persistent,
		Headers:      headers,
		Body:         msg.Body,
	}
}

func parseDLQDelivery(msg amqp091.Delivery) scannedDelivery {
	originQueue := resolveOriginQueue(msg.Headers)
	firstFailureAt := headerStringValue(msg.Headers, headerFirstFailureAt)

	view := DLQMessage{
		RoutingKey:     strings.TrimSpace(msg.RoutingKey),
		OriginQueue:    originQueue,
		OriginService:  parseOriginService(originQueue),
		RetryCount:     retryCountFromHeaders(msg.Headers),
		FirstFailureAt: firstFailureAt,
		LastError:      headerStringValue(msg.Headers, headerLastError),
		RequestID:      headerStringValue(msg.Headers, headerRequestID),
		Death:          extractDeathSummaries(msg.Headers),
	}

	var env Envelope
	if err := json.Unmarshal(msg.Body, &env); err != nil {
		view.Malformed = true
		view.Payload = RedactPayload(view.RoutingKey, msg.Body)
		return scannedDelivery{raw: msg, view: view, refTime: parseReferenceTime(time.Time{}, firstFailureAt)}
	}

	view.EventID = strings.TrimSpace(env.EventId)
	view.EventType = strings.TrimSpace(env.EventType)
	view.OccurredAt = env.OccurredAt
	view.Version = env.Version

	effectiveKey := view.RoutingKey
	if effectiveKey == "" {
		effectiveKey = view.EventType
	}
	if view.EventType == "" || effectiveKey == "" {
		view.Malformed = true
	}

	view.Payload = RedactPayload(view.EventType, env.Payload)
	refTime := parseReferenceTime(env.OccurredAt, firstFailureAt)

	return scannedDelivery{
		raw:     msg,
		view:    view,
		refTime: refTime,
	}
}

func parseReferenceTime(occurredAt time.Time, firstFailureAt string) time.Time {
	if !occurredAt.IsZero() {
		return occurredAt.UTC()
	}
	if firstFailureAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, firstFailureAt); err == nil {
			return t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, firstFailureAt); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func matchesReplayFilter(item scannedDelivery, f ReplayFilter) bool {
	if f.EventID != "" && item.view.EventID != f.EventID {
		return false
	}
	if f.EventType != "" && item.view.EventType != f.EventType && item.view.RoutingKey != f.EventType {
		return false
	}
	if f.OriginQueue != "" && item.view.OriginQueue != f.OriginQueue {
		return false
	}
	if !f.Since.IsZero() {
		if item.refTime.IsZero() || item.refTime.Before(f.Since) {
			return false
		}
	}
	if !f.Until.IsZero() {
		if item.refTime.IsZero() || item.refTime.After(f.Until) {
			return false
		}
	}
	return true
}

func matchesMalformedFilter(view DLQMessage, f ReplayFilter) bool {
	if f.EventID != "" || !f.Since.IsZero() || !f.Until.IsZero() {
		return false
	}
	if f.EventType != "" && view.RoutingKey != f.EventType {
		return false
	}
	if f.OriginQueue != "" && view.OriginQueue != f.OriginQueue {
		return false
	}
	return f.All || f.EventType != "" || f.OriginQueue != ""
}

func newAuditEntry(outcome ReplayOutcome, view DLQMessage, targetEx, targetKey, replayID, replayedAt, errMsg string) ReplayAuditEntry {
	return ReplayAuditEntry{
		Outcome:        outcome,
		EventID:        view.EventID,
		EventType:      view.EventType,
		RoutingKey:     view.RoutingKey,
		OriginQueue:    view.OriginQueue,
		TargetExchange: targetEx,
		TargetKey:      targetKey,
		OccurredAt:     view.OccurredAt,
		RetryCount:     view.RetryCount,
		ReplayID:       replayID,
		ReplayedAt:     replayedAt,
		Error:          errMsg,
		Payload:        view.Payload,
	}
}

func resolveOriginQueue(headers amqp091.Table) string {
	if q := strings.TrimSpace(headerStringValue(headers, headerOriginQueue)); q != "" {
		return q
	}
	for _, d := range extractDeathSummaries(headers) {
		if q := strings.TrimSpace(d.Queue); q != "" {
			return q
		}
	}
	return ""
}

// parseOriginService extracts <service> from <service>.<event_type> or
// <service>.retry.wait.<k> without breaking on dotted event types.
func parseOriginService(originQueue string) string {
	originQueue = strings.TrimSpace(originQueue)
	if originQueue == "" || originQueue == DefaultDLQQueue || originQueue == DefaultUnroutableQueue {
		return ""
	}
	service, rest, ok := strings.Cut(originQueue, ".")
	if !ok || service == "" || rest == "" {
		return ""
	}
	return service
}

func extractDeathSummaries(headers amqp091.Table) []DeathSummary {
	if headers == nil {
		return nil
	}
	rawList, ok := headers[headerDeath].([]any)
	if !ok || len(rawList) == 0 {
		return nil
	}
	out := make([]DeathSummary, 0, len(rawList))
	for _, elem := range rawList {
		tbl, ok := elem.(amqp091.Table)
		if !ok {
			continue
		}
		summary := DeathSummary{
			Queue:    headerStringValue(tbl, "queue"),
			Exchange: headerStringValue(tbl, "exchange"),
			Reason:   headerStringValue(tbl, "reason"),
			Count:    headerInt64Value(tbl, "count"),
		}
		if t, ok := tbl["time"].(time.Time); ok {
			summary.Time = t.UTC()
		}
		if keys, ok := tbl["routing-keys"].([]any); ok {
			for _, k := range keys {
				if ks, ok := k.(string); ok {
					summary.RoutingKeys = append(summary.RoutingKeys, ks)
				}
			}
		}
		out = append(out, summary)
	}
	return out
}

func headerStringValue(headers amqp091.Table, key string) string {
	if headers == nil {
		return ""
	}
	raw, ok := headers[key]
	if !ok || raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	default:
		return ""
	}
}

func headerInt64Value(headers amqp091.Table, key string) int64 {
	if headers == nil {
		return 0
	}
	raw, ok := headers[key]
	if !ok || raw == nil {
		return 0
	}
	switch v := raw.(type) {
	case int:
		return int64(v)
	case int8:
		return int64(v)
	case int16:
		return int64(v)
	case int32:
		return int64(v)
	case int64:
		return v
	case uint:
		return int64(v)
	case uint8:
		return int64(v)
	case uint16:
		return int64(v)
	case uint32:
		return int64(v)
	case uint64:
		return int64(v)
	default:
		return 0
	}
}
