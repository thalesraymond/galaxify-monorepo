package keys

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
)

// TxBeginner abstracts pgxpool.Pool.Begin for transactional operator commands.
type TxBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Operator executes transactional signing-key lifecycle commands against user_db.
type Operator struct {
	pool    TxBeginner
	queries database.Querier
	nowFn   func() time.Time
}

// NewOperator creates an Operator backed by pool and queries.
func NewOperator(pool TxBeginner, queries database.Querier) *Operator {
	return &Operator{
		pool:    pool,
		queries: queries,
		nowFn:   time.Now,
	}
}

func (o *Operator) now() time.Time {
	if o.nowFn != nil {
		return o.nowFn()
	}
	return time.Now()
}

// ValidateOverlap ensures the overlap window is strictly greater than AccessTokenLifetime.
func ValidateOverlap(overlap time.Duration) error {
	if overlap <= auth.AccessTokenLifetime {
		return fmt.Errorf("overlap (%s) must be strictly greater than access token lifetime (%s)", overlap, auth.AccessTokenLifetime)
	}
	return nil
}

// RotateResult describes the outcome of a key rotation without exposing key material.
type RotateResult struct {
	NewKID      string
	PreviousKID string
	VerifyUntil time.Time
}

// Rotate atomically sweeps expired VERIFY_ONLY keys to RETIRED, demotes the
// current ACTIVE key to VERIFY_ONLY with private_key = NULL, and activates a
// fresh Ed25519 ACTIVE key.
func (o *Operator) Rotate(ctx context.Context, overlap time.Duration) (RotateResult, error) {
	if err := ValidateOverlap(overlap); err != nil {
		return RotateResult{}, err
	}

	tx, err := o.pool.Begin(ctx)
	if err != nil {
		return RotateResult{}, fmt.Errorf("begin rotate tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q := database.New(tx)

	if err := q.SweepExpiredVerifyOnlyKeys(ctx); err != nil {
		return RotateResult{}, fmt.Errorf("sweep expired verify_only keys: %w", err)
	}

	verifyUntil := o.now().UTC().Add(overlap)
	var previousKID string
	demoted, err := q.DemoteActiveKeyToVerifyOnly(ctx, pgtype.Timestamptz{
		Time:  verifyUntil,
		Valid: true,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return RotateResult{}, fmt.Errorf("demote active key: %w", err)
	}
	if err == nil {
		previousKID = demoted.Kid
	}

	privatePEM, publicPEM, err := auth.GeneratePrivatePublicKeyPair()
	if err != nil {
		return RotateResult{}, fmt.Errorf("generate replacement keypair: %w", err)
	}

	created, err := q.InsertActiveSigningKey(ctx, database.InsertActiveSigningKeyParams{
		Kid:        uuid.New().String(),
		PrivateKey: privatePEM,
		PublicKey:  publicPEM,
	})
	if err != nil {
		return RotateResult{}, fmt.Errorf("insert new active key: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return RotateResult{}, fmt.Errorf("commit rotate tx: %w", err)
	}

	return RotateResult{
		NewKID:      created.Kid,
		PreviousKID: previousKID,
		VerifyUntil: verifyUntil,
	}, nil
}

// RevokeOptions selects which key to revoke. Exactly one of KID or Active must be set.
type RevokeOptions struct {
	KID    string
	Active bool
}

// RevokeResult describes the outcome of a key revocation without exposing key material.
type RevokeResult struct {
	RevokedKID     string
	PreviousStatus string
	ReplacementKID string
	AlreadyRevoked bool
}

// Revoke atomically transitions the target key to REVOKED with private_key = NULL.
// If the revoked key was ACTIVE, a replacement ACTIVE key is generated and activated
// in the same transaction. Refresh tokens are intentionally left untouched.
func (o *Operator) Revoke(ctx context.Context, opts RevokeOptions) (RevokeResult, error) {
	if (opts.KID == "" && !opts.Active) || (opts.KID != "" && opts.Active) {
		return RevokeResult{}, errors.New("specify exactly one of --kid or --active")
	}

	tx, err := o.pool.Begin(ctx)
	if err != nil {
		return RevokeResult{}, fmt.Errorf("begin revoke tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q := database.New(tx)

	if err := q.SweepExpiredVerifyOnlyKeys(ctx); err != nil {
		return RevokeResult{}, fmt.Errorf("sweep expired verify_only keys: %w", err)
	}

	var target database.JwtKey
	if opts.Active {
		target, err = q.GetActiveSigningKeyForUpdate(ctx)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return RevokeResult{}, errors.New("no active signing key found")
			}
			return RevokeResult{}, fmt.Errorf("get active signing key: %w", err)
		}
	} else {
		target, err = q.GetSigningKeyByKidForUpdate(ctx, opts.KID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return RevokeResult{}, fmt.Errorf("signing key %q not found", opts.KID)
			}
			return RevokeResult{}, fmt.Errorf("get signing key %q: %w", opts.KID, err)
		}
	}

	if target.Status == StatusRevoked {
		if err := tx.Commit(ctx); err != nil {
			return RevokeResult{}, fmt.Errorf("commit revoke tx: %w", err)
		}
		return RevokeResult{
			RevokedKID:     target.Kid,
			PreviousStatus: target.Status,
			AlreadyRevoked: true,
		}, nil
	}

	if _, err := q.RevokeKeyByKid(ctx, target.Kid); err != nil {
		return RevokeResult{}, fmt.Errorf("revoke signing key %q: %w", target.Kid, err)
	}

	var replacementKID string
	if target.Status == StatusActive {
		privatePEM, publicPEM, err := auth.GeneratePrivatePublicKeyPair()
		if err != nil {
			return RevokeResult{}, fmt.Errorf("generate replacement keypair: %w", err)
		}
		created, err := q.InsertActiveSigningKey(ctx, database.InsertActiveSigningKeyParams{
			Kid:        uuid.New().String(),
			PrivateKey: privatePEM,
			PublicKey:  publicPEM,
		})
		if err != nil {
			return RevokeResult{}, fmt.Errorf("insert replacement active key: %w", err)
		}
		replacementKID = created.Kid
	}

	if err := tx.Commit(ctx); err != nil {
		return RevokeResult{}, fmt.Errorf("commit revoke tx: %w", err)
	}

	return RevokeResult{
		RevokedKID:     target.Kid,
		PreviousStatus: target.Status,
		ReplacementKID: replacementKID,
	}, nil
}

// Status returns a read-only summary of all signing keys without private key material.
func (o *Operator) Status(ctx context.Context) ([]database.ListSigningKeyStatusesRow, error) {
	return o.queries.ListSigningKeyStatuses(ctx)
}
