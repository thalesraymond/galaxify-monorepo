package telemetry

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
)

var activePrometheusHandler atomic.Pointer[http.Handler]

func init() {
	var h http.Handler = promhttp.HandlerFor(prometheus.NewRegistry(), promhttp.HandlerOpts{})
	activePrometheusHandler.Store(&h)
}

// WithMetricReader installs a custom sdkmetric.Reader (for example,
// sdkmetric.NewManualReader() in unit tests). When set, it overrides OTLP/HTTP
// metric endpoint discovery so tests perform zero network I/O.
func WithMetricReader(reader sdkmetric.Reader) Option {
	return func(c *setupConfig) {
		c.metricReader = reader
	}
}

// PrometheusHandler returns an http.Handler that serves the active OpenTelemetry
// Prometheus metrics registry in standard Prometheus text exposition format.
// It dynamically delegates to the registry installed by the most recent Setup call.
func PrometheusHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ptr := activePrometheusHandler.Load(); ptr != nil && *ptr != nil {
			(*ptr).ServeHTTP(w, r)
			return
		}
		http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
	})
}

// RegisterMetricsRoute mounts GET /metrics on mux using PrometheusHandler.
// It is an unauthenticated internal operational endpoint excluded from public
// OpenAPI contracts.
func RegisterMetricsRoute(mux *http.ServeMux) {
	mux.Handle("GET /metrics", PrometheusHandler())
}

func setupMeterProvider(ctx context.Context, res *resource.Resource, cfg setupConfig) (*sdkmetric.MeterProvider, error) {
	mpOpts := []sdkmetric.Option{
		sdkmetric.WithResource(res),
	}

	reg := prometheus.NewRegistry()
	promExp, err := otelprom.New(
		otelprom.WithRegisterer(reg),
		otelprom.WithoutScopeInfo(),
	)
	if err != nil {
		return nil, err
	}
	mpOpts = append(mpOpts, sdkmetric.WithReader(promExp))

	var handler http.Handler = promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
	activePrometheusHandler.Store(&handler)

	if cfg.metricReader != nil {
		mpOpts = append(mpOpts, sdkmetric.WithReader(cfg.metricReader))
	} else if shouldEnableOTLPMetricsExporter() {
		exp, err := otlpmetrichttp.New(ctx)
		if err != nil {
			// Collector setup failure must not prevent service startup.
			cfg.logger.WarnContext(ctx, "failed to initialize OTLP/HTTP metric exporter; continuing without OTLP metric export", "error", err)
		} else {
			mpOpts = append(mpOpts, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp)))
		}
	}

	return sdkmetric.NewMeterProvider(mpOpts...), nil
}

// shouldEnableOTLPMetricsExporter returns true only when OTEL_SDK_DISABLED is
// not "true" and OTEL_EXPORTER_OTLP_METRICS_ENDPOINT is explicitly set.
//
// Deliberately ignores OTEL_EXPORTER_OTLP_ENDPOINT so pointing traces at a
// trace-only collector such as local Jaeger (:4318) does not emit failing
// /v1/metrics pushes.
func shouldEnableOTLPMetricsExporter() bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") {
		return false
	}
	return strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT")) != ""
}
