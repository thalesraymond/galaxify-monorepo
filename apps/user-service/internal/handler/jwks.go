package handler

import (
	"crypto/ed25519"
	"log/slog"
	"net/http"

	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

// JWKSProvider supplies all currently publishable public keys (ACTIVE and non-expired VERIFY_ONLY).
type JWKSProvider interface {
	JWKs() ([]auth.JWK, error)
}

type staticJWKSProvider struct {
	privateKey ed25519.PrivateKey
	kid        string
}

func (s staticJWKSProvider) JWKs() ([]auth.JWK, error) {
	jwk, err := auth.PublicKeyToJWK(s.privateKey.Public().(ed25519.PublicKey), s.kid)
	if err != nil {
		return nil, err
	}
	return []auth.JWK{jwk}, nil
}

// StaticJWKS returns a JWKSProvider fixed to a single keypair (for tests).
func StaticJWKS(privateKey ed25519.PrivateKey, kid string) JWKSProvider {
	return staticJWKSProvider{privateKey: privateKey, kid: kid}
}

// JWKSHandler exposes publishable public signing keys in JWKS format.
type JWKSHandler struct {
	provider JWKSProvider
	logger   *slog.Logger
}

// NewJWKSHandler creates a JWKSHandler backed by provider.
func NewJWKSHandler(provider JWKSProvider, logger *slog.Logger) *JWKSHandler {
	return &JWKSHandler{
		provider: provider,
		logger:   logger,
	}
}

// RegisterRoutes wires the JWKS route into the given mux.
func (h *JWKSHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/.well-known/jwks.json", h.GetJWKS)
}

// GetJWKS returns all publishable Ed25519 public keys as a JWKS document with
// Cache-Control: no-store so intermediaries do not cache retired or revoked keys.
func (h *JWKSHandler) GetJWKS(w http.ResponseWriter, r *http.Request) {
	jwks, err := h.provider.JWKs()
	if err != nil {
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	sharedhttp.WriteJSON(w, http.StatusOK, struct {
		Keys []auth.JWK `json:"keys"`
	}{Keys: jwks})
}
