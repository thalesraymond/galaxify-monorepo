package fleet_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/fleet"
)

func TestNormalizeName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr error
	}{
		{
			name:  "trims surrounding whitespace",
			input: "  Nova Explorers  ",
			want:  "Nova Explorers",
		},
		{
			name:  "accepts single rune name",
			input: "X",
			want:  "X",
		},
		{
			name:  "accepts exactly 64 ASCII runes",
			input: strings.Repeat("a", 64),
			want:  strings.Repeat("a", 64),
		},
		{
			name:  "accepts exactly 64 multi-byte unicode runes",
			input: strings.Repeat("🚀", 64),
			want:  strings.Repeat("🚀", 64),
		},
		{
			name:    "rejects empty string",
			input:   "",
			wantErr: fleet.ErrInvalidInput,
		},
		{
			name:    "rejects whitespace-only string",
			input:   "   \t\n  ",
			wantErr: fleet.ErrInvalidInput,
		},
		{
			name:    "rejects 65 ASCII runes",
			input:   strings.Repeat("a", 65),
			wantErr: fleet.ErrInvalidInput,
		},
		{
			name:    "rejects 65 multi-byte unicode runes",
			input:   strings.Repeat("🚀", 65),
			wantErr: fleet.ErrInvalidInput,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := fleet.NormalizeName(tc.input)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("NormalizeName(%q) error = %v, want %v", tc.input, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeName(%q) unexpected error: %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("NormalizeName(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}
