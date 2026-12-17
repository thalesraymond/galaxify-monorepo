package sharedhttp

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

func TestTracingMiddleware_RoutePatternErrorCodeAndRequestID(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	shutdown, err := telemetry.Setup(t.Context(), "http-test", telemetry.WithSpanProcessor(sr))
	if err != nil {
		t.Fatalf("telemetry.Setup: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /dailies/{id}/complete", func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, http.StatusNotFound, "DAILY_NOT_FOUND", "Daily task not found")
	})

	handler := RequestIDMiddleware(TracingMiddleware(mux))

	const incomingTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const incomingTP = "00-" + incomingTraceID + "-00f067aa0ba902b7-01"

	req := httptest.NewRequest(http.MethodPost, "/dailies/123e4567-e89b-12d3-a456-426614174000/complete?secret=token", nil)
	req.Header.Set("traceparent", incomingTP)
	req.Header.Set("tracestate", "vendor=abc")
	req.Header.Set("X-Request-Id", "req-http-1")
	req.Header.Set("Authorization", "Bearer super-secret-jwt")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if rec.Header().Get("X-Request-Id") != "req-http-1" {
		t.Errorf("X-Request-Id = %q, want req-http-1", rec.Header().Get("X-Request-Id"))
	}

	ended := sr.Ended()
	if len(ended) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(ended))
	}
	sp := ended[0]
	if sp.SpanKind() != trace.SpanKindServer {
		t.Errorf("SpanKind = %v, want Server", sp.SpanKind())
	}
	if sp.SpanContext().TraceID().String() != incomingTraceID {
		t.Errorf("trace_id = %s, want %s", sp.SpanContext().TraceID(), incomingTraceID)
	}
	if sp.Name() != "POST /dailies/{id}/complete" {
		t.Errorf("span name = %q, want %q", sp.Name(), "POST /dailies/{id}/complete")
	}

	attrs := make(map[string]any)
	for _, a := range sp.Attributes() {
		attrs[string(a.Key)] = a.Value.AsInterface()
	}
	if attrs["request_id"] != "req-http-1" {
		t.Errorf("request_id attr = %v, want req-http-1", attrs["request_id"])
	}
	if attrs["error.code"] != "DAILY_NOT_FOUND" {
		t.Errorf("error.code attr = %v, want DAILY_NOT_FOUND", attrs["error.code"])
	}
	if attrs["http.route"] != "/dailies/{id}/complete" {
		t.Errorf("http.route attr = %v, want /dailies/{id}/complete", attrs["http.route"])
	}
}

func TestTracingMiddleware_MalformedAndOversizedHeadersSafeFallback(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	shutdown, err := telemetry.Setup(t.Context(), "http-test", telemetry.WithSpanProcessor(sr))
	if err != nil {
		t.Fatalf("telemetry.Setup: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := RequestIDMiddleware(TracingMiddleware(mux))

	cases := []struct {
		name        string
		traceparent string
		tracestate  string
	}{
		{name: "absent"},
		{name: "malformed", traceparent: "bad-header", tracestate: strings.Repeat("a=1,", 200)},
		{name: "all-zero", traceparent: "00-00000000000000000000000000000000-0000000000000000-01"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			if tc.traceparent != "" {
				req.Header.Set("traceparent", tc.traceparent)
			}
			if tc.tracestate != "" {
				req.Header.Set("tracestate", tc.tracestate)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Errorf("status = %d, want 200", rec.Code)
			}
		})
	}
}

func TestTracingAndSlog_StrictSecretAndPIIRedaction(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	shutdown, err := telemetry.Setup(t.Context(), "http-test", telemetry.WithSpanProcessor(sr))
	if err != nil {
		t.Fatalf("telemetry.Setup: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	var logBuf bytes.Buffer
	logger := slog.New(NewSlogHandler(slog.NewTextHandler(&logBuf, nil)))

	const secretJWT = "eyJhbGciOiJFZERTQSJ9.secret-jwt-payload.sig"
	const secretPassword = "correct-horse-battery-staple"
	const secretEmail = "captain.jane@galaxify.example"
	const dailyTitle = "My Private Daily Title"
	const dailyDesc = "Sensitive personal daily description"

	mux := http.NewServeMux()
	mux.HandleFunc("POST /dailies", func(w http.ResponseWriter, r *http.Request) {
		logger.InfoContext(r.Context(), "daily created")
		w.WriteHeader(http.StatusCreated)
	})

	handler := RequestIDMiddleware(TracingMiddleware(mux))

	body := `{"title":"` + dailyTitle + `","description":"` + dailyDesc + `","email":"` + secretEmail + `","password":"` + secretPassword + `"}`
	req := httptest.NewRequest(http.MethodPost, "/dailies", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+secretJWT)
	req.Header.Set("X-Request-Id", "req-redact-1")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	logOut := logBuf.String()
	for _, forbidden := range []string{secretJWT, secretPassword, secretEmail, dailyTitle, dailyDesc} {
		if strings.Contains(logOut, forbidden) {
			t.Errorf("log leaked forbidden value %q: %s", forbidden, logOut)
		}
	}
	for _, required := range []string{"trace_id=", "span_id=", "request_id=req-redact-1"} {
		if !strings.Contains(logOut, required) {
			t.Errorf("log missing %q: %s", required, logOut)
		}
	}

	for _, sp := range sr.Ended() {
		if strings.Contains(sp.Name(), secretJWT) || strings.Contains(sp.Name(), dailyTitle) {
			t.Errorf("span name leaked sensitive value: %s", sp.Name())
		}
		for _, attr := range sp.Attributes() {
			v := attr.Value.Emit()
			for _, forbidden := range []string{secretJWT, secretPassword, secretEmail, dailyTitle, dailyDesc} {
				if strings.Contains(v, forbidden) {
					t.Errorf("span attr %s leaked forbidden value %q: %s", attr.Key, forbidden, v)
				}
			}
		}
	}
}
