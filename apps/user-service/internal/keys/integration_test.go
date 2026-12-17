//go:build integration

package keys_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/keys"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

func TestSigningKeyRotationLifecycle_Postgres(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t, "../../sql/schema")
	db := database.New(pool)
	op := keys.NewOperator(pool, db)

	t.Run("concurrent cold-start bootstrap converges on single ACTIVE key", func(t *testing.T) {
		const replicas = 8
		var wg sync.WaitGroup
		kids := make([]string, replicas)
		errs := make([]error, replicas)

		start := make(chan struct{})
		for i := 0; i < replicas; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				k, err := keys.BootstrapActiveKey(ctx, db)
				kids[idx] = k.Kid
				errs[idx] = err
			}(i)
		}
		close(start)
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("replica %d bootstrap failed: %v", i, err)
			}
			if kids[i] == "" || kids[i] != kids[0] {
				t.Fatalf("replica %d kid = %q, want %q", i, kids[i], kids[0])
			}
		}

		// Partial unique index must reject a second ACTIVE key.
		priv, pub, err := auth.GeneratePrivatePublicKeyPair()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.InsertActiveSigningKey(ctx, database.InsertActiveSigningKeyParams{
			Kid:        "second-active",
			PrivateKey: priv,
			PublicKey:  pub,
		}); err == nil {
			t.Fatal("expected partial unique index to reject second ACTIVE key")
		}
	})

	t.Run("rotate, back-to-back overlap, expiry sweep, and revoke preserve refresh_tokens", func(t *testing.T) {
		// Seed a user and refresh token to prove key revocation leaves refresh_tokens intact.
		userID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
		if _, err := db.InsertUser(ctx, database.InsertUserParams{
			ID:           userID,
			Email:        "rotator@example.com",
			Username:     "rotator",
			PasswordHash: "hash",
		}); err != nil {
			t.Fatalf("insert user: %v", err)
		}
		if _, err := db.InsertRefreshToken(ctx, database.InsertRefreshTokenParams{
			UserID:    userID,
			Token:     "refresh-token-survives",
			FamilyID:  pgtype.UUID{Bytes: uuid.New(), Valid: true},
			ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(24 * time.Hour), Valid: true},
		}); err != nil {
			t.Fatalf("insert refresh token: %v", err)
		}

		active0, err := db.GetActiveSigningKey(ctx)
		if err != nil {
			t.Fatalf("get active key: %v", err)
		}

		// Reject overlap <= AccessTokenLifetime.
		if _, err := op.Rotate(ctx, auth.AccessTokenLifetime); err == nil {
			t.Fatal("expected Rotate with overlap == AccessTokenLifetime to fail")
		}

		// First rotation: active0 -> VERIFY_ONLY (private_key = NULL), active1 -> ACTIVE.
		rot1, err := op.Rotate(ctx, 30*time.Minute)
		if err != nil {
			t.Fatalf("first Rotate failed: %v", err)
		}
		if rot1.PreviousKID != active0.Kid {
			t.Fatalf("PreviousKID = %q, want %q", rot1.PreviousKID, active0.Kid)
		}

		// Second back-to-back rotation: active1 -> VERIFY_ONLY, active2 -> ACTIVE.
		rot2, err := op.Rotate(ctx, 20*time.Minute)
		if err != nil {
			t.Fatalf("second Rotate failed: %v", err)
		}

		// Verify demoted keys have private_key = NULL.
		var nullCount int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM jwt_keys WHERE kid IN ($1, $2) AND status = 'VERIFY_ONLY' AND private_key IS NULL`,
			active0.Kid, rot1.NewKID,
		).Scan(&nullCount); err != nil {
			t.Fatal(err)
		}
		if nullCount != 2 {
			t.Fatalf("expected 2 VERIFY_ONLY keys with NULL private_key, got %d", nullCount)
		}

		// Keyring sees ACTIVE + both concurrent VERIFY_ONLY keys.
		kr := keys.NewKeyring(db, nil)
		if err := kr.Reload(ctx); err != nil {
			t.Fatalf("Keyring.Reload failed: %v", err)
		}
		jwks, err := kr.JWKs()
		if err != nil {
			t.Fatalf("Keyring.JWKs failed: %v", err)
		}
		if len(jwks) != 3 {
			t.Fatalf("len(JWKs) = %d, want 3", len(jwks))
		}

		// Expire active0's verify_until in DB; ListPublishableKeys immediately excludes it.
		if _, err := pool.Exec(ctx,
			`UPDATE jwt_keys SET verify_until = now() - interval '1 second' WHERE kid = $1`,
			active0.Kid,
		); err != nil {
			t.Fatal(err)
		}
		pubKeys, err := db.ListPublishableKeys(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(pubKeys) != 2 {
			t.Fatalf("expected 2 publishable keys after expiry, got %d", len(pubKeys))
		}

		// Revoking rot1.NewKID (VERIFY_ONLY) sweeps expired active0 -> RETIRED and marks rot1.NewKID -> REVOKED.
		rev1, err := op.Revoke(ctx, keys.RevokeOptions{KID: rot1.NewKID})
		if err != nil {
			t.Fatalf("Revoke by kid failed: %v", err)
		}
		if rev1.ReplacementKID != "" {
			t.Fatalf("unexpected replacement kid when revoking VERIFY_ONLY: %q", rev1.ReplacementKID)
		}

		var status0 string
		if err := pool.QueryRow(ctx, `SELECT status FROM jwt_keys WHERE kid = $1`, active0.Kid).Scan(&status0); err != nil {
			t.Fatal(err)
		}
		if status0 != keys.StatusRetired {
			t.Fatalf("expired key status = %q, want RETIRED", status0)
		}

		// Emergency revoke --active: revokes rot2.NewKID and activates replacement in same tx.
		rev2, err := op.Revoke(ctx, keys.RevokeOptions{Active: true})
		if err != nil {
			t.Fatalf("Revoke --active failed: %v", err)
		}
		if rev2.RevokedKID != rot2.NewKID || rev2.ReplacementKID == "" {
			t.Fatalf("unexpected Revoke --active result: %+v", rev2)
		}

		if err := kr.Reload(ctx); err != nil {
			t.Fatalf("Keyring.Reload after revoke failed: %v", err)
		}
		if _, err := kr.GetKey(ctx, rot2.NewKID); !errors.Is(err, auth.ErrUnknownKeyID) {
			t.Fatalf("revoked key should be excluded from Keyring, got %v", err)
		}
		if _, err := kr.GetKey(ctx, rev2.ReplacementKID); err != nil {
			t.Fatalf("replacement active key should be in Keyring, got %v", err)
		}

		// Refresh token must remain intact after emergency revocation.
		if _, err := db.GetRefreshTokenByToken(ctx, "refresh-token-survives"); err != nil {
			t.Fatalf("expected refresh token to remain intact after key revocation: %v", err)
		}

		// Status returns all 4 retained audit rows.
		statuses, err := op.Status(ctx)
		if err != nil {
			t.Fatalf("Status failed: %v", err)
		}
		if len(statuses) != 4 {
			t.Fatalf("len(statuses) = %d, want 4 retained audit rows", len(statuses))
		}
	})
}

func TestPhase1JwtKeysMigration_Postgres(t *testing.T) {
	ctx := context.Background()
	preDir := t.TempDir()

	// Copy pre-008 migrations into a temp schema dir.
	entries, err := os.ReadDir("../../sql/schema")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "008_") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("../../sql/schema", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(preDir, e.Name()), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	pool := pgtest.New(t, preDir)

	priv1, pub1, err := auth.GeneratePrivatePublicKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	priv2, pub2, err := auth.GeneratePrivatePublicKeyPair()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Exec(ctx,
		`INSERT INTO jwt_keys (kid, private_key, public_key, created_at) VALUES ($1, $2, $3, $4), ($5, $6, $7, $8)`,
		"phase1-old", priv1, pub1, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
		"phase1-newest", priv2, pub2, time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC),
	); err != nil {
		t.Fatalf("seed phase1 keys: %v", err)
	}

	raw008, err := os.ReadFile("../../sql/schema/008_jwt_keys_rotation.sql")
	if err != nil {
		t.Fatal(err)
	}
	upSQL := strings.Split(strings.TrimPrefix(string(raw008), "-- +goose Up"), "-- +goose Down")[0]
	if _, err := pool.Exec(ctx, upSQL); err != nil {
		t.Fatalf("apply 008 migration: %v", err)
	}

	var oldStatus string
	var oldPriv []byte
	if err := pool.QueryRow(ctx, `SELECT status, private_key FROM jwt_keys WHERE kid = 'phase1-old'`).Scan(&oldStatus, &oldPriv); err != nil {
		t.Fatal(err)
	}
	if oldStatus != keys.StatusRetired || oldPriv != nil {
		t.Fatalf("phase1-old = (%q, privLen=%d), want (RETIRED, nil)", oldStatus, len(oldPriv))
	}

	var newStatus string
	var newPriv []byte
	if err := pool.QueryRow(ctx, `SELECT status, private_key FROM jwt_keys WHERE kid = 'phase1-newest'`).Scan(&newStatus, &newPriv); err != nil {
		t.Fatal(err)
	}
	if newStatus != keys.StatusActive || len(newPriv) == 0 {
		t.Fatalf("phase1-newest = (%q, privLen=%d), want (ACTIVE, non-empty)", newStatus, len(newPriv))
	}
}
