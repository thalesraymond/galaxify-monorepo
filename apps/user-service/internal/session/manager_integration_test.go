//go:build integration

package session_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	usersession "github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/session"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

func newTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	schemaDir := filepath.Join("..", "..", "sql", "schema")
	return pgtest.New(t, schemaDir)
}

func seedUser(t *testing.T, pool *pgxpool.Pool, email, username, password string) database.User {
	t.Helper()
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	q := database.New(pool)
	user, err := q.InsertUser(t.Context(), database.InsertUserParams{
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

func countUserRefreshTokens(t *testing.T, pool *pgxpool.Pool, userID pgtype.UUID) int {
	t.Helper()
	var count int
	err := pool.QueryRow(t.Context(), "SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1", userID).Scan(&count)
	if err != nil {
		t.Fatalf("count refresh tokens: %v", err)
	}
	return count
}

func newPgManager(starter usersession.TxStarter) usersession.Manager {
	return usersession.NewManager(starter, func(tx pgx.Tx) usersession.Store {
		return database.New(tx)
	})
}

func TestIntegrationChangePasswordRevokesAllFamiliesAndPreservesExistingJWTUntilExpiry(t *testing.T) {
	pool := newTestPool(t)
	user := seedUser(t, pool, "alice@example.com", "alice", "old-password-1")
	mgr := newPgManager(pool)

	// Create two independent refresh families (e.g. caller + another device).
	login1, err := mgr.Login(t.Context(), "alice@example.com", "old-password-1")
	if err != nil {
		t.Fatalf("login 1: %v", err)
	}
	login2, err := mgr.Login(t.Context(), "alice@example.com", "old-password-1")
	if err != nil {
		t.Fatalf("login 2: %v", err)
	}
	if countUserRefreshTokens(t, pool, user.ID) != 2 {
		t.Fatalf("expected 2 refresh tokens before change")
	}

	// Mint an access JWT before password change to verify residual validity.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	preChangeJWT, err := auth.IssueAccessTokenAt(priv, "kid-1", uuid.UUID(user.ID.Bytes).String(), user.Email, user.EmailVerified, login1.IssuedAt)
	if err != nil {
		t.Fatal(err)
	}

	if err := mgr.ChangePassword(t.Context(), user.ID, "old-password-1", "new-password-2"); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}

	// All refresh families are revoked.
	if got := countUserRefreshTokens(t, pool, user.ID); got != 0 {
		t.Fatalf("refresh token count = %d, want 0", got)
	}
	for _, tok := range []string{login1.RefreshToken, login2.RefreshToken} {
		if _, err := mgr.Rotate(t.Context(), tok); !errors.Is(err, usersession.ErrInvalidRefreshToken) {
			t.Errorf("Rotate(%q) = %v, want ErrInvalidRefreshToken", tok, err)
		}
	}

	// Old password login fails; new password login succeeds.
	if _, err := mgr.Login(t.Context(), "alice@example.com", "old-password-1"); !errors.Is(err, usersession.ErrInvalidCredentials) {
		t.Errorf("old-password Login = %v, want ErrInvalidCredentials", err)
	}
	if _, err := mgr.Login(t.Context(), "alice@example.com", "new-password-2"); err != nil {
		t.Errorf("new-password Login = %v, want nil", err)
	}

	// Already-issued access JWT remains valid until its original expiry.
	if _, err := auth.VerifyAccessToken(pub, preChangeJWT); err != nil {
		t.Errorf("pre-change JWT should remain valid until expiry: %v", err)
	}
}

func TestIntegrationChangePasswordFailuresPreserveCredentialsAndSessions(t *testing.T) {
	pool := newTestPool(t)
	user := seedUser(t, pool, "bob@example.com", "bob", "secret-pass-1")
	mgr := newPgManager(pool)

	loginRes, err := mgr.Login(t.Context(), "bob@example.com", "secret-pass-1")
	if err != nil {
		t.Fatalf("login: %v", err)
	}

	// Wrong current password leaves password and refresh token intact.
	if err := mgr.ChangePassword(t.Context(), user.ID, "wrong-password", "new-pass-2"); !errors.Is(err, usersession.ErrInvalidCredentials) {
		t.Fatalf("wrong password error = %v, want ErrInvalidCredentials", err)
	}

	// Commit failure rolls back both password update and refresh token deletion.
	failMgr := newPgManager(pgtest.NewCommitFailure(pool, errors.New("simulated commit failure")))
	if err := failMgr.ChangePassword(t.Context(), user.ID, "secret-pass-1", "new-pass-2"); err == nil {
		t.Fatal("expected commit failure error")
	}

	// Original password and refresh token still work.
	if _, err := mgr.Login(t.Context(), "bob@example.com", "secret-pass-1"); err != nil {
		t.Errorf("original password should still work: %v", err)
	}
	if _, err := mgr.Rotate(t.Context(), loginRes.RefreshToken); err != nil {
		t.Errorf("original refresh token should still rotate: %v", err)
	}
}

func TestIntegrationChangePasswordVsRotateConcurrency(t *testing.T) {
	t.Run("rotate commits first then change revokes replacement token", func(t *testing.T) {
		pool := newTestPool(t)
		user := seedUser(t, pool, "race1@example.com", "race1", "password-1")
		mgr := newPgManager(pool)

		loginRes, err := mgr.Login(t.Context(), "race1@example.com", "password-1")
		if err != nil {
			t.Fatal(err)
		}

		gate := pgtest.NewCommitGate(pool, 1)
		gatedMgr := newPgManager(gate)

		type rotateResult struct {
			rot usersession.Rotation
			err error
		}
		rotateCh := make(chan rotateResult, 1)
		go func() {
			rot, err := gatedMgr.Rotate(t.Context(), loginRes.RefreshToken)
			rotateCh <- rotateResult{rot: rot, err: err}
		}()

		<-gate.Reached()

		changeErrCh := make(chan error, 1)
		go func() {
			changeErrCh <- mgr.ChangePassword(t.Context(), user.ID, "password-1", "password-2")
		}()

		gate.Release()

		rotRes := <-rotateCh
		if rotRes.err != nil {
			t.Fatalf("Rotate error = %v", rotRes.err)
		}
		if err := <-changeErrCh; err != nil {
			t.Fatalf("ChangePassword error = %v", err)
		}
		boundaryTime := time.Now()

		// Replacement refresh token issued before ChangePassword must be revoked.
		if got := countUserRefreshTokens(t, pool, user.ID); got != 0 {
			t.Fatalf("refresh tokens remaining = %d, want 0", got)
		}
		if _, err := mgr.Rotate(t.Context(), rotRes.rot.RefreshToken); !errors.Is(err, usersession.ErrInvalidRefreshToken) {
			t.Errorf("Rotate on replacement token = %v, want ErrInvalidRefreshToken", err)
		}

		// Delayed access-token minting after boundary still anchors to pre-commit IssuedAt.
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		delayedJWT, err := auth.IssueAccessTokenAt(priv, "kid-1", rotRes.rot.UserID.String(), rotRes.rot.Email, rotRes.rot.EmailVerified, rotRes.rot.IssuedAt)
		if err != nil {
			t.Fatal(err)
		}
		claims, err := auth.VerifyAccessToken(priv.Public(), delayedJWT)
		if err != nil {
			t.Fatal(err)
		}
		if claims.ExpiresAt.Time.After(boundaryTime.Add(auth.AccessTokenLifetime)) {
			t.Errorf("delayed JWT exp %v exceeds boundary %v + %v", claims.ExpiresAt.Time, boundaryTime, auth.AccessTokenLifetime)
		}
	})

	t.Run("change commits first then rotate is rejected", func(t *testing.T) {
		pool := newTestPool(t)
		user := seedUser(t, pool, "race2@example.com", "race2", "password-1")
		mgr := newPgManager(pool)

		loginRes, err := mgr.Login(t.Context(), "race2@example.com", "password-1")
		if err != nil {
			t.Fatal(err)
		}

		gate := pgtest.NewCommitGate(pool, 1)
		gatedMgr := newPgManager(gate)

		changeErrCh := make(chan error, 1)
		go func() {
			changeErrCh <- gatedMgr.ChangePassword(t.Context(), user.ID, "password-1", "password-2")
		}()

		<-gate.Reached()

		rotateErrCh := make(chan error, 1)
		go func() {
			_, err := mgr.Rotate(t.Context(), loginRes.RefreshToken)
			rotateErrCh <- err
		}()

		gate.Release()

		if err := <-changeErrCh; err != nil {
			t.Fatalf("ChangePassword error = %v", err)
		}
		if err := <-rotateErrCh; !errors.Is(err, usersession.ErrInvalidRefreshToken) {
			t.Fatalf("Rotate error = %v, want ErrInvalidRefreshToken", err)
		}
		if got := countUserRefreshTokens(t, pool, user.ID); got != 0 {
			t.Fatalf("refresh tokens remaining = %d, want 0", got)
		}
	})
}

func TestIntegrationChangePasswordVsOldPasswordLoginConcurrency(t *testing.T) {
	t.Run("old-password login commits first then change revokes its token", func(t *testing.T) {
		pool := newTestPool(t)
		user := seedUser(t, pool, "loginrace1@example.com", "loginrace1", "password-1")
		mgr := newPgManager(pool)

		gate := pgtest.NewCommitGate(pool, 1)
		gatedMgr := newPgManager(gate)

		type loginResult struct {
			res usersession.LoginResult
			err error
		}
		loginCh := make(chan loginResult, 1)
		go func() {
			res, err := gatedMgr.Login(t.Context(), "loginrace1@example.com", "password-1")
			loginCh <- loginResult{res: res, err: err}
		}()

		<-gate.Reached()

		changeErrCh := make(chan error, 1)
		go func() {
			changeErrCh <- mgr.ChangePassword(t.Context(), user.ID, "password-1", "password-2")
		}()

		gate.Release()

		lr := <-loginCh
		if lr.err != nil {
			t.Fatalf("Login error = %v", lr.err)
		}
		if err := <-changeErrCh; err != nil {
			t.Fatalf("ChangePassword error = %v", err)
		}
		if got := countUserRefreshTokens(t, pool, user.ID); got != 0 {
			t.Fatalf("refresh tokens remaining = %d, want 0", got)
		}
		if _, err := mgr.Rotate(t.Context(), lr.res.RefreshToken); !errors.Is(err, usersession.ErrInvalidRefreshToken) {
			t.Errorf("Rotate on pre-change login token = %v, want ErrInvalidRefreshToken", err)
		}
	})

	t.Run("change commits first then old-password login is rejected", func(t *testing.T) {
		pool := newTestPool(t)
		user := seedUser(t, pool, "loginrace2@example.com", "loginrace2", "password-1")
		mgr := newPgManager(pool)

		gate := pgtest.NewCommitGate(pool, 1)
		gatedMgr := newPgManager(gate)

		changeErrCh := make(chan error, 1)
		go func() {
			changeErrCh <- gatedMgr.ChangePassword(t.Context(), user.ID, "password-1", "password-2")
		}()

		<-gate.Reached()

		loginErrCh := make(chan error, 1)
		go func() {
			_, err := mgr.Login(t.Context(), "loginrace2@example.com", "password-1")
			loginErrCh <- err
		}()

		gate.Release()

		if err := <-changeErrCh; err != nil {
			t.Fatalf("ChangePassword error = %v", err)
		}
		if err := <-loginErrCh; !errors.Is(err, usersession.ErrInvalidCredentials) {
			t.Fatalf("old-password Login error = %v, want ErrInvalidCredentials", err)
		}
		if got := countUserRefreshTokens(t, pool, user.ID); got != 0 {
			t.Fatalf("refresh tokens remaining = %d, want 0", got)
		}
	})
}

func TestIntegrationConcurrentChangePasswordWithStalePassword(t *testing.T) {
	pool := newTestPool(t)
	user := seedUser(t, pool, "double@example.com", "double", "initial-pass")
	mgr := newPgManager(pool)

	gate := pgtest.NewCommitGate(pool, 1)
	gatedMgr := newPgManager(gate)

	err1Ch := make(chan error, 1)
	go func() {
		err1Ch <- gatedMgr.ChangePassword(t.Context(), user.ID, "initial-pass", "winner-pass")
	}()

	<-gate.Reached()

	err2Ch := make(chan error, 1)
	go func() {
		err2Ch <- mgr.ChangePassword(t.Context(), user.ID, "initial-pass", "loser-pass")
	}()

	gate.Release()

	if err := <-err1Ch; err != nil {
		t.Fatalf("first ChangePassword error = %v", err)
	}
	if err := <-err2Ch; !errors.Is(err, usersession.ErrInvalidCredentials) {
		t.Fatalf("second ChangePassword error = %v, want ErrInvalidCredentials", err)
	}

	if _, err := mgr.Login(t.Context(), "double@example.com", "winner-pass"); err != nil {
		t.Errorf("winner password should log in: %v", err)
	}
	if _, err := mgr.Login(t.Context(), "double@example.com", "loser-pass"); !errors.Is(err, usersession.ErrInvalidCredentials) {
		t.Errorf("loser password should fail: %v", err)
	}
}

func TestIntegrationReuseDetectionAndFamilyOnlyLogoutPreserved(t *testing.T) {
	pool := newTestPool(t)
	seedUser(t, pool, "reuse@example.com", "reuse", "password-1")
	mgr := newPgManager(pool)

	f1, err := mgr.Login(t.Context(), "reuse@example.com", "password-1")
	if err != nil {
		t.Fatal(err)
	}
	f2, err := mgr.Login(t.Context(), "reuse@example.com", "password-1")
	if err != nil {
		t.Fatal(err)
	}
	f3, err := mgr.Login(t.Context(), "reuse@example.com", "password-1")
	if err != nil {
		t.Fatal(err)
	}

	// Logout f1 only revokes f1; f2 and f3 remain usable.
	if err := mgr.Logout(t.Context(), f1.RefreshToken); err != nil {
		t.Fatalf("Logout(f1): %v", err)
	}
	if _, err := mgr.Rotate(t.Context(), f1.RefreshToken); !errors.Is(err, usersession.ErrInvalidRefreshToken) {
		t.Errorf("Rotate(f1) after logout = %v, want ErrInvalidRefreshToken", err)
	}

	// Rotate f2 -> f2Next, then reuse f2 -> revokes f2 family only; f3 still works.
	f2Next, err := mgr.Rotate(t.Context(), f2.RefreshToken)
	if err != nil {
		t.Fatalf("Rotate(f2): %v", err)
	}
	if _, err := mgr.Rotate(t.Context(), f2.RefreshToken); !errors.Is(err, usersession.ErrInvalidRefreshToken) {
		t.Errorf("reused Rotate(f2) = %v, want ErrInvalidRefreshToken", err)
	}
	if _, err := mgr.Rotate(t.Context(), f2Next.RefreshToken); !errors.Is(err, usersession.ErrInvalidRefreshToken) {
		t.Errorf("Rotate(f2Next) after reuse = %v, want ErrInvalidRefreshToken", err)
	}
	if _, err := mgr.Rotate(t.Context(), f3.RefreshToken); err != nil {
		t.Errorf("Rotate(f3) should remain valid: %v", err)
	}
}
