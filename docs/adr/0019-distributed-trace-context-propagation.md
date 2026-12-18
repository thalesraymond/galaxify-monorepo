# ADR-0019: Distributed Trace Context Propagation across HTTP, Outbox, and RabbitMQ

- **Status:** Accepted
- **Date:** 2026-12-17
- **Issue:** [#326](https://github.com/thalesraymond/galaxify-monorepo/issues/326)
- **Extends:** [ADR-0004](0004-transactional-outbox-http-triggered-drain.md), [ADR-0005](0005-galaxify-event-bus-topology.md), [ADR-0006](0006-shared-http-error-envelope-and-request-id.md)

## Context

Galaxify services and workers previously propagated only `X-Request-Id` (`request_id`) across HTTP middleware, transactional `outbox` rows, and RabbitMQ headers (`x-request-id`). When an outbox row is drained asynchronously after the originating HTTP request completes—or when a downstream consumer stages a follow-on event—`X-Request-Id` alone does not provide parent-child span causality, timing, or distributed trace correlation.

Additionally, `OutboxDrainer.DrainAfterRequest` passes `context.WithoutCancel(r.Context())` into `Drain`. Iterating over pending outbox rows without stripping the triggering HTTP request's span would falsely parent unrelated Players' queued events under whichever HTTP request happened to trigger the drain.

## Decision

1. **Shared OpenTelemetry bootstrap (`pkg/telemetry`):**
   - Configure W3C `propagation.TraceContext`, `ParentBased(TraceIDRatioBased(ratio))` sampling via `OTEL_TRACES_SAMPLER` / `OTEL_TRACES_SAMPLER_ARG` (defaulting to `1.0`), `service.name` resource attribute, and OTLP/HTTP (`otlptracehttp`) export when `OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`) is configured and `OTEL_SDK_DISABLED != "true"`.
   - **Zero-collector safe default:** When `OTEL_EXPORTER_OTLP_ENDPOINT` is unset or `OTEL_SDK_DISABLED=true`, install a live non-exporting `TracerProvider` so valid `traceparent`/`tracestate` IDs are still generated, persisted in `outbox`, propagated across RabbitMQ, and correlated in `slog` logs with zero network I/O.
   - Collector/exporter errors are handled via `otel.SetErrorHandler` and bounded `Shutdown(ctx)` on `SIGTERM`; export failures never fail HTTP requests, outbox drains, or event consumers.
   - Local development includes `jaegertracing/all-in-one` in `docker-compose.yml` (OTLP/HTTP `:4318`, UI `:16686`).

2. **HTTP ingress & log correlation (`pkg/sharedhttp`):**
   - `TracingMiddleware` extracts W3C `traceparent`/`tracestate` (capping `tracestate` at `<= 512` ASCII bytes and dropping invalid/oversized entries) and opens a `SpanKindServer` span named with low-cardinality `<METHOD> <route_pattern>` (from Go `http.ServeMux` `r.Pattern`), attaching `request_id`, `http.request.method`, `http.route`, `http.response.status_code`, and Galaxify `error.code`.
   - Absent, malformed, or all-zero `traceparent` headers never return `4xx`; they safely start a fresh root trace. `X-Request-Id` remains the HTTP response header contract (ADR-0006).
   - `sharedhttp.NewSlogHandler` (wrapping `telemetry.NewSlogHandler`) enriches context-aware `slog` records with `trace_id`, `span_id`, and `request_id` whenever present in `ctx`.

3. **Transactional outbox persistence & ambient-span isolation (`pkg/events`, services, workers):**
   - Every service `outbox` table (`user-service`, `daily-service`, `ship-service`, `expedition-service`) and mirrored worker schema (`daily-cron`, `expedition-worker`) adds nullable `traceparent TEXT` and `tracestate TEXT` columns.
   - Outbox writers capture `traceparent` and bounded `tracestate` from the active `ctx` (HTTP handler span, consumer span, or per-item worker domain span).
   - `OutboxDrainer.Drain` strips any ambient span and `request_id` inherited from `DrainAfterRequest`'s triggering context, opens an internal `outbox.drain` batch span, and for each `OutboxRecord` extracts only that row's `traceparent`/`tracestate` onto a clean context as the parent of a `SpanKindProducer` span (`<event_type> publish`) linked via Span Link to `outbox.drain`.

4. **RabbitMQ publish, consume, & retry semantics (`pkg/events`):**
   - `Publisher.Publish` injects W3C `traceparent` and `tracestate` into AMQP `Publishing.Headers` alongside `x-request-id`; the `Envelope` JSON body remains unchanged (ADR-0005).
   - `Subscriber` extracts `traceparent` and `tracestate` from `Delivery.Headers` (falling back safely to a fresh span if absent/malformed) and wraps handler execution in a `SpanKindConsumer` span (`<event_type> process`).
   - On outbox republish or delayed consumer retry, the upstream Producer `traceparent`/`tracestate` is preserved so each retry creates a new **sibling** span under the same `trace_id`, recording `retry_count` from `x-retry-count` and linking to any prior failed attempt carried in `x-prior-span-context`.

5. **Strict PII & credential exclusion:**
   - Never record `Authorization` headers, Bearer/JWT tokens, refresh tokens, passwords/hashes, emails, usernames, Player-authored Daily `title`/`description`, raw HTTP/event JSON bodies, SQL parameters, or credential-bearing URLs in spans, span links, `tracestate`, or logs.

## Consequences

- Causal traces flow end-to-end across HTTP ingress, asynchronous transactional outbox drains, and RabbitMQ consumers with one `trace_id` per originating flow.
- Batch sweeps and retries remain isolated via Span Links and sibling spans without falsely parenting unrelated Players' events.
- Unit tests and CI run with zero network calls by default while production and local Jaeger export are enabled via standard `OTEL_*` environment variables.
