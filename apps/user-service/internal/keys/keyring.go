package keys

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/singleflight"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
)

const (
	StatusActive     = "ACTIVE"
	StatusVerifyOnly = "VERIFY_ONLY"
	StatusRetired    = "RETIRED"
	StatusRevoked    = "REVOKED"

	DefaultOverlap            = 30 * time.Minute
	DefaultReloadInterval     = 30 * time.Second
	DefaultMinRefreshInterval = 10 * time.Second
)

// KeyringStore is the narrow database surface required to load publishable keys.
type KeyringStore interface {
	ListPublishableKeys(ctx context.Context) ([]database.JwtKey, error)
}

// BootstrapStore is the narrow database surface required for cold-start active key bootstrap.
type BootstrapStore interface {
	GetActiveSigningKey(ctx context.Context) (database.JwtKey, error)
	InsertActiveSigningKeyIfNone(ctx context.Context, arg database.InsertActiveSigningKeyIfNoneParams) (database.JwtKey, error)
}

// BootstrapActiveKey ensures an ACTIVE signing key exists in user_db.
// Concurrent cold-start replicas converge on the same ACTIVE row via the partial
// unique index on jwt_keys(status) WHERE status = 'ACTIVE'.
func BootstrapActiveKey(ctx context.Context, store BootstrapStore) (database.JwtKey, error) {
	existing, err := store.GetActiveSigningKey(ctx)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return database.JwtKey{}, fmt.Errorf("get active signing key: %w", err)
	}

	privatePEM, publicPEM, err := auth.GeneratePrivatePublicKeyPair()
	if err != nil {
		return database.JwtKey{}, fmt.Errorf("generate signing keypair: %w", err)
	}

	inserted, err := store.InsertActiveSigningKeyIfNone(ctx, database.InsertActiveSigningKeyIfNoneParams{
		Kid:        uuid.New().String(),
		PrivateKey: privatePEM,
		PublicKey:  publicPEM,
	})
	if err == nil {
		return inserted, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return database.JwtKey{}, fmt.Errorf("insert active signing key: %w", err)
	}

	// Another replica won the cold-start race; load its ACTIVE key.
	winner, err := store.GetActiveSigningKey(ctx)
	if err != nil {
		return database.JwtKey{}, fmt.Errorf("get active signing key after conflict: %w", err)
	}
	return winner, nil
}

type keyringEntry struct {
	pub         ed25519.PublicKey
	jwk         auth.JWK
	verifyUntil *time.Time
}

// Keyring maintains an in-memory view of the ACTIVE signing key and all
// publishable verification keys (ACTIVE + non-expired VERIFY_ONLY), reloading
// from user_db on a bounded interval and on unknown-kid verification misses.
type Keyring struct {
	store  KeyringStore
	logger *slog.Logger

	mu                 sync.RWMutex
	activeKID          string
	activePriv         ed25519.PrivateKey
	keys               map[string]keyringEntry
	orderedKIDs        []string
	lastReloadAttempt  time.Time
	lastReloadErr      error
	minRefreshInterval time.Duration
	reloadInterval     time.Duration
	nowFn              func() time.Time

	group singleflight.Group
}

// NewKeyring creates a Keyring backed by store. Call Reload before serving traffic.
func NewKeyring(store KeyringStore, logger *slog.Logger) *Keyring {
	if logger == nil {
		logger = slog.Default()
	}
	return &Keyring{
		store:              store,
		logger:             logger,
		keys:               make(map[string]keyringEntry),
		minRefreshInterval: DefaultMinRefreshInterval,
		reloadInterval:     DefaultReloadInterval,
		nowFn:              time.Now,
	}
}

// SetReloadInterval overrides the periodic background reload interval.
func (k *Keyring) SetReloadInterval(d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.reloadInterval = d
}

// SetMinRefreshInterval overrides the cooldown between on-demand miss reloads.
func (k *Keyring) SetMinRefreshInterval(d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.minRefreshInterval = d
}

func (k *Keyring) now() time.Time {
	if k.nowFn != nil {
		return k.nowFn()
	}
	return time.Now()
}

// Reload fetches publishable keys from user_db and atomically replaces the
// in-memory keyring. On transient DB errors, it logs the error and preserves
// the last-known-good in-memory keyring.
func (k *Keyring) Reload(ctx context.Context) error {
	rows, err := k.store.ListPublishableKeys(ctx)
	if err != nil {
		k.mu.Lock()
		k.lastReloadAttempt = k.now()
		k.lastReloadErr = err
		k.mu.Unlock()
		k.logger.Error("failed to reload signing keyring; keeping last-known-good keyring", "error", err)
		return err
	}

	var (
		newActiveKID  string
		newActivePriv ed25519.PrivateKey
	)
	newKeys := make(map[string]keyringEntry, len(rows))
	newOrder := make([]string, 0, len(rows))

	for _, row := range rows {
		pub, err := auth.LoadPublicKey(row.PublicKey)
		if err != nil {
			k.logger.Warn("skipping invalid signing key public key", "kid", row.Kid, "error", err)
			continue
		}

		if row.Status == StatusActive {
			if len(row.PrivateKey) == 0 {
				k.logger.Warn("active signing key missing private key", "kid", row.Kid)
				continue
			}
			priv, _, err := auth.LoadPrivatePublicKeyPair(row.PrivateKey)
			if err != nil {
				k.logger.Warn("failed to parse active signing key", "kid", row.Kid, "error", err)
				continue
			}
			newActiveKID = row.Kid
			newActivePriv = priv
		}

		jwk, err := auth.PublicKeyToJWK(pub, row.Kid)
		if err != nil {
			k.logger.Warn("failed to convert public key to JWK", "kid", row.Kid, "error", err)
			continue
		}

		var verifyUntil *time.Time
		if row.Status == StatusVerifyOnly && row.VerifyUntil.Valid {
			t := row.VerifyUntil.Time
			verifyUntil = &t
		}

		newKeys[row.Kid] = keyringEntry{
			pub:         pub,
			jwk:         jwk,
			verifyUntil: verifyUntil,
		}
		newOrder = append(newOrder, row.Kid)
	}

	if newActiveKID == "" || len(newActivePriv) == 0 {
		err := errors.New("no valid ACTIVE signing key in publishable keyring")
		k.mu.Lock()
		k.lastReloadAttempt = k.now()
		k.lastReloadErr = err
		k.mu.Unlock()
		k.logger.Error("failed to reload signing keyring; keeping last-known-good keyring", "error", err)
		return err
	}

	k.mu.Lock()
	k.activeKID = newActiveKID
	k.activePriv = newActivePriv
	k.keys = newKeys
	k.orderedKIDs = newOrder
	k.lastReloadAttempt = k.now()
	k.lastReloadErr = nil
	k.mu.Unlock()

	return nil
}

// StartPeriodicReload refreshes the keyring on reloadInterval until ctx is cancelled.
func (k *Keyring) StartPeriodicReload(ctx context.Context) {
	k.mu.RLock()
	interval := k.reloadInterval
	k.mu.RUnlock()
	if interval <= 0 {
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = k.Reload(ctx)
		}
	}
}

// SigningKey returns the current ACTIVE Ed25519 private key and its kid.
func (k *Keyring) SigningKey() (ed25519.PrivateKey, string, error) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	if k.activeKID == "" || len(k.activePriv) == 0 {
		return nil, "", errors.New("no active signing key loaded")
	}
	return k.activePriv, k.activeKID, nil
}

// JWKs returns all currently publishable JWKs (ACTIVE and non-expired VERIFY_ONLY).
func (k *Keyring) JWKs() ([]auth.JWK, error) {
	k.mu.RLock()
	defer k.mu.RUnlock()

	now := k.now()
	jwks := make([]auth.JWK, 0, len(k.orderedKIDs))
	for _, kid := range k.orderedKIDs {
		entry, ok := k.keys[kid]
		if !ok {
			continue
		}
		if entry.verifyUntil != nil && !entry.verifyUntil.After(now) {
			continue
		}
		jwks = append(jwks, entry.jwk)
	}
	return jwks, nil
}

// GetKey implements auth.JWKSCache for user-service's self-verification middleware.
// On an unknown kid, it triggers a cooldown-bounded singleflight reload from user_db.
func (k *Keyring) GetKey(ctx context.Context, kid string) (crypto.PublicKey, error) {
	now := k.now()
	k.mu.RLock()
	entry, ok := k.keys[kid]
	valid := ok && (entry.verifyUntil == nil || entry.verifyUntil.After(now))
	k.mu.RUnlock()
	if valid {
		return entry.pub, nil
	}

	_, err, _ := k.group.Do("keyring_reload", func() (any, error) {
		now := k.now()
		k.mu.RLock()
		entry, ok := k.keys[kid]
		valid := ok && (entry.verifyUntil == nil || entry.verifyUntil.After(now))
		cooldownActive := k.minRefreshInterval > 0 && !k.lastReloadAttempt.IsZero() && now.Sub(k.lastReloadAttempt) < k.minRefreshInterval
		k.mu.RUnlock()

		if valid || cooldownActive {
			return nil, nil
		}
		return nil, k.Reload(ctx)
	})
	now = k.now()
	k.mu.RLock()
	entry, ok = k.keys[kid]
	valid = ok && (entry.verifyUntil == nil || entry.verifyUntil.After(now))
	lastErr := k.lastReloadErr
	k.mu.RUnlock()
	if valid {
		return entry.pub, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reload signing keyring: %w", err)
	}
	if lastErr != nil {
		return nil, fmt.Errorf("reload signing keyring: %w", lastErr)
	}
	return nil, auth.ErrUnknownKeyID
}
