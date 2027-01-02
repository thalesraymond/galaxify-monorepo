// Package account owns Player Account identity and lifecycle operations.
package account

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
)

var (
	// ErrNotFound reports that the requested Player Account does not exist.
	ErrNotFound = errors.New("account not found")
	// ErrEmailTaken reports that another Player Account already owns the email.
	ErrEmailTaken = errors.New("email already registered")
	// ErrUsernameTaken reports that another Player Account already owns the username.
	ErrUsernameTaken = errors.New("username already taken")
	// ErrInvalidCredentials reports that the supplied password did not match the account.
	ErrInvalidCredentials = errors.New("invalid credentials")
)

// Account is a Player Account's externally visible identity state.
type Account struct {
	ID              uuid.UUID
	Email           string
	Username        string
	EmailVerified   bool
	EmailVerifiedAt *time.Time
	PendingEmail    *string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// RegisterInput carries the fields needed to create a new Player Account.
type RegisterInput struct {
	Email    string
	Username string
	Password string
}

// Manager executes Player Account lifecycle operations.
type Manager interface {
	Get(ctx context.Context, userID uuid.UUID) (Account, error)
	Register(ctx context.Context, input RegisterInput) (Account, error)
	UpdateUsername(ctx context.Context, userID uuid.UUID, username string) (Account, error)
	Delete(ctx context.Context, userID uuid.UUID, password string) error
}

// Store is the narrow database surface required by the account manager.
// *database.Queries satisfies it directly.
type Store interface {
	InsertUser(ctx context.Context, arg database.InsertUserParams) (database.User, error)
	GetUserByID(ctx context.Context, id pgtype.UUID) (database.User, error)
	UpdateUserUsername(ctx context.Context, arg database.UpdateUserUsernameParams) (database.User, error)
	DeleteUserByID(ctx context.Context, id pgtype.UUID) error
	InsertOutbox(ctx context.Context, arg database.InsertOutboxParams) error
	GetActiveEmailChangeRequestForUser(ctx context.Context, arg database.GetActiveEmailChangeRequestForUserParams) (database.EmailChangeRequest, error)
}

var hashPassword = auth.HashPassword

var _ Store = (*database.Queries)(nil)

type manager struct {
	store        Store
	txStarter    events.TxStarter
	storeFactory func(tx pgx.Tx) Store
}

// NewManager constructs the Player Account lifecycle manager.
func NewManager(store Store, txStarter events.TxStarter, storeFactory func(tx pgx.Tx) Store) Manager {
	return &manager{
		store:        store,
		txStarter:    txStarter,
		storeFactory: storeFactory,
	}
}

// Get retrieves a Player Account by ID.
func (m *manager) Get(ctx context.Context, userID uuid.UUID) (Account, error) {
	pgID := pgtype.UUID{Bytes: userID, Valid: true}
	user, err := m.store.GetUserByID(ctx, pgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Account{}, ErrNotFound
		}
		return Account{}, fmt.Errorf("get account: %w", err)
	}
	pendingEmail, err := m.lookupPendingEmail(ctx, pgID)
	if err != nil {
		return Account{}, fmt.Errorf("get pending email: %w", err)
	}
	acc := accountFromDatabase(user)
	acc.PendingEmail = pendingEmail
	return acc, nil
}

// Register creates a new Player Account and stages the user.created outbox
// event in the same database transaction. Password hashing runs before opening
// the transaction so CPU-intensive Argon2id work does not hold a DB connection.
func (m *manager) Register(ctx context.Context, input RegisterInput) (Account, error) {
	email := strings.ToLower(strings.TrimSpace(input.Email))

	passwordHash, err := hashPassword(input.Password)
	if err != nil {
		return Account{}, fmt.Errorf("hash password: %w", err)
	}

	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return Account{}, fmt.Errorf("begin registration transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.storeFactory(tx)
	user, err := store.InsertUser(ctx, database.InsertUserParams{
		ID:           pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Email:        email,
		Username:     input.Username,
		PasswordHash: passwordHash,
	})
	if err != nil {
		if domainErr, ok := mapUniqueConstraintError(err); ok {
			return Account{}, domainErr
		}
		return Account{}, fmt.Errorf("insert account: %w", err)
	}

	acc := accountFromDatabase(user)
	if err := insertOutboxEvent(ctx, store, userCreatedEventType, events.UserCreated{
		Version:  1,
		UserID:   acc.ID.String(),
		Email:    acc.Email,
		Username: acc.Username,
	}); err != nil {
		return Account{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return Account{}, fmt.Errorf("commit registration transaction: %w", err)
	}
	return acc, nil
}

// UpdateUsername updates a Player Account's username.
func (m *manager) UpdateUsername(ctx context.Context, userID uuid.UUID, username string) (Account, error) {
	pgID := pgtype.UUID{Bytes: userID, Valid: true}
	user, err := m.store.UpdateUserUsername(ctx, database.UpdateUserUsernameParams{
		Username: username,
		ID:       pgID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Account{}, ErrNotFound
		}
		if domainErr, ok := mapUniqueConstraintError(err); ok {
			return Account{}, domainErr
		}
		return Account{}, fmt.Errorf("update account username: %w", err)
	}
	pendingEmail, err := m.lookupPendingEmail(ctx, pgID)
	if err != nil {
		return Account{}, fmt.Errorf("get pending email: %w", err)
	}
	acc := accountFromDatabase(user)
	acc.PendingEmail = pendingEmail
	return acc, nil
}

func (m *manager) lookupPendingEmail(ctx context.Context, userID pgtype.UUID) (*string, error) {
	req, err := m.store.GetActiveEmailChangeRequestForUser(ctx, database.GetActiveEmailChangeRequestForUserParams{
		UserID:    userID,
		ExpiresAt: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	email := req.NewEmail
	return &email, nil
}

// Delete verifies the supplied password outside the database transaction, then
// deletes the Player Account and stages the user.deleted outbox event
// atomically.
func (m *manager) Delete(ctx context.Context, userID uuid.UUID, password string) error {
	pgID := pgtype.UUID{Bytes: userID, Valid: true}

	user, err := m.store.GetUserByID(ctx, pgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("get account for deletion: %w", err)
	}

	match, err := auth.ComparePasswordAndHash(password, user.PasswordHash)
	if err != nil {
		return fmt.Errorf("compare password: %w", err)
	}
	if !match {
		return ErrInvalidCredentials
	}

	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin deletion transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.storeFactory(tx)
	if err := store.DeleteUserByID(ctx, pgID); err != nil {
		return fmt.Errorf("delete account: %w", err)
	}

	if err := insertOutboxEvent(ctx, store, userDeletedEventType, events.UserDeleted{
		Version: 1,
		UserID:  userID.String(),
	}); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit deletion transaction: %w", err)
	}
	return nil
}

func accountFromDatabase(user database.User) Account {
	var verifiedAt *time.Time
	if user.EmailVerifiedAt.Valid {
		t := user.EmailVerifiedAt.Time
		verifiedAt = &t
	}
	return Account{
		ID:              uuid.UUID(user.ID.Bytes),
		Email:           user.Email,
		Username:        user.Username,
		EmailVerified:   user.EmailVerified,
		EmailVerifiedAt: verifiedAt,
		CreatedAt:       user.CreatedAt.Time,
		UpdatedAt:       user.UpdatedAt.Time,
	}
}

func mapUniqueConstraintError(err error) (error, bool) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		switch pgErr.ConstraintName {
		case "users_email_key", "users_email_lower_idx":
			return ErrEmailTaken, true
		case "users_username_lower_idx":
			return ErrUsernameTaken, true
		}
	}
	return nil, false
}
