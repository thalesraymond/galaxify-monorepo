package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/keys"
)

type mockKeyOperator struct {
	rotateFn func(ctx context.Context, overlap time.Duration) (keys.RotateResult, error)
	revokeFn func(ctx context.Context, opts keys.RevokeOptions) (keys.RevokeResult, error)
	statusFn func(ctx context.Context) ([]database.ListSigningKeyStatusesRow, error)
}

func (m *mockKeyOperator) Rotate(ctx context.Context, overlap time.Duration) (keys.RotateResult, error) {
	return m.rotateFn(ctx, overlap)
}

func (m *mockKeyOperator) Revoke(ctx context.Context, opts keys.RevokeOptions) (keys.RevokeResult, error) {
	return m.revokeFn(ctx, opts)
}

func (m *mockKeyOperator) Status(ctx context.Context) ([]database.ListSigningKeyStatusesRow, error) {
	return m.statusFn(ctx)
}

func TestExecuteKeysCommand(t *testing.T) {
	t.Parallel()

	t.Run("rotate defaults to 30m and prints secret-free output", func(t *testing.T) {
		t.Parallel()
		var gotOverlap time.Duration
		op := &mockKeyOperator{
			rotateFn: func(ctx context.Context, overlap time.Duration) (keys.RotateResult, error) {
				gotOverlap = overlap
				return keys.RotateResult{
					NewKID:      "kid-new",
					PreviousKID: "kid-old",
					VerifyUntil: time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC),
				}, nil
			},
		}

		var out bytes.Buffer
		if err := executeKeysCommand(context.Background(), []string{"rotate"}, op, &out); err != nil {
			t.Fatalf("executeKeysCommand error = %v", err)
		}
		if gotOverlap != 30*time.Minute {
			t.Errorf("overlap = %v, want 30m", gotOverlap)
		}
		s := out.String()
		if !strings.Contains(s, "new_kid=kid-new") || !strings.Contains(s, "previous_kid=kid-old") {
			t.Errorf("unexpected output: %q", s)
		}
		if strings.Contains(s, "PRIVATE KEY") {
			t.Errorf("output leaked private key material: %q", s)
		}
	})

	t.Run("revoke --active prints replacement kid without secrets", func(t *testing.T) {
		t.Parallel()
		var gotOpts keys.RevokeOptions
		op := &mockKeyOperator{
			revokeFn: func(ctx context.Context, opts keys.RevokeOptions) (keys.RevokeResult, error) {
				gotOpts = opts
				return keys.RevokeResult{
					RevokedKID:     "kid-compromised",
					PreviousStatus: keys.StatusActive,
					ReplacementKID: "kid-replacement",
				}, nil
			},
		}

		var out bytes.Buffer
		if err := executeKeysCommand(context.Background(), []string{"revoke", "--active"}, op, &out); err != nil {
			t.Fatalf("executeKeysCommand error = %v", err)
		}
		if !gotOpts.Active || gotOpts.KID != "" {
			t.Errorf("unexpected opts: %+v", gotOpts)
		}
		s := out.String()
		if !strings.Contains(s, "kid=kid-compromised") || !strings.Contains(s, "replacement_active_kid=kid-replacement") {
			t.Errorf("unexpected output: %q", s)
		}
	})

	t.Run("status prints non-secret summary", func(t *testing.T) {
		t.Parallel()
		ts := pgtype.Timestamptz{Time: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), Valid: true}
		op := &mockKeyOperator{
			statusFn: func(ctx context.Context) ([]database.ListSigningKeyStatusesRow, error) {
				return []database.ListSigningKeyStatusesRow{
					{Kid: "kid-1", Status: keys.StatusActive, CreatedAt: ts, UpdatedAt: ts},
				}, nil
			},
		}

		var out bytes.Buffer
		if err := executeKeysCommand(context.Background(), []string{"status"}, op, &out); err != nil {
			t.Fatalf("executeKeysCommand error = %v", err)
		}
		s := out.String()
		if !strings.Contains(s, "kid=kid-1") || !strings.Contains(s, "status=ACTIVE") {
			t.Errorf("unexpected output: %q", s)
		}
	})
}
