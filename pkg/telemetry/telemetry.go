package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"
)

// Option configures telemetry Setup.
type Option func(*setupConfig)

type setupConfig struct {
	exporter      sdktrace.SpanExporter
	spanProcessor sdktrace.SpanProcessor
	metricReader  sdkmetric.Reader
	logger        *slog.Logger
}

// WithSpanExporter installs a custom SpanExporter (for example, an in-memory
// exporter in tests). When set, it overrides OTLP/HTTP endpoint discovery.
func WithSpanExporter(exp sdktrace.SpanExporter) Option {
	return func(c *setupConfig) {
		c.exporter = exp
	}
}

// WithSpanProcessor installs a custom SpanProcessor (for example,
// tracetest.NewSpanRecorder in tests).
func WithSpanProcessor(sp sdktrace.SpanProcessor) Option {
	return func(c *setupConfig) {
		c.spanProcessor = sp
	}
}

// WithLogger sets the logger used for internal OpenTelemetry error reporting.
func WithLogger(logger *slog.Logger) Option {
	return func(c *setupConfig) {
		c.logger = logger
	}
}

// Setup configures the global OpenTelemetry TracerProvider, MeterProvider, and
// W3C TraceContext propagator for the given serviceName.
//
// When OTEL_EXPORTER_OTLP_ENDPOINT is unset or OTEL_SDK_DISABLED=true (and no
// test exporter/processor option is supplied), Setup installs a live
// non-exporting TracerProvider so valid traceparent/tracestate IDs are still
// generated, persisted, propagated, and logged with zero network I/O.
//
// For metrics, Setup always wires an in-memory Prometheus reader served via
// PrometheusHandler() (zero network I/O), and enables OTLP/HTTP metric export
// strictly when OTEL_EXPORTER_OTLP_METRICS_ENDPOINT is set and
// OTEL_SDK_DISABLED != "true".
func Setup(ctx context.Context, serviceName string, opts ...Option) (func(context.Context) error, error) {
	cfg := setupConfig{logger: slog.Default()}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.logger == nil {
		cfg.logger = slog.Default()
	}

	// Ensure exporter/collector errors never panic or fail application requests.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		cfg.logger.Warn("opentelemetry error", "error", err)
	}))

	otel.SetTextMapPropagator(propagation.TraceContext{})

	res, err := resource.New(
		ctx,
		resource.WithAttributes(semconv.ServiceName(serviceName)),
	)
	if err != nil {
		return nil, err
	}

	tpOpts := []sdktrace.TracerProviderOption{
		sdktrace.WithSampler(samplerFromEnv()),
		sdktrace.WithResource(res),
	}

	if cfg.spanProcessor != nil {
		tpOpts = append(tpOpts, sdktrace.WithSpanProcessor(cfg.spanProcessor))
	} else if cfg.exporter != nil {
		tpOpts = append(tpOpts, sdktrace.WithBatcher(cfg.exporter))
	} else if shouldEnableOTLPExporter() {
		exp, err := otlptracehttp.New(ctx)
		if err != nil {
			// Collector setup failure must not prevent service startup.
			cfg.logger.WarnContext(ctx, "failed to initialize OTLP/HTTP trace exporter; continuing without export", "error", err)
		} else {
			tpOpts = append(tpOpts, sdktrace.WithBatcher(exp))
		}
	}

	tp := sdktrace.NewTracerProvider(tpOpts...)
	otel.SetTracerProvider(tp)

	mp, err := setupMeterProvider(ctx, res, cfg)
	if err != nil {
		_ = tp.Shutdown(ctx)
		return nil, err
	}
	otel.SetMeterProvider(mp)

	return func(shutdownCtx context.Context) error {
		return errors.Join(tp.Shutdown(shutdownCtx), mp.Shutdown(shutdownCtx))
	}, nil
}

func shouldEnableOTLPExporter() bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") {
		return false
	}
	endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	tracesEndpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	return endpoint != "" || tracesEndpoint != ""
}

func samplerFromEnv() sdktrace.Sampler {
	ratio := 1.0
	if raw := strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER_ARG")); raw != "" {
		if parsed, err := strconv.ParseFloat(raw, 64); err == nil && parsed >= 0 && parsed <= 1 {
			ratio = parsed
		}
	}

	samplerName := strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER")))
	switch samplerName {
	case "always_on":
		return sdktrace.AlwaysSample()
	case "always_off":
		return sdktrace.NeverSample()
	case "traceidratio":
		return sdktrace.TraceIDRatioBased(ratio)
	case "parentbased_always_on":
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	case "parentbased_always_off":
		return sdktrace.ParentBased(sdktrace.NeverSample())
	case "parentbased_traceidratio", "":
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
	default:
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
	}
}
