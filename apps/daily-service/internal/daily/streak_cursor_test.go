package daily

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestStreakCursorRoundTrip(t *testing.T) {
	original := StreakCursor{
		IsDeleted:     false,
		CurrentStreak: 5,
		BestStreak:    12,
		DailyID:       uuid.MustParse("6ba7b810-9dad-11d1-80b4-00c04fd430c8"),
	}

	token := encodeStreakCursor(original)
	if token == "" {
		t.Fatalf("encodeStreakCursor() returned empty token")
	}

	decoded, err := decodeStreakCursor(token)
	if err != nil {
		t.Fatalf("decodeStreakCursor() error = %v", err)
	}
	if decoded != original {
		t.Fatalf("decoded = %+v, want %+v", decoded, original)
	}
}

func TestDecodeStreakCursorRejectsTamperedAndCrossEndpointTokens(t *testing.T) {
	valid := encodeStreakCursor(StreakCursor{
		IsDeleted:     true,
		CurrentStreak: 0,
		BestStreak:    4,
		DailyID:       uuid.MustParse("6ba7b810-9dad-11d1-80b4-00c04fd430c8"),
	})

	payloadOf := func(token string) string {
		payload, _, _ := strings.Cut(token, ".")
		return payload
	}
	macOf := func(token string) string {
		_, mac, _ := strings.Cut(token, ".")
		return mac
	}
	rawPayload := func(value any) string {
		payload, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		return base64.RawURLEncoding.EncodeToString(payload)
	}
	signedPayload := func(value any) string {
		payload := rawPayload(value)
		return payload + "." + defaultStreakCursorCodec.sign(payload)
	}

	validPayload := map[string]any{
		"v":    1,
		"del":  false,
		"cur":  3,
		"best": 5,
		"id":   "6ba7b810-9dad-11d1-80b4-00c04fd430c8",
	}

	historyToken := encodeHistoryCursor(HistoryCursor{
		DueDate:    time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC),
		ArchivedAt: time.Date(2026, 9, 15, 11, 0, 0, 0, time.UTC),
		ID:         uuid.MustParse("6ba7b810-9dad-11d1-80b4-00c04fd430c8"),
	})

	tests := []struct {
		name  string
		token string
	}{
		{name: "empty", token: ""},
		{name: "not base64", token: "!!!not-base64!!!"},
		{name: "payload without mac", token: payloadOf(valid)},
		{name: "mac without payload", token: "." + macOf(valid)},
		{name: "unsigned raw payload", token: rawPayload(validPayload)},
		{name: "history cursor token rejected by streak decoder", token: historyToken},
		{
			name:  "tampered payload keeps stale mac",
			token: rawPayload(map[string]any{"v": 1, "del": false, "cur": 99, "best": 99, "id": uuid.New().String()}) + "." + macOf(valid),
		},
		{
			name: "signed with different key",
			token: newStreakCursorCodec([]byte("other-secret")).
				encode(StreakCursor{IsDeleted: false, CurrentStreak: 1, BestStreak: 1, DailyID: uuid.New()}),
		},
		{name: "wrong version", token: signedPayload(map[string]any{"v": 2, "del": false, "cur": 1, "best": 1, "id": validPayload["id"]})},
		{name: "unknown field", token: signedPayload(map[string]any{"v": 1, "del": false, "cur": 1, "best": 1, "id": validPayload["id"], "x": true})},
		{name: "negative current streak", token: signedPayload(map[string]any{"v": 1, "del": false, "cur": -1, "best": 1, "id": validPayload["id"]})},
		{name: "negative best streak", token: signedPayload(map[string]any{"v": 1, "del": false, "cur": 0, "best": -2, "id": validPayload["id"]})},
		{name: "invalid id", token: signedPayload(map[string]any{"v": 1, "del": false, "cur": 1, "best": 1, "id": "not-a-uuid"})},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := decodeStreakCursor(tt.token); !errors.Is(err, ErrInvalidStreakCursor) {
				t.Fatalf("decodeStreakCursor() error = %v, want ErrInvalidStreakCursor", err)
			}
		})
	}
}

func TestEncodeStreakCursorIsOpaque(t *testing.T) {
	cursor := StreakCursor{
		IsDeleted:     false,
		CurrentStreak: 7,
		BestStreak:    14,
		DailyID:       uuid.MustParse("6ba7b810-9dad-11d1-80b4-00c04fd430c8"),
	}
	token := encodeStreakCursor(cursor)
	if strings.Contains(token, cursor.DailyID.String()) {
		t.Errorf("token %q leaks raw daily id", token)
	}
	if strings.ContainsAny(token, "+/=") {
		t.Errorf("token %q is not URL-safe base64", token)
	}
}
