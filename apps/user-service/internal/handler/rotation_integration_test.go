//go:build integration

package handler_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/handler"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/keys"
	usersession "github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/session"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type controllableKeyringStore struct {
	inner     keys.KeyringStore
	calls     atomic.Int64
	mu        sync.RWMutex
	forcedErr error
}

func (s *controllableKeyringStore) ListPublishableKeys(ctx context.Context) ([]database.JwtKey, error) {
	s.calls.Add(1)
	s.mu.RLock()
	err := s.forcedErr
	s.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	return s.inner.ListPublishableKeys(ctx)
}

func (s *controllableKeyringStore) setError(err error) {
	s.mu.Lock()
	s.forcedErr = err
	s.mu.Unlock()
}

type userServiceReplica struct {
	server  *httptest.Server
	keyring *keys.Keyring
	store   *controllableKeyringStore
	cancel  context.CancelFunc
}

func newUserServiceReplica(
	t *testing.T,
	pool *pgxpool.Pool,
	logger *slog.Logger,
	reloadInterval time.Duration,
	minRefreshInterval time.Duration,
	startPeriodic bool,
) *userServiceReplica {
	t.Helper()
	ctx := t.Context()
	db := database.New(pool)

	if _, err := keys.BootstrapActiveKey(ctx, db); err != nil {
		t.Fatalf("bootstrap active key: %v", err)
	}

	ctrlStore := &controllableKeyringStore{inner: db}
	keyring := keys.NewKeyring(ctrlStore, logger)
	keyring.SetReloadInterval(reloadInterval)
	keyring.SetMinRefreshInterval(minRefreshInterval)
	if err := keyring.Reload(ctx); err != nil {
		t.Fatalf("initial keyring reload: %v", err)
	}

	reloadCtx, reloadCancel := context.WithCancel(ctx)
	if startPeriodic {
		go keyring.StartPeriodicReload(reloadCtx)
	}

	mux := http.NewServeMux()
	tokenIssuer := handler.NewTokenIssuer(keyring, db)
	sessionMgr := usersession.NewManager(pool, func(tx pgx.Tx) usersession.Store { return database.New(tx) })
	handler.NewSessionHandler(sessionMgr, tokenIssuer, logger).RegisterRoutes(mux)
	handler.NewJWKSHandler(keyring, logger).RegisterRoutes(mux)

	authHandshake := sharedhttp.NewAuthHandshake(keyring)
	handler.NewMeHandler(
		db,
		pool,
		func(tx pgx.Tx) handler.MeStore { return database.New(tx) },
		sessionMgr,
		authHandshake,
		logger,
	).RegisterMeRoutes(mux)

	srv := httptest.NewServer(sharedhttp.RequestIDMiddleware(mux))
	r := &userServiceReplica{
		server:  srv,
		keyring: keyring,
		store:   ctrlStore,
		cancel:  reloadCancel,
	}
	t.Cleanup(func() {
		r.close()
	})
	return r
}

func (r *userServiceReplica) close() {
	r.cancel()
	r.server.Close()
}

type jwksProxy struct {
	server *httptest.Server
	hits   atomic.Int64
	mu     sync.RWMutex
	target string
	status int
}

func newJWKSProxy(t *testing.T, targetBaseURL string) *jwksProxy {
	t.Helper()
	p := &jwksProxy{target: targetBaseURL}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.hits.Add(1)
		p.mu.RLock()
		status := p.status
		target := p.target
		p.mu.RUnlock()

		if status != 0 {
			http.Error(w, "jwks outage", status)
			return
		}

		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target+"/.well-known/jwks.json", nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *jwksProxy) url() string {
	return p.server.URL + "/.well-known/jwks.json"
}

func (p *jwksProxy) setTarget(targetBaseURL string) {
	p.mu.Lock()
	p.target = targetBaseURL
	p.mu.Unlock()
}

func (p *jwksProxy) setOutageStatus(status int) {
	p.mu.Lock()
	p.status = status
	p.mu.Unlock()
}

type downstreamVerifier struct {
	server *httptest.Server
	cache  *auth.SimpleJWKSCache
}

func newDownstreamVerifier(t *testing.T, jwksURL string, maxTTL, minRefresh time.Duration) *downstreamVerifier {
	t.Helper()
	cache := auth.NewSimpleJWKSCache(jwksURL)
	cache.SetMaxCacheTTL(maxTTL)
	cache.SetMinRefreshInterval(minRefresh)

	hs := sharedhttp.NewAuthHandshake(cache)
	mux := http.NewServeMux()
	mux.Handle("GET /protected", hs.RequireAuth(func(w http.ResponseWriter, r *http.Request, userID string) {
		sharedhttp.WriteJSON(w, http.StatusOK, map[string]string{"user_id": userID})
	}))

	srv := httptest.NewServer(sharedhttp.RequestIDMiddleware(mux))
	v := &downstreamVerifier{server: srv, cache: cache}
	t.Cleanup(srv.Close)
	return v
}

func resetRotationTables(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `TRUNCATE jwt_keys, refresh_tokens, users CASCADE`); err != nil {
		t.Fatalf("truncate tables: %v", err)
	}
}

func seedRotationUser(t *testing.T, pool *pgxpool.Pool, email, username, password string) database.User {
	t.Helper()
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	user, err := database.New(pool).InsertUser(t.Context(), database.InsertUserParams{
		ID:           pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Email:        email,
		Username:     username,
		PasswordHash: hash,
	})
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}
	return user
}

type loginResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

func httpLogin(t *testing.T, baseURL, email, password string) loginResp {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	resp, err := http.Post(baseURL+"/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /auth/login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /auth/login status = %d, body = %s", resp.StatusCode, raw)
	}
	var out loginResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	return out
}

func httpRefresh(t *testing.T, baseURL, refreshToken string) (int, loginResp, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"refresh_token": refreshToken})
	resp, err := http.Post(baseURL+"/auth/refresh", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /auth/refresh: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out loginResp
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode refresh response: %v", err)
		}
	}
	return resp.StatusCode, out, string(raw)
}

func httpBearerGet(t *testing.T, url, token string) (int, string, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var code string
	if resp.StatusCode >= 400 {
		var er sharedhttp.ErrorResponse
		if json.Unmarshal(raw, &er) == nil {
			code = er.Error.Code
		}
	}
	return resp.StatusCode, code, string(raw)
}

func fetchJWKSDoc(t *testing.T, baseURL string) ([]auth.JWK, string, string) {
	t.Helper()
	resp, err := http.Get(baseURL + "/.well-known/jwks.json")
	if err != nil {
		t.Fatalf("GET /.well-known/jwks.json: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("JWKS status = %d, body = %s", resp.StatusCode, raw)
	}
	var doc struct {
		Keys []auth.JWK `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode JWKS: %v", err)
	}
	return doc.Keys, resp.Header.Get("Cache-Control"), string(raw)
}

func jwkKIDs(jwks []auth.JWK) map[string]bool {
	m := make(map[string]bool, len(jwks))
	for _, k := range jwks {
		m[k.Kid] = true
	}
	return m
}

func tokenKID(t *testing.T, token string) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		t.Fatalf("malformed JWT")
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode JWT header: %v", err)
	}
	var hdr struct {
		KID string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		t.Fatalf("unmarshal JWT header: %v", err)
	}
	return hdr.KID
}

func mintTokenWithKID(t *testing.T, kid string) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tok, err := auth.IssueAccessToken(priv, kid, uuid.New().String(), "flood@example.com", true)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}
	return tok
}

func mintTokenWithoutKID(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   uuid.New().String(),
			Issuer:    "galaxify-user-service",
			Audience:  jwt.ClaimStrings{"galaxify"},
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(auth.AccessTokenLifetime)),
		},
		Email:         "nokid@example.com",
		EmailVerified: true,
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return signed
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestKeyRotationAcrossServices_Postgres(t *testing.T) {
	prevDefault := slog.Default()
	var globalLogBuf syncBuffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&globalLogBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevDefault) })

	pool := pgtest.New(t, "../../sql/schema")
	db := database.New(pool)
	op := keys.NewOperator(pool, db)

	t.Run("overlap across replicas and cold-cache ForceRefresh", func(t *testing.T) {
		resetRotationTables(t, pool)
		var logBuf syncBuffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))

		seedRotationUser(t, pool, "player@example.com", "player", "correct-password-1")

		// Replica A disables periodic reload so /users/me exercises on-demand miss reload.
		repA := newUserServiceReplica(t, pool, logger, 0, 0, false)
		// Replica B enables periodic reload to converge automatically after rotation.
		repB := newUserServiceReplica(t, pool, logger, 25*time.Millisecond, 0, true)

		proxy := newJWKSProxy(t, repB.server.URL)
		downstream := newDownstreamVerifier(t, proxy.url(), 5*time.Minute, 0)

		k1Sess := httpLogin(t, repA.server.URL, "player@example.com", "correct-password-1")
		k1 := tokenKID(t, k1Sess.AccessToken)

		// Warm downstream verifier with K1 only.
		if status, _, body := httpBearerGet(t, downstream.server.URL+"/protected", k1Sess.AccessToken); status != http.StatusOK {
			t.Fatalf("warm downstream with T_old: status=%d body=%s", status, body)
		}
		jwks, cc, _ := fetchJWKSDoc(t, repB.server.URL)
		if cc != "no-store" {
			t.Fatalf("JWKS Cache-Control = %q, want no-store", cc)
		}
		if kids := jwkKIDs(jwks); len(kids) != 1 || !kids[k1] {
			t.Fatalf("initial JWKS kids = %v, want only {%s}", kids, k1)
		}

		// Rotate K1 -> VERIFY_ONLY (private_key = NULL), K2 -> ACTIVE.
		rot, err := op.Rotate(t.Context(), keys.DefaultOverlap)
		if err != nil {
			t.Fatalf("Rotate: %v", err)
		}
		if rot.PreviousKID != k1 {
			t.Fatalf("PreviousKID = %q, want %q", rot.PreviousKID, k1)
		}
		k2 := rot.NewKID

		var status string
		var priv []byte
		if err := pool.QueryRow(t.Context(), `SELECT status, private_key FROM jwt_keys WHERE kid = $1`, k1).Scan(&status, &priv); err != nil {
			t.Fatalf("query demoted key: %v", err)
		}
		if status != keys.StatusVerifyOnly || priv != nil {
			t.Fatalf("K1 after rotate = (status=%q, privLen=%d), want (VERIFY_ONLY, 0)", status, len(priv))
		}

		// Replica B picks up K2 via periodic reload.
		waitForCondition(t, 2*time.Second, "replica B periodic reload picks up K2", func() bool {
			_, activeKID, err := repB.keyring.SigningKey()
			return err == nil && activeKID == k2
		})

		k2Sess := httpLogin(t, repB.server.URL, "player@example.com", "correct-password-1")
		if got := tokenKID(t, k2Sess.AccessToken); got != k2 {
			t.Fatalf("T_new kid = %q, want %q", got, k2)
		}

		hitsBefore := proxy.hits.Load()
		// Downstream holding only K1 receives T_new -> ForceRefresh -> verifies T_new.
		if status, _, body := httpBearerGet(t, downstream.server.URL+"/protected", k2Sess.AccessToken); status != http.StatusOK {
			t.Fatalf("downstream T_new: status=%d body=%s", status, body)
		}
		if got := proxy.hits.Load() - hitsBefore; got != 1 {
			t.Fatalf("expected exactly 1 JWKS ForceRefresh on T_new, got %d", got)
		}

		// Existing T_old continues to verify on downstream during overlap.
		if status, _, body := httpBearerGet(t, downstream.server.URL+"/protected", k1Sess.AccessToken); status != http.StatusOK {
			t.Fatalf("downstream T_old during overlap: status=%d body=%s", status, body)
		}

		// user-service Replica A /users/me verifies T_new via Keyring miss-reload AND still verifies T_old.
		if status, _, body := httpBearerGet(t, repA.server.URL+"/users/me", k2Sess.AccessToken); status != http.StatusOK {
			t.Fatalf("replica A /users/me T_new (miss-reload): status=%d body=%s", status, body)
		}
		if status, _, body := httpBearerGet(t, repA.server.URL+"/users/me", k1Sess.AccessToken); status != http.StatusOK {
			t.Fatalf("replica A /users/me T_old during overlap: status=%d body=%s", status, body)
		}
	})

	t.Run("concurrent random-kid flood bounded by singleflight and cooldown", func(t *testing.T) {
		resetRotationTables(t, pool)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		seedRotationUser(t, pool, "flood@example.com", "flooduser", "correct-password-1")

		const cooldown = 300 * time.Millisecond
		rep := newUserServiceReplica(t, pool, logger, 0, cooldown, false)
		proxy := newJWKSProxy(t, rep.server.URL)
		downstream := newDownstreamVerifier(t, proxy.url(), 5*time.Minute, cooldown)

		validSess := httpLogin(t, rep.server.URL, "flood@example.com", "correct-password-1")
		// Warm cache, then wait past cooldown so the flood exercises singleflight on the initial miss fetch.
		if status, _, body := httpBearerGet(t, downstream.server.URL+"/protected", validSess.AccessToken); status != http.StatusOK {
			t.Fatalf("warm downstream: status=%d body=%s", status, body)
		}
		time.Sleep(cooldown + 50*time.Millisecond)
		proxy.hits.Store(0)

		const floodCount = 40
		tokens := make([]string, floodCount)
		for i := 0; i < floodCount; i++ {
			tokens[i] = mintTokenWithKID(t, "rand-"+uuid.New().String())
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		statuses := make([]int, floodCount)
		codes := make([]string, floodCount)
		for i := 0; i < floodCount; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				statuses[idx], codes[idx], _ = httpBearerGet(t, downstream.server.URL+"/protected", tokens[idx])
			}(i)
		}
		close(start)
		wg.Wait()

		for i := 0; i < floodCount; i++ {
			if statuses[i] != http.StatusUnauthorized || codes[i] != "AUTH_UNKNOWN_KID" {
				t.Fatalf("flood req %d = (%d, %q), want (401, AUTH_UNKNOWN_KID)", i, statuses[i], codes[i])
			}
		}
		if hits := proxy.hits.Load(); hits != 1 {
			t.Fatalf("JWKS hits during concurrent flood = %d, want 1", hits)
		}

		// Second wave inside cooldown must perform 0 extra fetches.
		for i := 0; i < 10; i++ {
			st, code, _ := httpBearerGet(t, downstream.server.URL+"/protected", mintTokenWithKID(t, "wave2-"+uuid.New().String()))
			if st != http.StatusUnauthorized || code != "AUTH_UNKNOWN_KID" {
				t.Fatalf("wave2 req %d = (%d, %q), want (401, AUTH_UNKNOWN_KID)", i, st, code)
			}
		}
		if hits := proxy.hits.Load(); hits != 1 {
			t.Fatalf("JWKS hits after wave2 inside cooldown = %d, want 1", hits)
		}

		// Legitimate token continues to succeed without triggering a fetch.
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", validSess.AccessToken); st != http.StatusOK {
			t.Fatalf("valid token during flood: status=%d body=%s", st, body)
		}
		if hits := proxy.hits.Load(); hits != 1 {
			t.Fatalf("JWKS hits after valid token = %d, want 1", hits)
		}

		// After cooldown elapses, the next miss is allowed to fetch again.
		time.Sleep(cooldown + 50*time.Millisecond)
		st, code, _ := httpBearerGet(t, downstream.server.URL+"/protected", mintTokenWithKID(t, "after-cooldown-"+uuid.New().String()))
		if st != http.StatusUnauthorized || code != "AUTH_UNKNOWN_KID" {
			t.Fatalf("post-cooldown miss = (%d, %q), want (401, AUTH_UNKNOWN_KID)", st, code)
		}
		if hits := proxy.hits.Load(); hits != 2 {
			t.Fatalf("JWKS hits after cooldown elapsed = %d, want 2", hits)
		}

		// user-service /users/me Keyring miss-reload is also bounded by singleflight + cooldown.
		time.Sleep(cooldown + 50*time.Millisecond)
		rep.store.calls.Store(0)
		start2 := make(chan struct{})
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start2
				st, code, _ := httpBearerGet(t, rep.server.URL+"/users/me", mintTokenWithKID(t, "kr-flood-"+uuid.New().String()))
				if st != http.StatusUnauthorized || code != "AUTH_UNKNOWN_KID" {
					t.Errorf("keyring flood = (%d, %q), want (401, AUTH_UNKNOWN_KID)", st, code)
				}
			}()
		}
		close(start2)
		wg.Wait()
		if calls := rep.store.calls.Load(); calls != 1 {
			t.Fatalf("Keyring DB reload calls during concurrent flood = %d, want 1", calls)
		}
	})

	t.Run("service restart mid-overlap preserves both K1 and K2", func(t *testing.T) {
		resetRotationTables(t, pool)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		seedRotationUser(t, pool, "restart@example.com", "restartuser", "correct-password-1")

		rep1 := newUserServiceReplica(t, pool, logger, 0, 0, false)
		k1Sess := httpLogin(t, rep1.server.URL, "restart@example.com", "correct-password-1")
		k1 := tokenKID(t, k1Sess.AccessToken)

		rot, err := op.Rotate(t.Context(), keys.DefaultOverlap)
		if err != nil {
			t.Fatalf("Rotate: %v", err)
		}
		k2 := rot.NewKID
		if err := rep1.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("rep1 reload: %v", err)
		}
		k2Sess := httpLogin(t, rep1.server.URL, "restart@example.com", "correct-password-1")

		if got := tokenKID(t, k2Sess.AccessToken); got != k2 {
			t.Fatalf("k2Sess kid = %q, want %q", got, k2)
		}

		// Tear down replica and verifier completely, simulating restart.
		rep1.close()

		repRestarted := newUserServiceReplica(t, pool, logger, 0, 0, false)
		_, activeAfterRestart, err := repRestarted.keyring.SigningKey()
		if err != nil {
			t.Fatalf("active key after restart: %v", err)
		}
		if activeAfterRestart != k2 {
			t.Fatalf("active key after restart = %q, want %q (must not mint a new key)", activeAfterRestart, k2)
		}

		downstreamRestarted := newDownstreamVerifier(t, repRestarted.server.URL+"/.well-known/jwks.json", 5*time.Minute, 10*time.Second)
		if err := downstreamRestarted.cache.ForceRefresh(t.Context()); err != nil {
			t.Fatalf("downstream startup ForceRefresh: %v", err)
		}

		for name, tok := range map[string]string{"K1": k1Sess.AccessToken, "K2": k2Sess.AccessToken} {
			if st, _, body := httpBearerGet(t, repRestarted.server.URL+"/users/me", tok); st != http.StatusOK {
				t.Fatalf("restarted /users/me %s: status=%d body=%s", name, st, body)
			}
			if st, _, body := httpBearerGet(t, downstreamRestarted.server.URL+"/protected", tok); st != http.StatusOK {
				t.Fatalf("restarted downstream %s: status=%d body=%s", name, st, body)
			}
		}
		if got := tokenKID(t, k1Sess.AccessToken); got != k1 {
			t.Fatalf("k1Sess kid = %q, want %q", got, k1)
		}
	})

	t.Run("retired key rejected after verify_until expiry and downstream TTL refresh", func(t *testing.T) {
		resetRotationTables(t, pool)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		seedRotationUser(t, pool, "retire@example.com", "retireuser", "correct-password-1")

		const maxTTL = 80 * time.Millisecond
		rep := newUserServiceReplica(t, pool, logger, 0, 0, false)
		k1Sess := httpLogin(t, rep.server.URL, "retire@example.com", "correct-password-1")
		k1 := tokenKID(t, k1Sess.AccessToken)

		rot, err := op.Rotate(t.Context(), keys.DefaultOverlap)
		if err != nil {
			t.Fatalf("Rotate: %v", err)
		}
		k2 := rot.NewKID
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("reload: %v", err)
		}
		k2Sess := httpLogin(t, rep.server.URL, "retire@example.com", "correct-password-1")

		downstream := newDownstreamVerifier(t, rep.server.URL+"/.well-known/jwks.json", maxTTL, 0)
		// Warm downstream with both K1 and K2.
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", k1Sess.AccessToken); st != http.StatusOK {
			t.Fatalf("warm K1: status=%d body=%s", st, body)
		}
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", k2Sess.AccessToken); st != http.StatusOK {
			t.Fatalf("warm K2: status=%d body=%s", st, body)
		}

		// Expire K1's verify_until without running a sweep — ListPublishableKeys must exclude it automatically.
		if _, err := pool.Exec(t.Context(),
			`UPDATE jwt_keys SET verify_until = now() - interval '1 second' WHERE kid = $1`, k1,
		); err != nil {
			t.Fatalf("expire verify_until: %v", err)
		}
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("reload after expiry: %v", err)
		}
		jwks, _, _ := fetchJWKSDoc(t, rep.server.URL)
		if kids := jwkKIDs(jwks); kids[k1] || !kids[k2] {
			t.Fatalf("JWKS after expiry = %v, want only {%s}", kids, k2)
		}

		// Wait past downstream maxCacheTTL so K1 is evicted on next request.
		time.Sleep(maxTTL + 30*time.Millisecond)

		if st, code, body := httpBearerGet(t, downstream.server.URL+"/protected", k1Sess.AccessToken); st != http.StatusUnauthorized || code != "AUTH_UNKNOWN_KID" {
			t.Fatalf("downstream expired K1 = (%d, %q) body=%s, want (401, AUTH_UNKNOWN_KID)", st, code, body)
		}
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", k2Sess.AccessToken); st != http.StatusOK {
			t.Fatalf("downstream active K2: status=%d body=%s", st, body)
		}
		if st, code, body := httpBearerGet(t, rep.server.URL+"/users/me", k1Sess.AccessToken); st != http.StatusUnauthorized || code != "AUTH_UNKNOWN_KID" {
			t.Fatalf("/users/me expired K1 = (%d, %q) body=%s, want (401, AUTH_UNKNOWN_KID)", st, code, body)
		}
		if st, _, body := httpBearerGet(t, rep.server.URL+"/users/me", k2Sess.AccessToken); st != http.StatusOK {
			t.Fatalf("/users/me active K2: status=%d body=%s", st, body)
		}
	})

	t.Run("emergency revocation by kid and --active recovers via POST /auth/refresh", func(t *testing.T) {
		resetRotationTables(t, pool)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		seedRotationUser(t, pool, "revoke@example.com", "revokeuser", "correct-password-1")

		const maxTTL = 80 * time.Millisecond
		rep := newUserServiceReplica(t, pool, logger, 0, 0, false)
		k1Sess := httpLogin(t, rep.server.URL, "revoke@example.com", "correct-password-1")
		k1 := tokenKID(t, k1Sess.AccessToken)

		rot, err := op.Rotate(t.Context(), keys.DefaultOverlap)
		if err != nil {
			t.Fatalf("Rotate: %v", err)
		}
		k2 := rot.NewKID
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("reload: %v", err)
		}
		k2Sess := httpLogin(t, rep.server.URL, "revoke@example.com", "correct-password-1")

		downstream := newDownstreamVerifier(t, rep.server.URL+"/.well-known/jwks.json", maxTTL, 0)
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", k1Sess.AccessToken); st != http.StatusOK {
			t.Fatalf("warm K1: status=%d body=%s", st, body)
		}
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", k2Sess.AccessToken); st != http.StatusOK {
			t.Fatalf("warm K2: status=%d body=%s", st, body)
		}

		// Revoke VERIFY_ONLY K1 by --kid.
		if _, err := op.Revoke(t.Context(), keys.RevokeOptions{KID: k1}); err != nil {
			t.Fatalf("Revoke --kid K1: %v", err)
		}
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("reload after revoke K1: %v", err)
		}
		jwks, _, _ := fetchJWKSDoc(t, rep.server.URL)
		if kids := jwkKIDs(jwks); kids[k1] || !kids[k2] {
			t.Fatalf("JWKS after revoke K1 = %v, want only {%s}", kids, k2)
		}

		time.Sleep(maxTTL + 30*time.Millisecond)
		if st, code, _ := httpBearerGet(t, downstream.server.URL+"/protected", k1Sess.AccessToken); st != http.StatusUnauthorized || code != "AUTH_UNKNOWN_KID" {
			t.Fatalf("revoked K1 downstream = (%d, %q), want (401, AUTH_UNKNOWN_KID)", st, code)
		}
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", k2Sess.AccessToken); st != http.StatusOK {
			t.Fatalf("K2 downstream after K1 revoked: status=%d body=%s", st, body)
		}

		// Refresh using K1 session's refresh token succeeds and issues a valid K2 token.
		st, refreshed1, raw := httpRefresh(t, rep.server.URL, k1Sess.RefreshToken)
		if st != http.StatusOK {
			t.Fatalf("refresh after K1 revoke: status=%d body=%s", st, raw)
		}
		if got := tokenKID(t, refreshed1.AccessToken); got != k2 {
			t.Fatalf("refreshed1 kid = %q, want %q", got, k2)
		}
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", refreshed1.AccessToken); st != http.StatusOK {
			t.Fatalf("downstream refreshed1: status=%d body=%s", st, body)
		}

		// Emergency revoke ACTIVE K2 via --active.
		revActive, err := op.Revoke(t.Context(), keys.RevokeOptions{Active: true})
		if err != nil {
			t.Fatalf("Revoke --active: %v", err)
		}
		k3 := revActive.ReplacementKID
		if revActive.RevokedKID != k2 || k3 == "" {
			t.Fatalf("unexpected revoke --active result: %+v", revActive)
		}
		var k2Status string
		var k2Priv []byte
		if err := pool.QueryRow(t.Context(), `SELECT status, private_key FROM jwt_keys WHERE kid = $1`, k2).Scan(&k2Status, &k2Priv); err != nil {
			t.Fatalf("query revoked K2: %v", err)
		}
		if k2Status != keys.StatusRevoked || k2Priv != nil {
			t.Fatalf("K2 = (status=%q, privLen=%d), want (REVOKED, 0)", k2Status, len(k2Priv))
		}

		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("reload after revoke --active: %v", err)
		}
		jwks, _, _ = fetchJWKSDoc(t, rep.server.URL)
		if kids := jwkKIDs(jwks); kids[k1] || kids[k2] || !kids[k3] {
			t.Fatalf("JWKS after revoke --active = %v, want only {%s}", kids, k3)
		}

		time.Sleep(maxTTL + 30*time.Millisecond)
		if st, code, _ := httpBearerGet(t, downstream.server.URL+"/protected", k2Sess.AccessToken); st != http.StatusUnauthorized || code != "AUTH_UNKNOWN_KID" {
			t.Fatalf("revoked K2 downstream = (%d, %q), want (401, AUTH_UNKNOWN_KID)", st, code)
		}
		if st, code, _ := httpBearerGet(t, rep.server.URL+"/users/me", k2Sess.AccessToken); st != http.StatusUnauthorized || code != "AUTH_UNKNOWN_KID" {
			t.Fatalf("revoked K2 /users/me = (%d, %q), want (401, AUTH_UNKNOWN_KID)", st, code)
		}

		// Refresh using K2 session's refresh token recovers transparently under K3.
		st, refreshed2, raw := httpRefresh(t, rep.server.URL, k2Sess.RefreshToken)
		if st != http.StatusOK {
			t.Fatalf("refresh after K2 revoke: status=%d body=%s", st, raw)
		}
		if got := tokenKID(t, refreshed2.AccessToken); got != k3 {
			t.Fatalf("refreshed2 kid = %q, want %q", got, k3)
		}
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", refreshed2.AccessToken); st != http.StatusOK {
			t.Fatalf("downstream refreshed2: status=%d body=%s", st, body)
		}
		if st, _, body := httpBearerGet(t, rep.server.URL+"/users/me", refreshed2.AccessToken); st != http.StatusOK {
			t.Fatalf("/users/me refreshed2: status=%d body=%s", st, body)
		}
	})

	t.Run("key-source outages preserve stale known keys and fail unknown kids", func(t *testing.T) {
		resetRotationTables(t, pool)
		var logBuf syncBuffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		seedRotationUser(t, pool, "outage@example.com", "outageuser", "correct-password-1")

		const maxTTL = 220 * time.Millisecond
		const cooldown = 120 * time.Millisecond
		rep := newUserServiceReplica(t, pool, logger, 0, 0, false)
		sess := httpLogin(t, rep.server.URL, "outage@example.com", "correct-password-1")
		k1 := tokenKID(t, sess.AccessToken)

		// (a) Transient user_db outage during Keyring.Reload preserves last-known-good signing & verification keys.
		rep.store.setError(errors.New("simulated user_db outage"))
		if err := rep.keyring.Reload(t.Context()); err == nil {
			t.Fatal("expected Keyring.Reload error during user_db outage")
		}
		if !strings.Contains(logBuf.String(), "keeping last-known-good keyring") {
			t.Fatalf("expected stale-keyring error log, got: %s", logBuf.String())
		}
		if _, activeKID, err := rep.keyring.SigningKey(); err != nil || activeKID != k1 {
			t.Fatalf("SigningKey during DB outage = (%q, %v), want (%q, nil)", activeKID, err, k1)
		}
		if st, _, body := httpBearerGet(t, rep.server.URL+"/users/me", sess.AccessToken); st != http.StatusOK {
			t.Fatalf("/users/me during DB outage: status=%d body=%s", st, body)
		}
		// Unknown kid on /users/me during DB outage returns 500 AUTH_KEY_FETCH_FAILED.
		if st, code, body := httpBearerGet(t, rep.server.URL+"/users/me", mintTokenWithKID(t, "unknown-during-db-outage")); st != http.StatusInternalServerError || code != "AUTH_KEY_FETCH_FAILED" {
			t.Fatalf("/users/me unknown kid during DB outage = (%d, %q) body=%s, want (500, AUTH_KEY_FETCH_FAILED)", st, code, body)
		}
		jwks, _, _ := fetchJWKSDoc(t, rep.server.URL)
		if !jwkKIDs(jwks)[k1] {
			t.Fatalf("JWKS during DB outage lost K1: %v", jwks)
		}
		rep.store.setError(nil)
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("Keyring.Reload recovery failed: %v", err)
		}

		// (b) JWKS outage (HTTP 503) after maxCacheTTL expiry serves stale known keys with cooldown,
		// and returns 500 AUTH_KEY_FETCH_FAILED for unknown kids.
		proxy := newJWKSProxy(t, rep.server.URL)
		downstream := newDownstreamVerifier(t, proxy.url(), maxTTL, cooldown)
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", sess.AccessToken); st != http.StatusOK {
			t.Fatalf("warm downstream: status=%d body=%s", st, body)
		}
		proxy.setOutageStatus(http.StatusServiceUnavailable)
		proxy.hits.Store(0)

		time.Sleep(maxTTL + 30*time.Millisecond)
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", sess.AccessToken); st != http.StatusOK {
			t.Fatalf("downstream stale fallback on 503 outage: status=%d body=%s", st, body)
		}
		if hits := proxy.hits.Load(); hits != 1 {
			t.Fatalf("proxy hits on first outage retry = %d, want 1", hits)
		}
		if !strings.Contains(globalLogBuf.String(), "serving stale cached key") {
			t.Fatalf("expected stale-key warning log from SimpleJWKSCache, got: %s", globalLogBuf.String())
		}

		// Inside cooldown: known key served without retry; unknown kid returns 500 AUTH_KEY_FETCH_FAILED.
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", sess.AccessToken); st != http.StatusOK {
			t.Fatalf("downstream stale fallback during cooldown: status=%d body=%s", st, body)
		}
		if st, code, body := httpBearerGet(t, downstream.server.URL+"/protected", mintTokenWithKID(t, "unknown-during-jwks-outage")); st != http.StatusInternalServerError || code != "AUTH_KEY_FETCH_FAILED" {
			t.Fatalf("unknown kid during JWKS outage = (%d, %q) body=%s, want (500, AUTH_KEY_FETCH_FAILED)", st, code, body)
		}
		if hits := proxy.hits.Load(); hits != 1 {
			t.Fatalf("proxy hits inside outage cooldown = %d, want 1", hits)
		}

		// Rotate and recover JWKS; after cooldown expires, K1 is dropped and K2 verifies.
		rot, err := op.Rotate(t.Context(), keys.DefaultOverlap)
		if err != nil {
			t.Fatalf("Rotate: %v", err)
		}
		if _, err := op.Revoke(t.Context(), keys.RevokeOptions{KID: k1}); err != nil {
			t.Fatalf("Revoke K1: %v", err)
		}
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("reload after recovery rotate: %v", err)
		}
		k2Sess := httpLogin(t, rep.server.URL, "outage@example.com", "correct-password-1")
		if got := tokenKID(t, k2Sess.AccessToken); got != rot.NewKID {
			t.Fatalf("k2Sess kid = %q, want %q", got, rot.NewKID)
		}

		time.Sleep(cooldown + 30*time.Millisecond)
		proxy.setOutageStatus(0)
		if st, code, _ := httpBearerGet(t, downstream.server.URL+"/protected", sess.AccessToken); st != http.StatusUnauthorized || code != "AUTH_UNKNOWN_KID" {
			t.Fatalf("K1 after JWKS recovery = (%d, %q), want (401, AUTH_UNKNOWN_KID)", st, code)
		}
		if st, _, body := httpBearerGet(t, downstream.server.URL+"/protected", k2Sess.AccessToken); st != http.StatusOK {
			t.Fatalf("K2 after JWKS recovery: status=%d body=%s", st, body)
		}

		// Also verify a connection-refused outage (replica shut down) behaves identically.
		unreachableProxy := newJWKSProxy(t, rep.server.URL)
		downstreamUnreachable := newDownstreamVerifier(t, unreachableProxy.url(), maxTTL, cooldown)
		if st, _, body := httpBearerGet(t, downstreamUnreachable.server.URL+"/protected", k2Sess.AccessToken); st != http.StatusOK {
			t.Fatalf("warm downstreamUnreachable: status=%d body=%s", st, body)
		}
		unreachableProxy.server.Close()
		time.Sleep(maxTTL + 30*time.Millisecond)
		if st, _, body := httpBearerGet(t, downstreamUnreachable.server.URL+"/protected", k2Sess.AccessToken); st != http.StatusOK {
			t.Fatalf("stale fallback on connection refused: status=%d body=%s", st, body)
		}
		if st, code, body := httpBearerGet(t, downstreamUnreachable.server.URL+"/protected", mintTokenWithKID(t, "unknown-conn-refused")); st != http.StatusInternalServerError || code != "AUTH_KEY_FETCH_FAILED" {
			t.Fatalf("unknown kid on connection refused = (%d, %q) body=%s, want (500, AUTH_KEY_FETCH_FAILED)", st, code, body)
		}
	})

	t.Run("operational output contains no private keys, JWTs, or refresh tokens", func(t *testing.T) {
		resetRotationTables(t, pool)
		var opLogBuf syncBuffer
		logger := slog.New(slog.NewTextHandler(&opLogBuf, nil))
		seedRotationUser(t, pool, "secrets@example.com", "secretsuser", "correct-password-1")

		// Compile the real user-service CLI binary into a temp dir.
		binPath := filepath.Join(t.TempDir(), "user-service")
		buildCmd := exec.Command("go", "build", "-o", binPath, ".")
		buildCmd.Dir = filepath.Join("..", "..")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("build user-service CLI: %v\n%s", err, out)
		}

		cliWorkDir := t.TempDir()
		runCLI := func(args ...string) (string, error) {
			cmd := exec.Command(binPath, args...)
			cmd.Dir = cliWorkDir
			cmd.Env = append(os.Environ(), "DATABASE_URL="+pool.Config().ConnString())
			out, err := cmd.CombinedOutput()
			return string(out), err
		}

		rep := newUserServiceReplica(t, pool, logger, 0, 0, false)
		sess1 := httpLogin(t, rep.server.URL, "secrets@example.com", "correct-password-1")
		k1 := tokenKID(t, sess1.AccessToken)

		var secrets []string
		addPrivateKeySecrets := func(pemBytes []byte) {
			if len(pemBytes) == 0 {
				return
			}
			pemStr := strings.TrimSpace(string(pemBytes))
			secrets = append(secrets, pemStr)
			for _, line := range strings.Split(pemStr, "\n") {
				line = strings.TrimSpace(line)
				if line != "" && !strings.HasPrefix(line, "-----") {
					secrets = append(secrets, line)
				}
			}
			priv, _, err := auth.LoadPrivatePublicKeyPair(pemBytes)
			if err == nil {
				secrets = append(secrets,
					base64.StdEncoding.EncodeToString(priv),
					base64.RawURLEncoding.EncodeToString(priv),
					hex.EncodeToString(priv),
					base64.StdEncoding.EncodeToString(priv.Seed()),
					base64.RawURLEncoding.EncodeToString(priv.Seed()),
					hex.EncodeToString(priv.Seed()),
				)
			}
		}

		// Snapshot K1 private key before rotation wipes it.
		k1Row, err := db.GetActiveSigningKey(t.Context())
		if err != nil {
			t.Fatalf("get K1 row: %v", err)
		}
		addPrivateKeySecrets(k1Row.PrivateKey)
		secrets = append(secrets, sess1.AccessToken, sess1.RefreshToken)

		var cliOutputs []string
		out, err := runCLI("keys", "status")
		if err != nil {
			t.Fatalf("cli keys status: %v\n%s", err, out)
		}
		cliOutputs = append(cliOutputs, out)

		out, err = runCLI("keys", "rotate", "--overlap", "30m")
		if err != nil {
			t.Fatalf("cli keys rotate: %v\n%s", err, out)
		}
		cliOutputs = append(cliOutputs, out)

		// Snapshot K2 private key.
		k2Row, err := db.GetActiveSigningKey(t.Context())
		if err != nil {
			t.Fatalf("get K2 row: %v", err)
		}
		addPrivateKeySecrets(k2Row.PrivateKey)

		// Exercise CLI error paths.
		errOut, err := runCLI("keys", "rotate", "--overlap", "5m")
		if err == nil {
			t.Fatalf("expected rotate --overlap 5m error, got output: %s", errOut)
		}
		cliOutputs = append(cliOutputs, errOut)

		errOut, err = runCLI("keys", "revoke", "--kid", "does-not-exist")
		if err == nil {
			t.Fatalf("expected revoke nonexistent error, got output: %s", errOut)
		}
		cliOutputs = append(cliOutputs, errOut)

		out, err = runCLI("keys", "revoke", "--kid", k1)
		if err != nil {
			t.Fatalf("cli keys revoke --kid: %v\n%s", err, out)
		}
		cliOutputs = append(cliOutputs, out)

		out, err = runCLI("keys", "revoke", "--active")
		if err != nil {
			t.Fatalf("cli keys revoke --active: %v\n%s", err, out)
		}
		cliOutputs = append(cliOutputs, out)

		// Snapshot K3 private key.
		k3Row, err := db.GetActiveSigningKey(t.Context())
		if err != nil {
			t.Fatalf("get K3 row: %v", err)
		}
		addPrivateKeySecrets(k3Row.PrivateKey)

		// Force a DB error log and HTTP error responses (4xx + 5xx).
		rep.store.setError(errors.New("simulated outage for log check"))
		if err := rep.keyring.Reload(t.Context()); err == nil {
			t.Fatal("expected Reload error during simulated outage")
		}
		st500, code500, err500Body := httpBearerGet(t, rep.server.URL+"/users/me", mintTokenWithKID(t, "unknown-500"))
		if st500 != http.StatusInternalServerError || code500 != "AUTH_KEY_FETCH_FAILED" {
			t.Fatalf("expected 500 AUTH_KEY_FETCH_FAILED, got (%d, %q) body=%s", st500, code500, err500Body)
		}
		rep.store.setError(nil)
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("reload after outage: %v", err)
		}

		// Capture refreshed tokens and verify they are also absent from operational output.
		st, refreshed, raw := httpRefresh(t, rep.server.URL, sess1.RefreshToken)
		if st != http.StatusOK {
			t.Fatalf("refresh: status=%d body=%s", st, raw)
		}
		secrets = append(secrets, refreshed.AccessToken, refreshed.RefreshToken)

		_, _, jwksRaw := fetchJWKSDoc(t, rep.server.URL)
		if strings.Contains(jwksRaw, `"d"`) {
			t.Fatalf("JWKS response contains private parameter \"d\": %s", jwksRaw)
		}

		stMissingHdr, codeMissingHdr, errMissingHdr := httpBearerGet(t, rep.server.URL+"/users/me", "")
		stMissingKID, codeMissingKID, errMissingKID := httpBearerGet(t, rep.server.URL+"/users/me", mintTokenWithoutKID(t))
		stUnknownKID, codeUnknownKID, errUnknownKID := httpBearerGet(t, rep.server.URL+"/users/me", mintTokenWithKID(t, "unknown-401"))
		stInvalidTok, codeInvalidTok, errInvalidTok := httpBearerGet(t, rep.server.URL+"/users/me", sess1.AccessToken) // revoked K1
		if stMissingHdr != http.StatusUnauthorized || codeMissingHdr != "AUTH_MISSING_HEADER" {
			t.Fatalf("missing header = (%d, %q), want (401, AUTH_MISSING_HEADER)", stMissingHdr, codeMissingHdr)
		}
		if stMissingKID != http.StatusUnauthorized || codeMissingKID != "AUTH_MISSING_KID" {
			t.Fatalf("missing kid = (%d, %q), want (401, AUTH_MISSING_KID)", stMissingKID, codeMissingKID)
		}
		if stUnknownKID != http.StatusUnauthorized || codeUnknownKID != "AUTH_UNKNOWN_KID" {
			t.Fatalf("unknown kid = (%d, %q), want (401, AUTH_UNKNOWN_KID)", stUnknownKID, codeUnknownKID)
		}
		if stInvalidTok != http.StatusUnauthorized || codeInvalidTok != "AUTH_UNKNOWN_KID" {
			t.Fatalf("revoked token = (%d, %q), want (401, AUTH_UNKNOWN_KID)", stInvalidTok, codeInvalidTok)
		}

		outputs := map[string]string{
			"user-service slog":     opLogBuf.String(),
			"global slog":           globalLogBuf.String(),
			"cli output":            strings.Join(cliOutputs, "\n"),
			"jwks response":         jwksRaw,
			"http 401 missing hdr":  errMissingHdr,
			"http 401 missing kid":  errMissingKID,
			"http 401 unknown kid":  errUnknownKID,
			"http 401 revoked tok":  errInvalidTok,
			"http 500 fetch failed": err500Body,
		}

		forbiddenMarkers := append([]string{"PRIVATE KEY", "BEGIN PRIVATE"}, secrets...)
		for name, text := range outputs {
			for _, secret := range forbiddenMarkers {
				if secret != "" && strings.Contains(text, secret) {
					t.Fatalf("operational output %q leaked secret material (len=%d)", name, len(secret))
				}
			}
		}
	})
}
