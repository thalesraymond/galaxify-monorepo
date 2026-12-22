package keys

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
)

type mockBootstrapStore struct {
	getActive    func(ctx context.Context) (database.JwtKey, error)
	insertIfNone func(ctx context.Context, arg database.InsertActiveSigningKeyIfNoneParams) (database.JwtKey, error)
}

func (m *mockBootstrapStore) GetActiveSigningKey(ctx context.Context) (database.JwtKey, error) {
	return m.getActive(ctx)
}

func (m *mockBootstrapStore) InsertActiveSigningKeyIfNone(ctx context.Context, arg database.InsertActiveSigningKeyIfNoneParams) (database.JwtKey, error) {
	return m.insertIfNone(ctx, arg)
}

type mockKeyringStore struct {
	listPublishable func(ctx context.Context) ([]database.JwtKey, error)
}

func (m *mockKeyringStore) ListPublishableKeys(ctx context.Context) ([]database.JwtKey, error) {
	return m.listPublishable(ctx)
}

func makeDBKey(t *testing.T, kid, status string, verifyUntil *time.Time) database.JwtKey {
	t.Helper()
	privPEM, pubPEM, err := auth.GeneratePrivatePublicKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	var priv []byte
	if status == StatusActive {
		priv = privPEM
	}
	var vu pgtype.Timestamptz
	if verifyUntil != nil {
		vu = pgtype.Timestamptz{Time: *verifyUntil, Valid: true}
	}
	return database.JwtKey{
		Kid:         kid,
		PrivateKey:  priv,
		PublicKey:   pubPEM,
		Status:      status,
		VerifyUntil: vu,
		CreatedAt:   pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
		UpdatedAt:   pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
	}
}

func TestBootstrapActiveKey(t *testing.T) {
	t.Parallel()

	t.Run("returns existing active key", func(t *testing.T) {
		t.Parallel()
		existing := makeDBKey(t, "existing-kid", StatusActive, nil)
		store := &mockBootstrapStore{
			getActive: func(ctx context.Context) (database.JwtKey, error) { return existing, nil },
		}
		got, err := BootstrapActiveKey(context.Background(), store)
		if err != nil {
			t.Fatalf("BootstrapActiveKey error = %v", err)
		}
		if got.Kid != "existing-kid" {
			t.Errorf("kid = %q, want existing-kid", got.Kid)
		}
	})

	t.Run("converges on winner when insert hits partial unique conflict", func(t *testing.T) {
		t.Parallel()
		winner := makeDBKey(t, "winner-kid", StatusActive, nil)
		calls := 0
		store := &mockBootstrapStore{
			getActive: func(ctx context.Context) (database.JwtKey, error) {
				calls++
				if calls == 1 {
					return database.JwtKey{}, pgx.ErrNoRows
				}
				return winner, nil
			},
			insertIfNone: func(ctx context.Context, arg database.InsertActiveSigningKeyIfNoneParams) (database.JwtKey, error) {
				return database.JwtKey{}, pgx.ErrNoRows
			},
		}

		got, err := BootstrapActiveKey(context.Background(), store)
		if err != nil {
			t.Fatalf("BootstrapActiveKey error = %v", err)
		}
		if got.Kid != "winner-kid" {
			t.Errorf("kid = %q, want winner-kid", got.Kid)
		}
		if calls != 2 {
			t.Errorf("getActive calls = %d, want 2", calls)
		}
	})
}

func TestValidateOverlap(t *testing.T) {
	t.Parallel()

	for _, invalid := range []time.Duration{0, -time.Minute, 14 * time.Minute, auth.AccessTokenLifetime} {
		if err := ValidateOverlap(invalid); err == nil {
			t.Errorf("ValidateOverlap(%v) = nil, want error", invalid)
		}
	}
	for _, valid := range []time.Duration{auth.AccessTokenLifetime + time.Second, DefaultOverlap} {
		if err := ValidateOverlap(valid); err != nil {
			t.Errorf("ValidateOverlap(%v) = %v, want nil", valid, err)
		}
	}
}

func TestKeyring_ReloadJWKsAndFallback(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	future := now.Add(20 * time.Minute)
	soon := now.Add(5 * time.Second)

	keyActive := makeDBKey(t, "kid-active", StatusActive, nil)
	keyVerify1 := makeDBKey(t, "kid-verify-1", StatusVerifyOnly, &future)
	keyVerify2 := makeDBKey(t, "kid-verify-2", StatusVerifyOnly, &soon)

	var dbErr error
	rows := []database.JwtKey{keyActive, keyVerify1, keyVerify2}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	kr := NewKeyring(&mockKeyringStore{
		listPublishable: func(ctx context.Context) ([]database.JwtKey, error) {
			if dbErr != nil {
				return nil, dbErr
			}
			return rows, nil
		},
	}, logger)
	kr.nowFn = func() time.Time { return now }
	kr.SetMinRefreshInterval(10 * time.Second)

	if err := kr.Reload(context.Background()); err != nil {
		t.Fatalf("Reload error = %v", err)
	}

	priv, kid, err := kr.SigningKey()
	if err != nil {
		t.Fatalf("SigningKey error = %v", err)
	}
	if kid != "kid-active" || len(priv) == 0 {
		t.Fatalf("unexpected SigningKey: kid=%q len=%d", kid, len(priv))
	}

	jwks, err := kr.JWKs()
	if err != nil {
		t.Fatalf("JWKs error = %v", err)
	}
	if len(jwks) != 3 {
		t.Fatalf("len(JWKs) = %d, want 3 (active + 2 verify_only)", len(jwks))
	}

	// Verify expired VERIFY_ONLY key drops immediately when time advances past verify_until.
	now = now.Add(6 * time.Second)
	jwks, err = kr.JWKs()
	if err != nil {
		t.Fatalf("JWKs error = %v", err)
	}
	if len(jwks) != 2 {
		t.Fatalf("len(JWKs) = %d, want 2 after kid-verify-2 expired", len(jwks))
	}
	if _, err := kr.GetKey(context.Background(), "kid-verify-2"); !errors.Is(err, auth.ErrUnknownKeyID) {
		t.Fatalf("expected ErrUnknownKeyID for expired kid-verify-2, got %v", err)
	}

	// Transient DB error during Reload preserves last-known-good keyring.
	now = now.Add(15 * time.Second)
	dbErr = errors.New("connection refused")
	if err := kr.Reload(context.Background()); err == nil {
		t.Fatal("expected Reload error on DB outage")
	}

	priv2, kid2, err := kr.SigningKey()
	if err != nil || kid2 != "kid-active" || !priv2.Equal(priv) {
		t.Fatalf("expected last-known-good SigningKey to be preserved")
	}
	if pub, err := kr.GetKey(context.Background(), "kid-verify-1"); err != nil || pub == nil {
		t.Fatalf("expected last-known-good GetKey(kid-verify-1) to succeed, got %v", err)
	}
	if _, ok := pubKeyCheck(pubOrNil(kr, "kid-active")); !ok {
		t.Fatal("expected kid-active public key to remain available")
	}

	// Unknown kid during DB outage returns reload error (not ErrUnknownKeyID),
	// including inside the minRefreshInterval cooldown window.
	if _, err := kr.GetKey(context.Background(), "unknown-during-outage"); err == nil || errors.Is(err, auth.ErrUnknownKeyID) {
		t.Fatalf("expected reload error for unknown kid during DB outage cooldown, got %v", err)
	}

	// Unknown kid miss triggers reload once DB recovers and clears lastReloadErr.
	dbErr = nil
	keyNew := makeDBKey(t, "kid-rotated", StatusActive, nil)
	rows = []database.JwtKey{keyNew, makeDBKey(t, "kid-active", StatusVerifyOnly, &future)}
	now = now.Add(15 * time.Second)

	if _, err := kr.GetKey(context.Background(), "kid-rotated"); err != nil {
		t.Fatalf("expected GetKey(kid-rotated) to reload and succeed, got %v", err)
	}
	if _, err := kr.GetKey(context.Background(), "still-unknown"); !errors.Is(err, auth.ErrUnknownKeyID) {
		t.Fatalf("expected ErrUnknownKeyID after recovery cleared lastReloadErr, got %v", err)
	}
	_, activeAfter, err := kr.SigningKey()
	if err != nil || activeAfter != "kid-rotated" {
		t.Fatalf("expected active kid to update to kid-rotated, got %q (err=%v)", activeAfter, err)
	}
}

func pubOrNil(kr *Keyring, kid string) interface{} {
	k, _ := kr.GetKey(context.Background(), kid)
	return k
}

func pubKeyCheck(k interface{}) (ed25519.PublicKey, bool) {
	p, ok := k.(ed25519.PublicKey)
	return p, ok
}
