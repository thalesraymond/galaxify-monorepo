//go:build integration

package emailchange

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/account"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/mail"
	usersession "github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/session"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/verification"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

var userSchemaDir = filepath.Join("..", "..", "sql", "schema")

func seedUser(t *testing.T, pool *pgxpool.Pool, email, username, password string) database.User {
	t.Helper()
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	u, err := database.New(pool).InsertUser(t.Context(), database.InsertUserParams{
		ID:           pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Email:        email,
		Username:     username,
		PasswordHash: hash,
	})
	if err != nil {
		t.Fatalf("InsertUser: %v", err)
	}
	return u
}

func newPgService(starter TxStarter, directStore Store, sink mail.Sender, logger *slog.Logger) *Service {
	return NewService(starter, func(tx pgx.Tx) Store { return database.New(tx) }, directStore, sink, "http://localhost:5173", logger)
}

func newPgSessionManager(starter usersession.TxStarter) usersession.Manager {
	return usersession.NewManager(starter, func(tx pgx.Tx) usersession.Store { return database.New(tx) })
}

func extractToken(t *testing.T, verifyURL string) string {
	t.Helper()
	u, err := url.Parse(verifyURL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	tok := u.Query().Get("token")
	if tok == "" {
		t.Fatalf("missing token in %q", verifyURL)
	}
	return tok
}

func countUserRefreshTokens(t *testing.T, pool *pgxpool.Pool, userID pgtype.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, userID).Scan(&n); err != nil {
		t.Fatalf("count refresh tokens: %v", err)
	}
	return n
}

func TestIntegration_DuplicateConfirm_ExactlyOneWins_And_RevokesSessionsAndVerificationTokens(t *testing.T) {
	pool := pgtest.New(t, userSchemaDir)
	db := database.New(pool)
	user := seedUser(t, pool, "old@example.com", "pilot1", "secret123")

	// Seed two independent refresh-token families + an active signup verification token.
	sessMgr := newPgSessionManager(pool)
	login1, err := sessMgr.Login(t.Context(), "old@example.com", "secret123")
	if err != nil {
		t.Fatalf("login1: %v", err)
	}
	login2, err := sessMgr.Login(t.Context(), "old@example.com", "secret123")
	if err != nil {
		t.Fatalf("login2: %v", err)
	}
	verifSink := mail.NewMemorySink()
	verifSvc := verification.NewService(pool, func(tx pgx.Tx) verification.Store { return database.New(tx) }, db, verifSink, "http://localhost:5173", nil)
	if err := verifSvc.IssueForSignup(t.Context(), user.ID, user.Email, user.Username); err != nil {
		t.Fatalf("IssueForSignup: %v", err)
	}
	verifToken := extractToken(t, verifSink.Messages()[0].VerifyURL)

	sink := mail.NewMemorySink()
	svc1 := newPgService(pool, db, sink, nil)
	if _, err := svc1.RequestChange(t.Context(), user.ID, "secret123", "  New@Example.COM "); err != nil {
		t.Fatalf("RequestChange: %v", err)
	}
	rawToken := extractToken(t, sink.Messages()[0].VerifyURL)

	// Verify pending_email is exposed on account.Manager.Get and session.Manager.Login before confirm.
	accMgr := account.NewManager(db, pool, func(tx pgx.Tx) account.Store { return database.New(tx) })
	accBefore, err := accMgr.Get(t.Context(), uuid.UUID(user.ID.Bytes))
	if err != nil {
		t.Fatalf("account.Get before confirm: %v", err)
	}
	if accBefore.Email != "old@example.com" || accBefore.PendingEmail == nil || *accBefore.PendingEmail != "new@example.com" {
		t.Fatalf("unexpected account before confirm: %+v", accBefore)
	}
	loginPending, err := sessMgr.Login(t.Context(), "old@example.com", "secret123")
	if err != nil {
		t.Fatalf("login with pending: %v", err)
	}
	if loginPending.PendingEmail == nil || *loginPending.PendingEmail != "new@example.com" {
		t.Fatalf("expected LoginResult.PendingEmail = new@example.com, got %v", loginPending.PendingEmail)
	}

	// Race two concurrent Confirm calls for the same token across two pools.
	pool2 := pgtest.NewPool(t, pool.Config().ConnString())
	svc2 := newPgService(pool2, database.New(pool2), sink, nil)

	start := make(chan struct{})
	results := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, results[0] = svc1.Confirm(t.Context(), rawToken)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, results[1] = svc2.Confirm(t.Context(), rawToken)
	}()
	close(start)
	wg.Wait()

	var okCount, reusedCount int
	for _, err := range results {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, ErrTokenReused):
			reusedCount++
		default:
			t.Fatalf("unexpected concurrent Confirm error: %v", err)
		}
	}
	if okCount != 1 || reusedCount != 1 {
		t.Fatalf("got ok=%d reused=%d, want 1 and 1 (results=%v)", okCount, reusedCount, results)
	}

	// Account email is updated, verified, and pending_email is cleared.
	accAfter, err := accMgr.Get(t.Context(), uuid.UUID(user.ID.Bytes))
	if err != nil {
		t.Fatalf("account.Get after confirm: %v", err)
	}
	if accAfter.Email != "new@example.com" || !accAfter.EmailVerified || accAfter.EmailVerifiedAt == nil || accAfter.PendingEmail != nil {
		t.Fatalf("unexpected account after confirm: %+v", accAfter)
	}

	// All refresh tokens revoked.
	if got := countUserRefreshTokens(t, pool, user.ID); got != 0 {
		t.Fatalf("refresh_tokens remaining = %d, want 0", got)
	}
	for _, tok := range []string{login1.RefreshToken, login2.RefreshToken, loginPending.RefreshToken} {
		if _, err := sessMgr.Rotate(t.Context(), tok); !errors.Is(err, usersession.ErrInvalidRefreshToken) {
			t.Errorf("Rotate revoked token = %v, want ErrInvalidRefreshToken", err)
		}
	}

	// Stale email verification token revoked.
	if err := verifSvc.Confirm(t.Context(), verifToken); !errors.Is(err, verification.ErrTokenInvalid) {
		t.Fatalf("stale verification token Confirm = %v, want ErrTokenInvalid", err)
	}

	// Exactly one previous-address security notice sent to old@example.com.
	notices := sink.Notices()
	if len(notices) != 1 || notices[0].ToEmail != "old@example.com" {
		t.Fatalf("notices = %+v, want 1 notice to old@example.com", notices)
	}
}

func TestIntegration_ConcurrentPendingClaimsByTwoUsers_SecondGetsEmailTakenWithoutConsumingToken(t *testing.T) {
	pool := pgtest.New(t, userSchemaDir)
	db := database.New(pool)
	userA := seedUser(t, pool, "a@example.com", "user_a", "secret123")
	userB := seedUser(t, pool, "b@example.com", "user_b", "secret123")

	sink := mail.NewMemorySink()
	svc1 := newPgService(pool, db, sink, nil)
	pool2 := pgtest.NewPool(t, pool.Config().ConnString())
	svc2 := newPgService(pool2, database.New(pool2), sink, nil)

	// Both users hold pending requests for the same normalized target email.
	if _, err := svc1.RequestChange(t.Context(), userA.ID, "secret123", "Shared@Example.com"); err != nil {
		t.Fatalf("RequestChange(A): %v", err)
	}
	if _, err := svc1.RequestChange(t.Context(), userB.ID, "secret123", " shared@example.com "); err != nil {
		t.Fatalf("RequestChange(B): %v", err)
	}
	tokA := extractToken(t, sink.Messages()[0].VerifyURL)
	tokB := extractToken(t, sink.Messages()[1].VerifyURL)

	start := make(chan struct{})
	type outcome struct {
		userID pgtype.UUID
		token  string
		err    error
	}
	outcomes := make([]outcome, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, err := svc1.Confirm(t.Context(), tokA)
		outcomes[0] = outcome{userID: userA.ID, token: tokA, err: err}
	}()
	go func() {
		defer wg.Done()
		<-start
		_, err := svc2.Confirm(t.Context(), tokB)
		outcomes[1] = outcome{userID: userB.ID, token: tokB, err: err}
	}()
	close(start)
	wg.Wait()

	var winner, loser outcome
	var okCount, takenCount int
	for _, o := range outcomes {
		switch {
		case o.err == nil:
			okCount++
			winner = o
		case errors.Is(o.err, ErrEmailTaken):
			takenCount++
			loser = o
		default:
			t.Fatalf("unexpected error: %v", o.err)
		}
	}
	if okCount != 1 || takenCount != 1 {
		t.Fatalf("got ok=%d taken=%d, want 1 and 1 (outcomes=%+v)", okCount, takenCount, outcomes)
	}

	// Winner owns shared@example.com; loser retained its original email AND its token was NOT consumed.
	winUser, err := db.GetUserByID(t.Context(), winner.userID)
	if err != nil {
		t.Fatal(err)
	}
	if winUser.Email != "shared@example.com" || !winUser.EmailVerified {
		t.Fatalf("winner = %+v", winUser)
	}
	loseRow, err := db.GetEmailChangeRequestByHash(t.Context(), verification.HashToken(loser.token))
	if err != nil {
		t.Fatal(err)
	}
	if loseRow.ConsumedAt.Valid {
		t.Fatalf("loser token must remain unconsumed on ErrEmailTaken: %+v", loseRow)
	}

	// Normalized uniqueness guard rejects direct mixed-case insert even bypassing Go normalization.
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO users (email, username, password_hash) VALUES ('SHARED@example.com', 'dup_case', 'hash')`); err == nil {
		t.Fatal("expected users_email_lower_idx to reject mixed-case duplicate email")
	}
}

func TestIntegration_Expiry_ResendSupersedesAndPreservesOnOutage_ReplaceAndCancel(t *testing.T) {
	pool := pgtest.New(t, userSchemaDir)
	db := database.New(pool)
	user := seedUser(t, pool, "orig@example.com", "resend_user", "secret123")
	sink := mail.NewMemorySink()
	svc := newPgService(pool, db, sink, nil)

	// 1. Initial request creates token1.
	if _, err := svc.RequestChange(t.Context(), user.ID, "secret123", "first@example.com"); err != nil {
		t.Fatalf("RequestChange 1: %v", err)
	}
	tok1 := extractToken(t, sink.Messages()[0].VerifyURL)

	// 2. Backdate created_at past 60s cooldown so we can exercise resend & replacement without sleeping.
	if _, err := pool.Exec(t.Context(), `UPDATE email_change_requests SET created_at = now() - interval '2 minutes' WHERE user_id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}

	// 3. Resend during mail outage -> ErrDeliveryUnavailable; tok1 stays active AND no quota burned.
	sink.SetError(errors.New("smtp outage"))
	if _, err := svc.Resend(t.Context(), user.ID); !errors.Is(err, ErrDeliveryUnavailable) {
		t.Fatalf("Resend during outage = %v, want ErrDeliveryUnavailable", err)
	}
	sink.Reset()

	// 4. Resend succeeds immediately after recovery -> returns tok2 and revokes tok1.
	if _, err := svc.Resend(t.Context(), user.ID); err != nil {
		t.Fatalf("Resend after recovery: %v", err)
	}
	tok2 := extractToken(t, sink.Messages()[0].VerifyURL)

	if _, err := svc.Confirm(t.Context(), tok1); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("superseded tok1 Confirm = %v, want ErrTokenInvalid", err)
	}

	// 5. Replacement request revokes tok2 and creates tok3 for second@example.com.
	if _, err := pool.Exec(t.Context(), `UPDATE email_change_requests SET created_at = now() - interval '2 minutes' WHERE user_id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	sink.Reset()
	if _, err := svc.RequestChange(t.Context(), user.ID, "secret123", "second@example.com"); err != nil {
		t.Fatalf("RequestChange replace: %v", err)
	}
	tok3 := extractToken(t, sink.Messages()[0].VerifyURL)
	if _, err := svc.Confirm(t.Context(), tok2); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("replaced tok2 Confirm = %v, want ErrTokenInvalid", err)
	}

	// 6. Expiry returns ErrTokenExpired (410).
	if _, err := pool.Exec(t.Context(), `UPDATE email_change_requests SET expires_at = now() - interval '1 minute' WHERE token_hash = $1`, verification.HashToken(tok3)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Confirm(t.Context(), tok3); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expired tok3 Confirm = %v, want ErrTokenExpired", err)
	}
	// Expired request is no longer active for Resend.
	if _, err := svc.Resend(t.Context(), user.ID); !errors.Is(err, ErrNotPending) {
		t.Fatalf("Resend after expiry = %v, want ErrNotPending", err)
	}

	// 7. Cancel is idempotent when none active and revokes an active request when present.
	if err := svc.Cancel(t.Context(), user.ID); err != nil {
		t.Fatalf("idempotent Cancel: %v", err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE email_change_requests SET created_at = now() - interval '2 minutes' WHERE user_id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	sink.Reset()
	if _, err := svc.RequestChange(t.Context(), user.ID, "secret123", "third@example.com"); err != nil {
		t.Fatalf("RequestChange 3: %v", err)
	}
	tok4 := extractToken(t, sink.Messages()[0].VerifyURL)
	if err := svc.Cancel(t.Context(), user.ID); err != nil {
		t.Fatalf("Cancel active: %v", err)
	}
	if _, err := svc.Confirm(t.Context(), tok4); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("cancelled tok4 Confirm = %v, want ErrTokenInvalid", err)
	}
}

func TestIntegration_ConfirmVsRotateAndLoginConcurrency_And_StaleJWTResidualWindow(t *testing.T) {
	t.Run("rotate commits first then confirm revokes replacement token", func(t *testing.T) {
		pool := pgtest.New(t, userSchemaDir)
		db := database.New(pool)
		user := seedUser(t, pool, "race-rot1@example.com", "racerot1", "secret123")
		sessMgr := newPgSessionManager(pool)
		sink := mail.NewMemorySink()
		svc := newPgService(pool, db, sink, nil)

		loginRes, err := sessMgr.Login(t.Context(), "race-rot1@example.com", "secret123")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RequestChange(t.Context(), user.ID, "secret123", "race-rot1-new@example.com"); err != nil {
			t.Fatal(err)
		}
		tok := extractToken(t, sink.Messages()[0].VerifyURL)

		gate := pgtest.NewCommitGate(pool, 1)
		gatedSess := newPgSessionManager(gate)

		type rotOutcome struct {
			rot usersession.Rotation
			err error
		}
		rotCh := make(chan rotOutcome, 1)
		go func() {
			rot, err := gatedSess.Rotate(t.Context(), loginRes.RefreshToken)
			rotCh <- rotOutcome{rot: rot, err: err}
		}()
		<-gate.Reached()

		confirmCh := make(chan error, 1)
		go func() {
			_, err := svc.Confirm(t.Context(), tok)
			confirmCh <- err
		}()

		gate.Release()

		ro := <-rotCh
		if ro.err != nil {
			t.Fatalf("Rotate error = %v", ro.err)
		}
		if err := <-confirmCh; err != nil {
			t.Fatalf("Confirm error = %v", err)
		}

		// Replacement refresh token issued before Confirm commit MUST be revoked.
		if got := countUserRefreshTokens(t, pool, user.ID); got != 0 {
			t.Fatalf("refresh_tokens remaining = %d, want 0", got)
		}
		if _, err := sessMgr.Rotate(t.Context(), ro.rot.RefreshToken); !errors.Is(err, usersession.ErrInvalidRefreshToken) {
			t.Fatalf("Rotate replacement = %v, want ErrInvalidRefreshToken", err)
		}

		// Stale access JWT minted before confirm retains pre-change email claim until exp, then fails.
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		preJWT, err := auth.IssueAccessTokenAt(priv, "kid-1", ro.rot.UserID.String(), ro.rot.Email, ro.rot.EmailVerified, ro.rot.IssuedAt)
		if err != nil {
			t.Fatal(err)
		}
		claims, err := auth.VerifyAccessToken(pub, preJWT)
		if err != nil {
			t.Fatalf("pre-change JWT should remain valid until exp: %v", err)
		}
		if claims.Email != "race-rot1@example.com" {
			t.Fatalf("claims.Email = %q, want pre-change email", claims.Email)
		}
		expiredJWT, err := auth.IssueAccessTokenAt(priv, "kid-1", ro.rot.UserID.String(), ro.rot.Email, ro.rot.EmailVerified, time.Now().Add(-auth.AccessTokenLifetime-time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := auth.VerifyAccessToken(pub, expiredJWT); err == nil {
			t.Fatal("expired pre-change JWT must be rejected")
		}
	})

	t.Run("confirm commits first then rotate and old-email login are rejected", func(t *testing.T) {
		pool := pgtest.New(t, userSchemaDir)
		db := database.New(pool)
		user := seedUser(t, pool, "race-rot2@example.com", "racerot2", "secret123")
		sessMgr := newPgSessionManager(pool)
		sink := mail.NewMemorySink()
		svc := newPgService(pool, db, sink, nil)

		loginRes, err := sessMgr.Login(t.Context(), "race-rot2@example.com", "secret123")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RequestChange(t.Context(), user.ID, "secret123", "race-rot2-new@example.com"); err != nil {
			t.Fatal(err)
		}
		tok := extractToken(t, sink.Messages()[0].VerifyURL)

		gate := pgtest.NewCommitGate(pool, 1)
		gatedSvc := newPgService(gate, db, sink, nil)

		confirmCh := make(chan error, 1)
		go func() {
			_, err := gatedSvc.Confirm(t.Context(), tok)
			confirmCh <- err
		}()
		<-gate.Reached()

		rotErrCh := make(chan error, 1)
		go func() {
			_, err := sessMgr.Rotate(t.Context(), loginRes.RefreshToken)
			rotErrCh <- err
		}()
		loginErrCh := make(chan error, 1)
		go func() {
			_, err := sessMgr.Login(t.Context(), "race-rot2@example.com", "secret123")
			loginErrCh <- err
		}()

		gate.Release()

		if err := <-confirmCh; err != nil {
			t.Fatalf("Confirm error = %v", err)
		}
		if err := <-rotErrCh; !errors.Is(err, usersession.ErrInvalidRefreshToken) {
			t.Fatalf("Rotate after Confirm = %v, want ErrInvalidRefreshToken", err)
		}
		if err := <-loginErrCh; !errors.Is(err, usersession.ErrInvalidCredentials) {
			t.Fatalf("old-email Login after Confirm = %v, want ErrInvalidCredentials", err)
		}
		if got := countUserRefreshTokens(t, pool, user.ID); got != 0 {
			t.Fatalf("refresh_tokens remaining = %d, want 0", got)
		}
		// Logging in with the new email succeeds.
		if _, err := sessMgr.Login(t.Context(), "race-rot2-new@example.com", "secret123"); err != nil {
			t.Fatalf("new-email Login failed: %v", err)
		}
	})

	t.Run("old-email login commits first then confirm revokes its refresh token", func(t *testing.T) {
		pool := pgtest.New(t, userSchemaDir)
		db := database.New(pool)
		user := seedUser(t, pool, "race-login@example.com", "racelogin", "secret123")
		sessMgr := newPgSessionManager(pool)
		sink := mail.NewMemorySink()
		svc := newPgService(pool, db, sink, nil)

		if _, err := svc.RequestChange(t.Context(), user.ID, "secret123", "race-login-new@example.com"); err != nil {
			t.Fatal(err)
		}
		tok := extractToken(t, sink.Messages()[0].VerifyURL)

		gate := pgtest.NewCommitGate(pool, 1)
		gatedSess := newPgSessionManager(gate)

		type loginOutcome struct {
			res usersession.LoginResult
			err error
		}
		loginCh := make(chan loginOutcome, 1)
		go func() {
			res, err := gatedSess.Login(t.Context(), "race-login@example.com", "secret123")
			loginCh <- loginOutcome{res: res, err: err}
		}()
		<-gate.Reached()

		confirmCh := make(chan error, 1)
		go func() {
			_, err := svc.Confirm(t.Context(), tok)
			confirmCh <- err
		}()

		gate.Release()

		lo := <-loginCh
		if lo.err != nil {
			t.Fatalf("Login error = %v", lo.err)
		}
		if err := <-confirmCh; err != nil {
			t.Fatalf("Confirm error = %v", err)
		}
		if got := countUserRefreshTokens(t, pool, user.ID); got != 0 {
			t.Fatalf("refresh_tokens remaining = %d, want 0", got)
		}
		if _, err := sessMgr.Rotate(t.Context(), lo.res.RefreshToken); !errors.Is(err, usersession.ErrInvalidRefreshToken) {
			t.Fatalf("Rotate pre-confirm login token = %v, want ErrInvalidRefreshToken", err)
		}
	})
}

func TestIntegration_ZeroTokenOrURLLeakageInLogs(t *testing.T) {
	pool := pgtest.New(t, userSchemaDir)
	db := database.New(pool)
	user := seedUser(t, pool, "logcheck-old@example.com", "loguser", "secret123")

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sink := mail.NewMemorySink()
	svc := newPgService(pool, db, sink, logger)

	// 1. Delivery failure on RequestChange.
	sink.SetError(errors.New("mail down"))
	if _, err := svc.RequestChange(t.Context(), user.ID, "secret123", "logcheck-new@example.com"); !errors.Is(err, ErrDeliveryUnavailable) {
		t.Fatalf("expected ErrDeliveryUnavailable, got %v", err)
	}
	sink.Reset()

	// 2. Successful RequestChange + Confirm with failing previous-address notice.
	if _, err := svc.RequestChange(t.Context(), user.ID, "secret123", "logcheck-new@example.com"); err != nil {
		t.Fatal(err)
	}
	rawToken := extractToken(t, sink.Messages()[0].VerifyURL)
	tokenHash := verification.HashToken(rawToken)

	sink.SetNoticeError(errors.New("notice relay timeout"))
	if _, err := svc.Confirm(t.Context(), rawToken); err != nil {
		t.Fatalf("Confirm: %v", err)
	}

	logs := logBuf.String()
	for _, secret := range []string{rawToken, tokenHash, "/confirm-email-change", "token=", "logcheck-old@example.com", "logcheck-new@example.com"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("logs leaked %q:\n%s", secret, logs)
		}
	}
}

func TestIntegration_ConfirmVsVerificationConfirmConcurrency_NoDeadlock(t *testing.T) {
	t.Run("email-change confirm commits first then verification confirm is rejected without deadlock", func(t *testing.T) {
		pool := pgtest.New(t, userSchemaDir)
		db := database.New(pool)
		user := seedUser(t, pool, "dl1-old@example.com", "dl1user", "secret123")

		verifSink := mail.NewMemorySink()
		verifSvc := verification.NewService(pool, func(tx pgx.Tx) verification.Store { return database.New(tx) }, db, verifSink, "http://localhost:5173", nil)
		if err := verifSvc.IssueForSignup(t.Context(), user.ID, user.Email, user.Username); err != nil {
			t.Fatal(err)
		}
		verifTok := extractToken(t, verifSink.Messages()[0].VerifyURL)

		changeSink := mail.NewMemorySink()
		changeSvc := newPgService(pool, db, changeSink, nil)
		if _, err := changeSvc.RequestChange(t.Context(), user.ID, "secret123", "dl1-new@example.com"); err != nil {
			t.Fatal(err)
		}
		changeTok := extractToken(t, changeSink.Messages()[0].VerifyURL)

		gate := pgtest.NewCommitGate(pool, 1)
		gatedChange := newPgService(gate, db, changeSink, nil)

		changeErrCh := make(chan error, 1)
		go func() {
			_, err := gatedChange.Confirm(t.Context(), changeTok)
			changeErrCh <- err
		}()
		<-gate.Reached()

		verifErrCh := make(chan error, 1)
		go func() {
			verifErrCh <- verifSvc.Confirm(t.Context(), verifTok)
		}()

		gate.Release()

		if err := <-changeErrCh; err != nil {
			t.Fatalf("emailchange Confirm error = %v", err)
		}
		if err := <-verifErrCh; !errors.Is(err, verification.ErrTokenInvalid) {
			t.Fatalf("verification Confirm after email-change = %v, want verification.ErrTokenInvalid", err)
		}

		updated, err := db.GetUserByID(t.Context(), user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if updated.Email != "dl1-new@example.com" || !updated.EmailVerified {
			t.Fatalf("unexpected user state: %+v", updated)
		}
	})

	t.Run("verification confirm commits first then email-change confirm succeeds without deadlock", func(t *testing.T) {
		pool := pgtest.New(t, userSchemaDir)
		db := database.New(pool)
		user := seedUser(t, pool, "dl2-old@example.com", "dl2user", "secret123")

		verifSink := mail.NewMemorySink()
		verifSvc := verification.NewService(pool, func(tx pgx.Tx) verification.Store { return database.New(tx) }, db, verifSink, "http://localhost:5173", nil)
		if err := verifSvc.IssueForSignup(t.Context(), user.ID, user.Email, user.Username); err != nil {
			t.Fatal(err)
		}
		verifTok := extractToken(t, verifSink.Messages()[0].VerifyURL)

		changeSink := mail.NewMemorySink()
		changeSvc := newPgService(pool, db, changeSink, nil)
		if _, err := changeSvc.RequestChange(t.Context(), user.ID, "secret123", "dl2-new@example.com"); err != nil {
			t.Fatal(err)
		}
		changeTok := extractToken(t, changeSink.Messages()[0].VerifyURL)

		gate := pgtest.NewCommitGate(pool, 1)
		gatedVerif := verification.NewService(gate, func(tx pgx.Tx) verification.Store { return database.New(tx) }, db, verifSink, "http://localhost:5173", nil)

		verifErrCh := make(chan error, 1)
		go func() {
			verifErrCh <- gatedVerif.Confirm(t.Context(), verifTok)
		}()
		<-gate.Reached()

		changeErrCh := make(chan error, 1)
		go func() {
			_, err := changeSvc.Confirm(t.Context(), changeTok)
			changeErrCh <- err
		}()

		gate.Release()

		if err := <-verifErrCh; err != nil {
			t.Fatalf("verification Confirm error = %v", err)
		}
		if err := <-changeErrCh; err != nil {
			t.Fatalf("emailchange Confirm error = %v", err)
		}

		updated, err := db.GetUserByID(t.Context(), user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if updated.Email != "dl2-new@example.com" || !updated.EmailVerified {
			t.Fatalf("unexpected user state: %+v", updated)
		}
	})
}
