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
	"fmt"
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

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/account"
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

func (b *syncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *syncBuffer) StringSince(offset int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	if offset >= len(s) {
		return ""
	}
	return s[offset:]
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

type replicaConfig struct {
	logger             *slog.Logger
	reloadInterval     time.Duration
	minRefreshInterval time.Duration
}

type userServiceReplica struct {
	server     *httptest.Server
	keyring    *keys.Keyring
	store      *controllableKeyringStore
	cancel     context.CancelFunc
	reloadDone chan struct{}
	closeOnce  sync.Once
}

func newUserServiceReplica(t *testing.T, pool *pgxpool.Pool, cfg replicaConfig) *userServiceReplica {
	t.Helper()
	ctx := t.Context()
	db := database.New(pool)

	if _, err := keys.BootstrapActiveKey(ctx, db); err != nil {
		t.Fatalf("bootstrap active key: %v", err)
	}

	ctrlStore := &controllableKeyringStore{inner: db}
	keyring := keys.NewKeyring(ctrlStore, cfg.logger)
	keyring.SetReloadInterval(cfg.reloadInterval)
	keyring.SetMinRefreshInterval(cfg.minRefreshInterval)
	if err := keyring.Reload(ctx); err != nil {
		t.Fatalf("initial keyring reload: %v", err)
	}

	reloadCtx, reloadCancel := context.WithCancel(ctx)
	reloadDone := make(chan struct{})
	if cfg.reloadInterval > 0 {
		go func() {
			defer close(reloadDone)
			keyring.StartPeriodicReload(reloadCtx)
		}()
	} else {
		close(reloadDone)
	}

	mux := http.NewServeMux()
	tokenIssuer := handler.NewTokenIssuer(keyring, db)
	sessionMgr := usersession.NewManager(pool, func(tx pgx.Tx) usersession.Store { return database.New(tx) })
	handler.NewSessionHandler(sessionMgr, tokenIssuer, cfg.logger).RegisterRoutes(mux)
	handler.NewJWKSHandler(keyring, cfg.logger).RegisterRoutes(mux)

	accountMgr := account.NewManager(db, pool, func(tx pgx.Tx) account.Store { return database.New(tx) })
	authHandshake := sharedhttp.NewAuthHandshake(keyring)
	handler.NewMeHandler(accountMgr, sessionMgr, authHandshake, cfg.logger).RegisterMeRoutes(mux)

	srv := httptest.NewServer(sharedhttp.RequestIDMiddleware(mux))
	r := &userServiceReplica{
		server:     srv,
		keyring:    keyring,
		store:      ctrlStore,
		cancel:     reloadCancel,
		reloadDone: reloadDone,
	}
	t.Cleanup(r.close)
	return r
}

func (r *userServiceReplica) close() {
	r.closeOnce.Do(func() {
		r.cancel()
		<-r.reloadDone
		r.server.Close()
	})
}

type jwksProxy struct {
	server *httptest.Server
	hits   atomic.Int64
	target string
	mu     sync.RWMutex
	status int
}

func newJWKSProxy(t *testing.T, targetBaseURL string) *jwksProxy {
	t.Helper()
	p := &jwksProxy{target: targetBaseURL}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.hits.Add(1)
		p.mu.RLock()
		status := p.status
		p.mu.RUnlock()

		if status != 0 {
			http.Error(w, "jwks outage", status)
			return
		}

		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, p.target+"/.well-known/jwks.json", nil)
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

func assertKeyRowState(t *testing.T, pool *pgxpool.Pool, kid, wantStatus string) {
	t.Helper()
	var gotStatus string
	var priv []byte
	if err := pool.QueryRow(t.Context(), `SELECT status, private_key FROM jwt_keys WHERE kid = $1`, kid).Scan(&gotStatus, &priv); err != nil {
		t.Fatalf("query key %s: %v", kid, err)
	}
	if gotStatus != wantStatus || priv != nil {
		t.Fatalf("key %s = (status=%q, privLen=%d), want (%q, 0)", kid, gotStatus, len(priv), wantStatus)
	}
}

type loginResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

func doLogin(ctx context.Context, baseURL, email, password string) (int, loginResp, string, error) {
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/auth/login", bytes.NewReader(body))
	if err != nil {
		return 0, loginResp{}, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, loginResp{}, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out loginResp
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			return resp.StatusCode, loginResp{}, string(raw), err
		}
	}
	return resp.StatusCode, out, string(raw), nil
}

func httpLogin(t *testing.T, baseURL, email, password string) loginResp {
	t.Helper()
	status, out, raw, err := doLogin(t.Context(), baseURL, email, password)
	if err != nil {
		t.Fatalf("POST /auth/login: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("POST /auth/login status = %d, body = %s", status, raw)
	}
	return out
}

func httpRefresh(t *testing.T, baseURL, refreshToken string) (int, loginResp, string, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"refresh_token": refreshToken})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/auth/refresh", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new refresh request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /auth/refresh: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out loginResp
	var errCode string
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode refresh response: %v", err)
		}
	} else {
		var er sharedhttp.ErrorResponse
		if json.Unmarshal(raw, &er) == nil {
			errCode = er.Error.Code
		}
	}
	return resp.StatusCode, out, errCode, string(raw)
}

func doBearerGet(ctx context.Context, url, token string) (int, string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", "", err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", "", err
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
	return resp.StatusCode, code, string(raw), nil
}

func httpBearerGet(t *testing.T, url, token string) (int, string, string) {
	t.Helper()
	st, code, raw, err := doBearerGet(t.Context(), url, token)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return st, code, raw
}

func requireBearerOK(t *testing.T, url, token, label string) {
	t.Helper()
	if st, _, body := httpBearerGet(t, url, token); st != http.StatusOK {
		t.Fatalf("%s: status=%d body=%s", label, st, body)
	}
}

func requireBearerError(t *testing.T, url, token string, wantStatus int, wantCode, label string) string {
	t.Helper()
	st, code, body := httpBearerGet(t, url, token)
	if st != wantStatus || code != wantCode {
		t.Fatalf("%s = (%d, %q) body=%s, want (%d, %q)", label, st, code, body, wantStatus, wantCode)
	}
	return body
}

func fetchJWKSDoc(t *testing.T, baseURL string) ([]auth.JWK, string, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/.well-known/jwks.json", nil)
	if err != nil {
		t.Fatalf("new JWKS request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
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

func mintTokenWithKID(kid string) (string, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("generate key: %w", err)
	}
	return auth.IssueAccessToken(priv, kid, uuid.New().String(), "flood@example.com", true)
}

func mustMintTokenWithKID(t *testing.T, kid string) string {
	t.Helper()
	tok, err := mintTokenWithKID(kid)
	if err != nil {
		t.Fatalf("mint token: %v", err)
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

func rotateAndReload(t *testing.T, pool *pgxpool.Pool, op *keys.Operator, rep *userServiceReplica) (newKID, prevKID string) {
	t.Helper()
	rot, err := op.Rotate(t.Context(), keys.DefaultOverlap)
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	assertKeyRowState(t, pool, rot.PreviousKID, keys.StatusVerifyOnly)
	if err := rep.keyring.Reload(t.Context()); err != nil {
		t.Fatalf("keyring reload: %v", err)
	}
	return rot.NewKID, rot.PreviousKID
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

	t.Run("overlap across concurrent replicas and cold-cache ForceRefresh", func(t *testing.T) {
		resetRotationTables(t, pool)
		var logBuf syncBuffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))

		seedRotationUser(t, pool, "player@example.com", "player", "correct-password-1")

		// Replica A disables periodic reload so /users/me exercises on-demand miss reload.
		repA := newUserServiceReplica(t, pool, replicaConfig{logger: logger})
		// Replica B enables periodic reload to converge automatically after rotation.
		repB := newUserServiceReplica(t, pool, replicaConfig{logger: logger, reloadInterval: 25 * time.Millisecond})

		proxy := newJWKSProxy(t, repB.server.URL)
		downstream := newDownstreamVerifier(t, proxy.url(), 5*time.Minute, 0)

		k1Sess := httpLogin(t, repA.server.URL, "player@example.com", "correct-password-1")
		k1 := tokenKID(t, k1Sess.AccessToken)

		requireBearerOK(t, downstream.server.URL+"/protected", k1Sess.AccessToken, "warm downstream with T_old")
		jwks, cc, _ := fetchJWKSDoc(t, repB.server.URL)
		if cc != "no-store" {
			t.Fatalf("JWKS Cache-Control = %q, want no-store", cc)
		}
		if kids := jwkKIDs(jwks); len(kids) != 1 || !kids[k1] {
			t.Fatalf("initial JWKS kids = %v, want only {%s}", kids, k1)
		}

		// Sign concurrently across both replicas while rotating K1 -> VERIFY_ONLY, K2 -> ACTIVE.
		const signPerReplica = 6
		var wg sync.WaitGroup
		type signResult struct {
			tok string
			err error
		}
		results := make([]signResult, signPerReplica*2)
		startSign := make(chan struct{})
		for i := 0; i < signPerReplica; i++ {
			for rIdx, baseURL := range []string{repA.server.URL, repB.server.URL} {
				slot := i*2 + rIdx
				wg.Add(1)
				go func(idx int, url string) {
					defer wg.Done()
					<-startSign
					st, sess, raw, err := doLogin(t.Context(), url, "player@example.com", "correct-password-1")
					if err != nil {
						results[idx].err = err
						return
					}
					if st != http.StatusOK {
						results[idx].err = fmt.Errorf("status=%d body=%s", st, raw)
						return
					}
					results[idx].tok = sess.AccessToken
				}(slot, baseURL)
			}
		}
		close(startSign)
		rot, err := op.Rotate(t.Context(), keys.DefaultOverlap)
		if err != nil {
			t.Fatalf("Rotate: %v", err)
		}
		wg.Wait()
		if rot.PreviousKID != k1 {
			t.Fatalf("PreviousKID = %q, want %q", rot.PreviousKID, k1)
		}
		k2 := rot.NewKID
		assertKeyRowState(t, pool, k1, keys.StatusVerifyOnly)

		for i, res := range results {
			if res.err != nil {
				t.Fatalf("concurrent sign %d failed: %v", i, res.err)
			}
			kid := tokenKID(t, res.tok)
			if kid != k1 && kid != k2 {
				t.Fatalf("concurrent sign %d unexpected kid=%q", i, kid)
			}
		}

		// Replica B picks up K2 via periodic reload and publishes both K1 and K2.
		waitForCondition(t, 2*time.Second, "replica B periodic reload picks up K2", func() bool {
			_, activeKID, err := repB.keyring.SigningKey()
			return err == nil && activeKID == k2
		})
		jwks, _, _ = fetchJWKSDoc(t, repB.server.URL)
		if kids := jwkKIDs(jwks); len(kids) != 2 || !kids[k1] || !kids[k2] {
			t.Fatalf("overlap JWKS kids = %v, want {%s, %s}", kids, k1, k2)
		}

		k2Sess := httpLogin(t, repB.server.URL, "player@example.com", "correct-password-1")
		if got := tokenKID(t, k2Sess.AccessToken); got != k2 {
			t.Fatalf("T_new kid = %q, want %q", got, k2)
		}

		hitsBefore := proxy.hits.Load()
		requireBearerOK(t, downstream.server.URL+"/protected", k2Sess.AccessToken, "downstream T_new ForceRefresh")
		if got := proxy.hits.Load() - hitsBefore; got != 1 {
			t.Fatalf("expected exactly 1 JWKS ForceRefresh on T_new, got %d", got)
		}

		// All concurrently signed tokens and T_old verify on downstream during overlap.
		requireBearerOK(t, downstream.server.URL+"/protected", k1Sess.AccessToken, "downstream T_old during overlap")
		for i, res := range results {
			requireBearerOK(t, downstream.server.URL+"/protected", res.tok, fmt.Sprintf("downstream concurrent tok %d", i))
		}

		// user-service Replica A /users/me verifies T_new via Keyring miss-reload AND still verifies T_old.
		repACallsBefore := repA.store.calls.Load()
		requireBearerOK(t, repA.server.URL+"/users/me", k2Sess.AccessToken, "replica A /users/me T_new (miss-reload)")
		if repA.store.calls.Load() <= repACallsBefore {
			t.Fatalf("expected Replica A Keyring DB reload on unknown kid miss")
		}
		requireBearerOK(t, repA.server.URL+"/users/me", k1Sess.AccessToken, "replica A /users/me T_old during overlap")
	})

	t.Run("concurrent random-kid flood bounded by singleflight and cooldown", func(t *testing.T) {
		resetRotationTables(t, pool)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		seedRotationUser(t, pool, "flood@example.com", "flooduser", "correct-password-1")

		// Use generous cooldown so concurrent burst + sequential wave2 reliably finish inside one window even under -race.
		const cooldown = 1 * time.Second
		rep := newUserServiceReplica(t, pool, replicaConfig{logger: logger, minRefreshInterval: cooldown})
		proxy := newJWKSProxy(t, rep.server.URL)
		downstream := newDownstreamVerifier(t, proxy.url(), 5*time.Minute, cooldown)

		validSess := httpLogin(t, rep.server.URL, "flood@example.com", "correct-password-1")
		requireBearerOK(t, downstream.server.URL+"/protected", validSess.AccessToken, "warm downstream")
		time.Sleep(cooldown + 50*time.Millisecond)
		proxy.hits.Store(0)

		const floodCount = 40
		tokens := make([]string, floodCount)
		for i := 0; i < floodCount; i++ {
			tokens[i] = mustMintTokenWithKID(t, "rand-"+uuid.New().String())
		}

		type reqOutcome struct {
			status int
			code   string
			err    error
		}
		outcomes := make([]reqOutcome, floodCount)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < floodCount; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				st, code, _, err := doBearerGet(t.Context(), downstream.server.URL+"/protected", tokens[idx])
				outcomes[idx] = reqOutcome{status: st, code: code, err: err}
			}(i)
		}
		close(start)
		wg.Wait()

		for i, o := range outcomes {
			if o.err != nil {
				t.Fatalf("flood req %d err: %v", i, o.err)
			}
			if o.status != http.StatusUnauthorized || o.code != "AUTH_UNKNOWN_KID" {
				t.Fatalf("flood req %d = (%d, %q), want (401, AUTH_UNKNOWN_KID)", i, o.status, o.code)
			}
		}
		if hits := proxy.hits.Load(); hits != 1 {
			t.Fatalf("JWKS hits during concurrent flood = %d, want 1", hits)
		}

		// Second wave inside cooldown must perform 0 extra fetches.
		for i := 0; i < 10; i++ {
			requireBearerError(t, downstream.server.URL+"/protected", mustMintTokenWithKID(t, "wave2-"+uuid.New().String()),
				http.StatusUnauthorized, "AUTH_UNKNOWN_KID", fmt.Sprintf("wave2 req %d", i))
		}
		if hits := proxy.hits.Load(); hits != 1 {
			t.Fatalf("JWKS hits after wave2 inside cooldown = %d, want 1", hits)
		}

		// Legitimate token continues to succeed without triggering a fetch.
		requireBearerOK(t, downstream.server.URL+"/protected", validSess.AccessToken, "valid token during flood")
		if hits := proxy.hits.Load(); hits != 1 {
			t.Fatalf("JWKS hits after valid token = %d, want 1", hits)
		}

		// After cooldown elapses, the next miss is allowed to fetch again.
		time.Sleep(cooldown + 50*time.Millisecond)
		requireBearerError(t, downstream.server.URL+"/protected", mustMintTokenWithKID(t, "after-cooldown-"+uuid.New().String()),
			http.StatusUnauthorized, "AUTH_UNKNOWN_KID", "post-cooldown miss")
		if hits := proxy.hits.Load(); hits != 2 {
			t.Fatalf("JWKS hits after cooldown elapsed = %d, want 2", hits)
		}

		// user-service /users/me Keyring miss-reload is also bounded by singleflight + cooldown.
		time.Sleep(cooldown + 50*time.Millisecond)
		rep.store.calls.Store(0)
		const krFloodCount = 20
		krTokens := make([]string, krFloodCount)
		for i := 0; i < krFloodCount; i++ {
			krTokens[i] = mustMintTokenWithKID(t, "kr-flood-"+uuid.New().String())
		}
		krOutcomes := make([]reqOutcome, krFloodCount)
		var krWG sync.WaitGroup
		start2 := make(chan struct{})
		for i := 0; i < krFloodCount; i++ {
			krWG.Add(1)
			go func(idx int) {
				defer krWG.Done()
				<-start2
				st, code, _, err := doBearerGet(t.Context(), rep.server.URL+"/users/me", krTokens[idx])
				krOutcomes[idx] = reqOutcome{status: st, code: code, err: err}
			}(i)
		}
		close(start2)
		krWG.Wait()
		for i, o := range krOutcomes {
			if o.err != nil {
				t.Fatalf("keyring flood %d err: %v", i, o.err)
			}
			if o.status != http.StatusUnauthorized || o.code != "AUTH_UNKNOWN_KID" {
				t.Fatalf("keyring flood %d = (%d, %q), want (401, AUTH_UNKNOWN_KID)", i, o.status, o.code)
			}
		}
		if calls := rep.store.calls.Load(); calls != 1 {
			t.Fatalf("Keyring DB reload calls during concurrent flood = %d, want 1", calls)
		}
	})

	t.Run("service restart mid-overlap preserves both K1 and K2", func(t *testing.T) {
		resetRotationTables(t, pool)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		seedRotationUser(t, pool, "restart@example.com", "restartuser", "correct-password-1")

		rep1 := newUserServiceReplica(t, pool, replicaConfig{logger: logger})
		k1Sess := httpLogin(t, rep1.server.URL, "restart@example.com", "correct-password-1")
		k2, _ := rotateAndReload(t, pool, op, rep1)
		k2Sess := httpLogin(t, rep1.server.URL, "restart@example.com", "correct-password-1")

		rep1.close()

		repRestarted := newUserServiceReplica(t, pool, replicaConfig{logger: logger})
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
			requireBearerOK(t, repRestarted.server.URL+"/users/me", tok, "restarted /users/me "+name)
			requireBearerOK(t, downstreamRestarted.server.URL+"/protected", tok, "restarted downstream "+name)
		}
	})

	t.Run("retired key rejected after verify_until expiry and downstream TTL refresh", func(t *testing.T) {
		resetRotationTables(t, pool)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		seedRotationUser(t, pool, "retire@example.com", "retireuser", "correct-password-1")

		const maxTTL = 80 * time.Millisecond
		rep := newUserServiceReplica(t, pool, replicaConfig{logger: logger})
		k1Sess := httpLogin(t, rep.server.URL, "retire@example.com", "correct-password-1")
		k2, k1 := rotateAndReload(t, pool, op, rep)
		k2Sess := httpLogin(t, rep.server.URL, "retire@example.com", "correct-password-1")

		downstream := newDownstreamVerifier(t, rep.server.URL+"/.well-known/jwks.json", maxTTL, 0)
		requireBearerOK(t, downstream.server.URL+"/protected", k1Sess.AccessToken, "warm K1")
		requireBearerOK(t, downstream.server.URL+"/protected", k2Sess.AccessToken, "warm K2")

		// Expire K1's verify_until without running a sweep — ListPublishableKeys excludes it automatically.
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

		time.Sleep(maxTTL + 30*time.Millisecond)
		requireBearerError(t, downstream.server.URL+"/protected", k1Sess.AccessToken, http.StatusUnauthorized, "AUTH_UNKNOWN_KID", "downstream expired K1")
		requireBearerOK(t, downstream.server.URL+"/protected", k2Sess.AccessToken, "downstream active K2")
		requireBearerError(t, rep.server.URL+"/users/me", k1Sess.AccessToken, http.StatusUnauthorized, "AUTH_UNKNOWN_KID", "/users/me expired K1")
		requireBearerOK(t, rep.server.URL+"/users/me", k2Sess.AccessToken, "/users/me active K2")
	})

	t.Run("emergency revocation by kid and --active recovers via POST /auth/refresh", func(t *testing.T) {
		resetRotationTables(t, pool)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		seedRotationUser(t, pool, "revoke@example.com", "revokeuser", "correct-password-1")

		const maxTTL = 80 * time.Millisecond
		rep := newUserServiceReplica(t, pool, replicaConfig{logger: logger})
		k1Sess := httpLogin(t, rep.server.URL, "revoke@example.com", "correct-password-1")
		k2, k1 := rotateAndReload(t, pool, op, rep)
		k2Sess := httpLogin(t, rep.server.URL, "revoke@example.com", "correct-password-1")

		downstream := newDownstreamVerifier(t, rep.server.URL+"/.well-known/jwks.json", maxTTL, 0)
		requireBearerOK(t, downstream.server.URL+"/protected", k1Sess.AccessToken, "warm K1")
		requireBearerOK(t, downstream.server.URL+"/protected", k2Sess.AccessToken, "warm K2")

		// Revoke VERIFY_ONLY K1 by --kid.
		if _, err := op.Revoke(t.Context(), keys.RevokeOptions{KID: k1}); err != nil {
			t.Fatalf("Revoke --kid K1: %v", err)
		}
		assertKeyRowState(t, pool, k1, keys.StatusRevoked)
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("reload after revoke K1: %v", err)
		}
		jwks, _, _ := fetchJWKSDoc(t, rep.server.URL)
		if kids := jwkKIDs(jwks); kids[k1] || !kids[k2] {
			t.Fatalf("JWKS after revoke K1 = %v, want only {%s}", kids, k2)
		}

		time.Sleep(maxTTL + 30*time.Millisecond)
		requireBearerError(t, downstream.server.URL+"/protected", k1Sess.AccessToken, http.StatusUnauthorized, "AUTH_UNKNOWN_KID", "revoked K1 downstream")
		requireBearerError(t, rep.server.URL+"/users/me", k1Sess.AccessToken, http.StatusUnauthorized, "AUTH_UNKNOWN_KID", "revoked K1 /users/me")
		requireBearerOK(t, downstream.server.URL+"/protected", k2Sess.AccessToken, "K2 downstream after K1 revoked")

		st, refreshed1, _, raw := httpRefresh(t, rep.server.URL, k1Sess.RefreshToken)
		if st != http.StatusOK {
			t.Fatalf("refresh after K1 revoke: status=%d body=%s", st, raw)
		}
		if got := tokenKID(t, refreshed1.AccessToken); got != k2 {
			t.Fatalf("refreshed1 kid = %q, want %q", got, k2)
		}
		requireBearerOK(t, downstream.server.URL+"/protected", refreshed1.AccessToken, "downstream refreshed1")

		// Emergency revoke ACTIVE K2 via --active.
		revActive, err := op.Revoke(t.Context(), keys.RevokeOptions{Active: true})
		if err != nil {
			t.Fatalf("Revoke --active: %v", err)
		}
		k3 := revActive.ReplacementKID
		if revActive.RevokedKID != k2 || k3 == "" {
			t.Fatalf("unexpected revoke --active result: %+v", revActive)
		}
		assertKeyRowState(t, pool, k2, keys.StatusRevoked)
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("reload after revoke --active: %v", err)
		}
		jwks, _, _ = fetchJWKSDoc(t, rep.server.URL)
		if kids := jwkKIDs(jwks); kids[k1] || kids[k2] || !kids[k3] {
			t.Fatalf("JWKS after revoke --active = %v, want only {%s}", kids, k3)
		}

		time.Sleep(maxTTL + 30*time.Millisecond)
		requireBearerError(t, downstream.server.URL+"/protected", k2Sess.AccessToken, http.StatusUnauthorized, "AUTH_UNKNOWN_KID", "revoked K2 downstream")
		requireBearerError(t, rep.server.URL+"/users/me", k2Sess.AccessToken, http.StatusUnauthorized, "AUTH_UNKNOWN_KID", "revoked K2 /users/me")

		st, refreshed2, _, raw := httpRefresh(t, rep.server.URL, k2Sess.RefreshToken)
		if st != http.StatusOK {
			t.Fatalf("refresh after K2 revoke: status=%d body=%s", st, raw)
		}
		if got := tokenKID(t, refreshed2.AccessToken); got != k3 {
			t.Fatalf("refreshed2 kid = %q, want %q", got, k3)
		}
		requireBearerOK(t, downstream.server.URL+"/protected", refreshed2.AccessToken, "downstream refreshed2")
		requireBearerOK(t, rep.server.URL+"/users/me", refreshed2.AccessToken, "/users/me refreshed2")
	})

	t.Run("key-source outages preserve stale known keys and fail unknown kids", func(t *testing.T) {
		resetRotationTables(t, pool)
		var logBuf syncBuffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		seedRotationUser(t, pool, "outage@example.com", "outageuser", "correct-password-1")

		// Keep maxTTL > cooldown (matching ADR-0020's 5m > 10s ratio) with generous margins against flake.
		const maxTTL = 600 * time.Millisecond
		const cooldown = 500 * time.Millisecond
		rep := newUserServiceReplica(t, pool, replicaConfig{logger: logger, minRefreshInterval: cooldown})
		sess := httpLogin(t, rep.server.URL, "outage@example.com", "correct-password-1")
		k1 := tokenKID(t, sess.AccessToken)

		// (a) Transient user_db reload outage with non-zero cooldown preserves last-known-good
		// signing & verification keys and returns 500 AUTH_KEY_FETCH_FAILED for unknown kids
		// both on initial miss and inside the cooldown window.
		rep.store.setError(errors.New("simulated user_db outage"))
		if err := rep.keyring.Reload(t.Context()); err == nil {
			t.Fatal("expected Keyring.Reload error during user_db outage")
		}
		if !strings.Contains(logBuf.String(), "keeping last-known-good keyring") {
			t.Fatalf("expected stale-keyring error log, got: %s", logBuf.String())
		}
		// Existing key still signs new tokens via POST /auth/login and verifies on /users/me.
		outageSess := httpLogin(t, rep.server.URL, "outage@example.com", "correct-password-1")
		if got := tokenKID(t, outageSess.AccessToken); got != k1 {
			t.Fatalf("outage login kid = %q, want %q", got, k1)
		}
		requireBearerOK(t, rep.server.URL+"/users/me", outageSess.AccessToken, "/users/me during DB outage")
		jwks, _, _ := fetchJWKSDoc(t, rep.server.URL)
		if !jwkKIDs(jwks)[k1] {
			t.Fatalf("JWKS during DB outage lost K1: %v", jwks)
		}

		// Wait past cooldown so first unknown kid triggers a real failing Reload; second stays inside cooldown.
		time.Sleep(cooldown + 50*time.Millisecond)
		rep.store.calls.Store(0)
		requireBearerError(t, rep.server.URL+"/users/me", mustMintTokenWithKID(t, "unknown-db-1"),
			http.StatusInternalServerError, "AUTH_KEY_FETCH_FAILED", "/users/me unknown kid during DB outage")
		requireBearerError(t, rep.server.URL+"/users/me", mustMintTokenWithKID(t, "unknown-db-2"),
			http.StatusInternalServerError, "AUTH_KEY_FETCH_FAILED", "/users/me unknown kid inside DB outage cooldown")
		if calls := rep.store.calls.Load(); calls != 1 {
			t.Fatalf("Keyring DB calls during outage cooldown = %d, want 1", calls)
		}

		rep.store.setError(nil)
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("Keyring.Reload recovery failed: %v", err)
		}
		// After recovery clears lastReloadErr, unknown kid returns 401 AUTH_UNKNOWN_KID again.
		time.Sleep(cooldown + 50*time.Millisecond)
		requireBearerError(t, rep.server.URL+"/users/me", mustMintTokenWithKID(t, "unknown-after-db-recovery"),
			http.StatusUnauthorized, "AUTH_UNKNOWN_KID", "/users/me unknown kid after DB recovery")

		// (b) Sustained JWKS outage (HTTP 503) after maxCacheTTL expiry serves stale known keys
		// with cooldown-bounded retries and returns 500 AUTH_KEY_FETCH_FAILED for unknown kids.
		proxy := newJWKSProxy(t, rep.server.URL)
		downstream := newDownstreamVerifier(t, proxy.url(), maxTTL, cooldown)
		requireBearerOK(t, downstream.server.URL+"/protected", sess.AccessToken, "warm downstream")
		proxy.setOutageStatus(http.StatusServiceUnavailable)
		proxy.hits.Store(0)
		logBefore := globalLogBuf.Len()

		time.Sleep(maxTTL + 50*time.Millisecond)
		requireBearerOK(t, downstream.server.URL+"/protected", sess.AccessToken, "downstream stale fallback on 503 outage")
		if hits := proxy.hits.Load(); hits != 1 {
			t.Fatalf("proxy hits on first outage retry = %d, want 1", hits)
		}
		if !strings.Contains(globalLogBuf.StringSince(logBefore), "serving stale cached key") {
			t.Fatalf("expected stale-key warning log from SimpleJWKSCache, got: %s", globalLogBuf.StringSince(logBefore))
		}

		// Inside cooldown: known key served without retry; unknown kid returns 500 AUTH_KEY_FETCH_FAILED.
		requireBearerOK(t, downstream.server.URL+"/protected", sess.AccessToken, "downstream stale fallback during cooldown")
		requireBearerError(t, downstream.server.URL+"/protected", mustMintTokenWithKID(t, "unknown-jwks-outage-1"),
			http.StatusInternalServerError, "AUTH_KEY_FETCH_FAILED", "unknown kid during JWKS outage")
		if hits := proxy.hits.Load(); hits != 1 {
			t.Fatalf("proxy hits inside outage cooldown = %d, want 1", hits)
		}

		// Sustained outage: after cooldown elapses, retry count advances to 2 and still serves stale / fails unknown.
		time.Sleep(cooldown + 50*time.Millisecond)
		requireBearerOK(t, downstream.server.URL+"/protected", sess.AccessToken, "downstream stale fallback on sustained outage retry")
		if hits := proxy.hits.Load(); hits != 2 {
			t.Fatalf("proxy hits on sustained outage retry = %d, want 2", hits)
		}
		requireBearerError(t, downstream.server.URL+"/protected", mustMintTokenWithKID(t, "unknown-jwks-outage-2"),
			http.StatusInternalServerError, "AUTH_KEY_FETCH_FAILED", "unknown kid during sustained JWKS outage")

		// Rotate, revoke K1, and recover JWKS; after cooldown expires, K1 is dropped and K2 verifies.
		k2, _ := rotateAndReload(t, pool, op, rep)
		if _, err := op.Revoke(t.Context(), keys.RevokeOptions{KID: k1}); err != nil {
			t.Fatalf("Revoke K1: %v", err)
		}
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("reload after recovery revoke: %v", err)
		}
		k2Sess := httpLogin(t, rep.server.URL, "outage@example.com", "correct-password-1")
		if got := tokenKID(t, k2Sess.AccessToken); got != k2 {
			t.Fatalf("k2Sess kid = %q, want %q", got, k2)
		}

		time.Sleep(cooldown + 50*time.Millisecond)
		proxy.setOutageStatus(0)
		requireBearerError(t, downstream.server.URL+"/protected", sess.AccessToken, http.StatusUnauthorized, "AUTH_UNKNOWN_KID", "K1 after JWKS recovery")
		requireBearerOK(t, downstream.server.URL+"/protected", k2Sess.AccessToken, "K2 after JWKS recovery")

		// Also verify a connection-refused outage behaves identically.
		unreachableProxy := newJWKSProxy(t, rep.server.URL)
		downstreamUnreachable := newDownstreamVerifier(t, unreachableProxy.url(), maxTTL, cooldown)
		requireBearerOK(t, downstreamUnreachable.server.URL+"/protected", k2Sess.AccessToken, "warm downstreamUnreachable")
		unreachableProxy.server.Close()
		time.Sleep(maxTTL + 50*time.Millisecond)
		requireBearerOK(t, downstreamUnreachable.server.URL+"/protected", k2Sess.AccessToken, "stale fallback on connection refused")
		requireBearerError(t, downstreamUnreachable.server.URL+"/protected", mustMintTokenWithKID(t, "unknown-conn-refused"),
			http.StatusInternalServerError, "AUTH_KEY_FETCH_FAILED", "unknown kid on connection refused")
	})

	t.Run("operational output contains no private keys, JWTs, or refresh tokens", func(t *testing.T) {
		resetRotationTables(t, pool)
		var opLogBuf syncBuffer
		logger := slog.New(slog.NewTextHandler(&opLogBuf, nil))
		globalLogStart := globalLogBuf.Len()
		seedRotationUser(t, pool, "secrets@example.com", "secretsuser", "correct-password-1")

		// Compile the real user-service CLI binary into a temp dir.
		binPath := filepath.Join(t.TempDir(), "user-service")
		buildCmd := exec.CommandContext(t.Context(), "go", "build", "-o", binPath, ".")
		buildCmd.Dir = filepath.Join("..", "..")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("build user-service CLI: %v\n%s", err, out)
		}

		cliWorkDir := t.TempDir()
		runCLI := func(args ...string) (string, error) {
			cmd := exec.CommandContext(t.Context(), binPath, args...)
			cmd.Dir = cliWorkDir
			cmd.Env = append(os.Environ(), "DATABASE_URL="+pool.Config().ConnString())
			out, err := cmd.CombinedOutput()
			return string(out), err
		}

		rep := newUserServiceReplica(t, pool, replicaConfig{logger: logger})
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

		k1Row, err := db.GetActiveSigningKey(t.Context())
		if err != nil {
			t.Fatalf("get K1 row: %v", err)
		}
		addPrivateKeySecrets(k1Row.PrivateKey)
		secrets = append(secrets, sess1.AccessToken, sess1.RefreshToken)

		var cliOutputs []string
		out, err := runCLI("keys", "status")
		if err != nil {
			t.Fatalf("cli keys status (initial): %v\n%s", err, out)
		}
		cliOutputs = append(cliOutputs, out)

		out, err = runCLI("keys", "rotate", "--overlap", "30m")
		if err != nil {
			t.Fatalf("cli keys rotate: %v\n%s", err, out)
		}
		cliOutputs = append(cliOutputs, out)

		k2Row, err := db.GetActiveSigningKey(t.Context())
		if err != nil {
			t.Fatalf("get K2 row: %v", err)
		}
		addPrivateKeySecrets(k2Row.PrivateKey)

		// Capture keys status with both ACTIVE and VERIFY_ONLY rows present.
		out, err = runCLI("keys", "status")
		if err != nil {
			t.Fatalf("cli keys status (overlap): %v\n%s", err, out)
		}
		cliOutputs = append(cliOutputs, out)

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

		k3Row, err := db.GetActiveSigningKey(t.Context())
		if err != nil {
			t.Fatalf("get K3 row: %v", err)
		}
		addPrivateKeySecrets(k3Row.PrivateKey)

		// Capture keys status with ACTIVE and REVOKED rows present.
		out, err = runCLI("keys", "status")
		if err != nil {
			t.Fatalf("cli keys status (post-revoke): %v\n%s", err, out)
		}
		cliOutputs = append(cliOutputs, out)

		// Prepare invalid/probe tokens and include every one in secrets before sending them.
		tok500 := mustMintTokenWithKID(t, "unknown-500")
		tokMissingKID := mintTokenWithoutKID(t)
		tokUnknownKID := mustMintTokenWithKID(t, "unknown-401")
		badRefreshToken := "invalid-refresh-secret-token-" + uuid.New().String()
		secrets = append(secrets, tok500, tokMissingKID, tokUnknownKID, badRefreshToken)

		// Reload keyring so refresh signs with the new ACTIVE K3 key (not revoked K1).
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("reload keyring: %v", err)
		}

		// Refresh to get K3 tokens, then record them before exercising failing paths and stale-cache warning logs.
		st, refreshed, _, raw := httpRefresh(t, rep.server.URL, sess1.RefreshToken)
		if st != http.StatusOK {
			t.Fatalf("refresh: status=%d body=%s", st, raw)
		}
		secrets = append(secrets, refreshed.AccessToken, refreshed.RefreshToken)

		// Trigger SimpleJWKSCache stale-key warning log with subtest 7's active token.
		proxy := newJWKSProxy(t, rep.server.URL)
		downstream := newDownstreamVerifier(t, proxy.url(), 100*time.Millisecond, 50*time.Millisecond)
		requireBearerOK(t, downstream.server.URL+"/protected", refreshed.AccessToken, "warm downstream for log check")
		proxy.setOutageStatus(http.StatusServiceUnavailable)
		time.Sleep(130 * time.Millisecond)
		requireBearerOK(t, downstream.server.URL+"/protected", refreshed.AccessToken, "stale fallback warn log check")

		// Force DB error log and HTTP 500 AUTH_KEY_FETCH_FAILED.
		rep.store.setError(errors.New("simulated outage for log check"))
		if err := rep.keyring.Reload(t.Context()); err == nil {
			t.Fatal("expected Reload error during simulated outage")
		}
		err500Body := requireBearerError(t, rep.server.URL+"/users/me", tok500, http.StatusInternalServerError, "AUTH_KEY_FETCH_FAILED", "500 fetch failed")
		rep.store.setError(nil)
		if err := rep.keyring.Reload(t.Context()); err != nil {
			t.Fatalf("reload after outage: %v", err)
		}

		// Trigger POST /auth/refresh 401 AUTH_INVALID_TOKEN (invalid token and reused/rotated token).
		refSt1, _, refCode1, refErr1 := httpRefresh(t, rep.server.URL, badRefreshToken)
		if refSt1 != http.StatusUnauthorized || refCode1 != "AUTH_INVALID_TOKEN" {
			t.Fatalf("invalid refresh = (%d, %q), want (401, AUTH_INVALID_TOKEN)", refSt1, refCode1)
		}
		refSt2, _, refCode2, refErr2 := httpRefresh(t, rep.server.URL, sess1.RefreshToken)
		if refSt2 != http.StatusUnauthorized || refCode2 != "AUTH_INVALID_TOKEN" {
			t.Fatalf("reused refresh = (%d, %q), want (401, AUTH_INVALID_TOKEN)", refSt2, refCode2)
		}

		// Trigger malformed and bad-signature JWT 401 AUTH_INVALID_TOKEN on /users/me.
		badSigTokMalformed := "not.a.jwt-" + uuid.New().String()
		secrets = append(secrets, badSigTokMalformed)
		errMalformed := requireBearerError(t, rep.server.URL+"/users/me", badSigTokMalformed, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "malformed JWT")
		// Sign a tampered copy using the current ACTIVE kid so signature verification fails (not unknown kid).
		activeK3Tok := refreshed.AccessToken
		tamperedSigTok := activeK3Tok[:len(activeK3Tok)-2] + "XX"
		if tamperedSigTok == activeK3Tok {
			tamperedSigTok = activeK3Tok[:len(activeK3Tok)-2] + "YY"
		}
		secrets = append(secrets, tamperedSigTok)
		errBadSig := requireBearerError(t, rep.server.URL+"/users/me", tamperedSigTok, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "bad signature JWT")

		_, _, jwksRaw := fetchJWKSDoc(t, rep.server.URL)
		if strings.Contains(jwksRaw, `"d"`) {
			t.Fatalf("JWKS response contains private parameter \"d\": %s", jwksRaw)
		}

		errMissingHdr := requireBearerError(t, rep.server.URL+"/users/me", "", http.StatusUnauthorized, "AUTH_MISSING_HEADER", "missing header")
		errMissingKID := requireBearerError(t, rep.server.URL+"/users/me", tokMissingKID, http.StatusUnauthorized, "AUTH_MISSING_KID", "missing kid")
		errUnknownKID := requireBearerError(t, rep.server.URL+"/users/me", tokUnknownKID, http.StatusUnauthorized, "AUTH_UNKNOWN_KID", "unknown kid")
		errInvalidTok := requireBearerError(t, rep.server.URL+"/users/me", sess1.AccessToken, http.StatusUnauthorized, "AUTH_UNKNOWN_KID", "revoked token")

		outputs := map[string]string{
			"user-service slog":     opLogBuf.String(),
			"global slog":           globalLogBuf.StringSince(globalLogStart),
			"cli output":            strings.Join(cliOutputs, "\n"),
			"jwks response":         jwksRaw,
			"http 401 missing hdr":  errMissingHdr,
			"http 401 missing kid":  errMissingKID,
			"http 401 unknown kid":  errUnknownKID,
			"http 401 revoked tok":  errInvalidTok,
			"http 401 malformed":    errMalformed,
			"http 401 bad sig":      errBadSig,
			"http 401 bad refresh":  refErr1,
			"http 401 reuse refr":   refErr2,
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
