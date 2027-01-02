package daily

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"

	"github.com/google/uuid"
)

const streakCursorVersion = 1
const streakCursorMACPrefix = "streak:"

// streakCursorPayload is the private representation of a StreakCursor.
type streakCursorPayload struct {
	Version       int    `json:"v"`
	IsDeleted     bool   `json:"del"`
	CurrentStreak int    `json:"cur"`
	BestStreak    int    `json:"best"`
	DailyID       string `json:"id"`
}

// streakCursorCodec encodes and verifies opaque continuation tokens for
// GET /dailies/streaks. Domain separation in the MAC ensures history cursors
// cannot be replayed as streak cursors even when sharing a signing secret.
type streakCursorCodec struct {
	key []byte
}

func newStreakCursorCodec(key []byte) streakCursorCodec {
	if len(key) == 0 {
		key = defaultHistoryCursorSigningKey
	}
	return streakCursorCodec{key: key}
}

var defaultStreakCursorCodec = newStreakCursorCodec(nil)

func (c streakCursorCodec) encode(cursor StreakCursor) string {
	payload := streakCursorPayload{
		Version:       streakCursorVersion,
		IsDeleted:     cursor.IsDeleted,
		CurrentStreak: cursor.CurrentStreak,
		BestStreak:    cursor.BestStreak,
		DailyID:       cursor.DailyID.String(),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	payloadToken := base64.RawURLEncoding.EncodeToString(encoded)
	return payloadToken + "." + c.sign(payloadToken)
}

func (c streakCursorCodec) decode(raw string) (StreakCursor, error) {
	payloadToken, macToken, ok := strings.Cut(raw, ".")
	if !ok || payloadToken == "" || macToken == "" {
		return StreakCursor{}, ErrInvalidStreakCursor
	}
	if !hmac.Equal([]byte(c.sign(payloadToken)), []byte(macToken)) {
		return StreakCursor{}, ErrInvalidStreakCursor
	}

	decoded, err := base64.RawURLEncoding.DecodeString(payloadToken)
	if err != nil {
		return StreakCursor{}, ErrInvalidStreakCursor
	}

	var payload streakCursorPayload
	decoder := json.NewDecoder(bytes.NewReader(decoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return StreakCursor{}, ErrInvalidStreakCursor
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return StreakCursor{}, ErrInvalidStreakCursor
	}
	if payload.Version != streakCursorVersion {
		return StreakCursor{}, ErrInvalidStreakCursor
	}
	if payload.CurrentStreak < 0 || payload.BestStreak < 0 {
		return StreakCursor{}, ErrInvalidStreakCursor
	}
	dailyID, err := uuid.Parse(payload.DailyID)
	if err != nil {
		return StreakCursor{}, ErrInvalidStreakCursor
	}

	return StreakCursor{
		IsDeleted:     payload.IsDeleted,
		CurrentStreak: payload.CurrentStreak,
		BestStreak:    payload.BestStreak,
		DailyID:       dailyID,
	}, nil
}

func (c streakCursorCodec) sign(payloadToken string) string {
	mac := hmac.New(sha256.New, c.key)
	_, _ = mac.Write([]byte(streakCursorMACPrefix))
	_, _ = mac.Write([]byte(payloadToken))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func encodeStreakCursor(cursor StreakCursor) string {
	return defaultStreakCursorCodec.encode(cursor)
}

func decodeStreakCursor(raw string) (StreakCursor, error) {
	return defaultStreakCursorCodec.decode(raw)
}
