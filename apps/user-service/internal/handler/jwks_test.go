package handler

import (
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
)

func TestGetJWKS(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := NewJWKSHandler(StaticJWKS(priv, "test-key"), logger)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	rec := httptest.NewRecorder()
	req := newTestRequest(t, http.MethodGet, "/.well-known/jwks.json", "")

	mux.ServeHTTP(rec, req)

	wantStatus(t, rec, http.StatusOK)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	var doc struct {
		Keys []auth.JWK `json:"keys"`
	}
	decodeBody(t, rec, &doc)
	if len(doc.Keys) != 1 {
		t.Fatalf("len(keys) = %d, want 1", len(doc.Keys))
	}
	jwk := doc.Keys[0]
	if jwk.Kid != "test-key" {
		t.Errorf("kid = %q, want test-key", jwk.Kid)
	}
	if jwk.Kty != "OKP" {
		t.Errorf("kty = %q, want OKP", jwk.Kty)
	}
}

type multiJWKSProvider struct {
	jwks []auth.JWK
}

func (m multiJWKSProvider) JWKs() ([]auth.JWK, error) {
	return m.jwks, nil
}

func TestGetJWKS_MultipleKeys(t *testing.T) {
	pub1, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub2, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwk1, err := auth.PublicKeyToJWK(pub1, "active-kid")
	if err != nil {
		t.Fatal(err)
	}
	jwk2, err := auth.PublicKeyToJWK(pub2, "verify-only-kid")
	if err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewJWKSHandler(multiJWKSProvider{jwks: []auth.JWK{jwk1, jwk2}}, logger)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	rec := httptest.NewRecorder()
	req := newTestRequest(t, http.MethodGet, "/.well-known/jwks.json", "")
	mux.ServeHTTP(rec, req)

	wantStatus(t, rec, http.StatusOK)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	var doc struct {
		Keys []auth.JWK `json:"keys"`
	}
	decodeBody(t, rec, &doc)
	if len(doc.Keys) != 2 {
		t.Fatalf("len(keys) = %d, want 2", len(doc.Keys))
	}
	if doc.Keys[0].Kid != "active-kid" || doc.Keys[1].Kid != "verify-only-kid" {
		t.Errorf("unexpected kids: %+v", doc.Keys)
	}
}
