package ratelimit

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

func TestIPLimiter_BurstAndRefill(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	limiter := NewIPLimiter(10, 3, 100)
	limiter.now = func() time.Time { return now }

	handler := limiter.Wrap(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	for i := range 3 {
		req := httptest.NewRequest(http.MethodPost, "/auth/email-verification/confirm", nil)
		req.RemoteAddr = "192.0.2.10:1234"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("burst request %d status = %d, want 200", i+1, rec.Code)
		}
	}

	// 4th request from same IP must be rejected with 429, Retry-After, and USER_RATE_LIMITED.
	req := httptest.NewRequest(http.MethodPost, "/auth/email-verification/confirm", nil)
	req.RemoteAddr = "192.0.2.10:5678"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("4th request status = %d, want 429", rec.Code)
	}
	retryAfter, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	if err != nil || retryAfter < 1 {
		t.Fatalf("Retry-After = %q, want >= 1", rec.Header().Get("Retry-After"))
	}
	var errResp sharedhttp.ErrorResponse
	if err := json.NewDecoder(rec.Body).Decode(&errResp); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if errResp.Error.Code != "USER_RATE_LIMITED" {
		t.Fatalf("error.code = %q, want USER_RATE_LIMITED", errResp.Error.Code)
	}

	// Different IP still has its own full burst.
	otherReq := httptest.NewRequest(http.MethodPost, "/auth/email-verification/confirm", nil)
	otherReq.RemoteAddr = "192.0.2.99:1234"
	otherRec := httptest.NewRecorder()
	handler.ServeHTTP(otherRec, otherReq)
	if otherRec.Code != http.StatusOK {
		t.Fatalf("other IP status = %d, want 200", otherRec.Code)
	}

	// Advance clock by 6 seconds (10 req/min = 1 token per 6s).
	now = now.Add(6 * time.Second)
	refilledReq := httptest.NewRequest(http.MethodPost, "/auth/email-verification/confirm", nil)
	refilledReq.RemoteAddr = "192.0.2.10:1234"
	refilledRec := httptest.NewRecorder()
	handler.ServeHTTP(refilledRec, refilledReq)
	if refilledRec.Code != http.StatusOK {
		t.Fatalf("refilled request status = %d, want 200", refilledRec.Code)
	}
}

func TestIPLimiter_BoundedCapacity(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	limiter := NewIPLimiter(10, 2, 3)
	limiter.now = func() time.Time { return now }

	for _, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"} {
		limiter.Allow(ip)
		now = now.Add(time.Millisecond)
	}
	if len(limiter.buckets) > 3 {
		t.Fatalf("buckets len = %d, want <= 3", len(limiter.buckets))
	}
}
