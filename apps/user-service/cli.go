package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/keys"
)

type keyOperator interface {
	Rotate(ctx context.Context, overlap time.Duration) (keys.RotateResult, error)
	Revoke(ctx context.Context, opts keys.RevokeOptions) (keys.RevokeResult, error)
	Status(ctx context.Context) ([]database.ListSigningKeyStatusesRow, error)
}

func runKeysCLI(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: user-service keys <rotate|revoke|status> [flags]")
	}

	_ = godotenv.Load()
	dbURL := envOr("DATABASE_URL", defaultDatabaseURL)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping postgres: %w", err)
	}

	op := keys.NewOperator(pool, database.New(pool))
	return executeKeysCommand(ctx, args, op, out)
}

func executeKeysCommand(ctx context.Context, args []string, op keyOperator, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: user-service keys <rotate|revoke|status> [flags]")
	}

	subcmd := args[0]
	rest := args[1:]

	switch subcmd {
	case "rotate":
		fs := flag.NewFlagSet("rotate", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		overlap := fs.Duration("overlap", keys.DefaultOverlap, "verification overlap duration (must be > 15m)")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("unexpected arguments: %v", fs.Args())
		}
		res, err := op.Rotate(ctx, *overlap)
		if err != nil {
			return err
		}
		if res.PreviousKID != "" {
			fmt.Fprintf(out, "rotated active key: new_kid=%s previous_kid=%s verify_until=%s\n",
				res.NewKID, res.PreviousKID, res.VerifyUntil.UTC().Format(time.RFC3339))
		} else {
			fmt.Fprintf(out, "activated key: new_kid=%s\n", res.NewKID)
		}
		return nil

	case "revoke":
		fs := flag.NewFlagSet("revoke", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		kid := fs.String("kid", "", "kid of the signing key to revoke")
		active := fs.Bool("active", false, "revoke the current ACTIVE signing key and activate a replacement")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("unexpected arguments: %v", fs.Args())
		}
		res, err := op.Revoke(ctx, keys.RevokeOptions{KID: *kid, Active: *active})
		if err != nil {
			return err
		}
		if res.AlreadyRevoked {
			fmt.Fprintf(out, "key already revoked: kid=%s\n", res.RevokedKID)
			return nil
		}
		if res.ReplacementKID != "" {
			fmt.Fprintf(out, "revoked key: kid=%s previous_status=%s replacement_active_kid=%s\n",
				res.RevokedKID, res.PreviousStatus, res.ReplacementKID)
		} else {
			fmt.Fprintf(out, "revoked key: kid=%s previous_status=%s\n",
				res.RevokedKID, res.PreviousStatus)
		}
		return nil

	case "status":
		fs := flag.NewFlagSet("status", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("unexpected arguments: %v", fs.Args())
		}
		rows, err := op.Status(ctx)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			fmt.Fprintln(out, "no signing keys found")
			return nil
		}
		for _, row := range rows {
			verifyUntil := "-"
			if row.VerifyUntil.Valid {
				verifyUntil = row.VerifyUntil.Time.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(out, "kid=%s status=%s created_at=%s verify_until=%s updated_at=%s\n",
				row.Kid,
				row.Status,
				row.CreatedAt.Time.UTC().Format(time.RFC3339),
				verifyUntil,
				row.UpdatedAt.Time.UTC().Format(time.RFC3339),
			)
		}
		return nil

	default:
		return fmt.Errorf("unknown keys subcommand %q (expected rotate, revoke, or status)", subcmd)
	}
}

func init() {
	_ = os.Stderr
}
