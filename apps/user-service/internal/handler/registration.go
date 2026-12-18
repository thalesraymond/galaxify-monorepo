package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/ratelimit"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

var (
	emailRegex    = regexp.MustCompile(`^[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}$`)
	usernameRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]{3,30}$`)
)

const userCreatedEventType = "user.created"

// RegistrationStore is the narrow database surface used by RegistrationHandler.
type RegistrationStore interface {
	InsertUser(ctx context.Context, arg database.InsertUserParams) (database.User, error)
	InsertOutbox(ctx context.Context, arg database.InsertOutboxParams) error
}

// SignupVerifier issues an initial email verification challenge after signup.
type SignupVerifier interface {
	IssueForSignup(ctx context.Context, userID pgtype.UUID, email, username string) error
}

// RegistrationHandler handles user registration.
type RegistrationHandler struct {
	txStarter    events.TxStarter
	storeFactory func(tx pgx.Tx) RegistrationStore
	tokenIssuer  *TokenIssuer
	verifier     SignupVerifier
	rateLimiter  *ratelimit.IPLimiter
	logger       *slog.Logger
}

// NewRegistrationHandler creates a RegistrationHandler.
func NewRegistrationHandler(
	txStarter events.TxStarter,
	storeFactory func(tx pgx.Tx) RegistrationStore,
	tokenIssuer *TokenIssuer,
	logger *slog.Logger,
) *RegistrationHandler {
	return &RegistrationHandler{
		txStarter:    txStarter,
		storeFactory: storeFactory,
		tokenIssuer:  tokenIssuer,
		logger:       logger,
	}
}

// SetVerifier configures the post-signup email verification issuer.
func (h *RegistrationHandler) SetVerifier(v SignupVerifier) {
	h.verifier = v
}

// SetRateLimiter configures the per-IP rate limiter for POST /users.
func (h *RegistrationHandler) SetRateLimiter(l *ratelimit.IPLimiter) {
	h.rateLimiter = l
}

// RegisterRoutes wires the registration routes into the given mux.
func (h *RegistrationHandler) RegisterRoutes(mux *http.ServeMux) {
	if h.rateLimiter != nil {
		mux.Handle("POST /users", h.rateLimiter.Wrap(h.Signup))
		return
	}
	mux.HandleFunc("POST /users", h.Signup)
}

type signupRequest struct {
	Email    string `json:"email"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type signupInput struct {
	Email    string
	Username string
	Password string
}

// Signup creates a new user account and issues the first session.
func (h *RegistrationHandler) Signup(w http.ResponseWriter, r *http.Request) {
	var req signupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sharedhttp.WriteValidationError(w, map[string]string{"body": "invalid JSON body"})
		return
	}

	input, fieldErrors := validateSignupRequest(req)
	if len(fieldErrors) > 0 {
		sharedhttp.WriteValidationError(w, fieldErrors)
		return
	}

	passwordHash, err := auth.HashPassword(input.Password)
	if err != nil {
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	tx, err := h.txStarter.Begin(r.Context())
	if err != nil {
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	store := h.storeFactory(tx)
	user, err := store.InsertUser(r.Context(), database.InsertUserParams{
		ID:           pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Email:        input.Email,
		Username:     input.Username,
		PasswordHash: passwordHash,
	})
	if err != nil {
		h.handleInsertUserError(w, r, err)
		return
	}

	eventPayload, err := json.Marshal(events.UserCreated{
		Version:  1,
		UserID:   sharedhttp.UUIDToString(user.ID),
		Email:    input.Email,
		Username: input.Username,
	})
	if err != nil {
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}
	requestID := sharedhttp.RequestIDFromContext(r.Context())
	traceparent, tracestate := telemetry.InjectTraceContext(r.Context())
	if err := store.InsertOutbox(r.Context(), database.InsertOutboxParams{
		EventID:     pgtype.UUID{Bytes: uuid.New(), Valid: true},
		EventType:   userCreatedEventType,
		Payload:     eventPayload,
		RequestID:   pgtype.Text{String: requestID, Valid: requestID != ""},
		Traceparent: pgtype.Text{String: traceparent, Valid: traceparent != ""},
		Tracestate:  pgtype.Text{String: tracestate, Valid: tracestate != ""},
	}); err != nil {
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	accessToken, refreshToken, err := h.tokenIssuer.IssueSession(r.Context(), user.ID, input.Email, user.EmailVerified)
	if err != nil {
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	if h.verifier != nil {
		// IssueForSignup commits its own short tx and deletes unsent rows on failure;
		// signup still returns 201 Created even if mail delivery fails.
		if err := h.verifier.IssueForSignup(r.Context(), user.ID, user.Email, user.Username); err != nil {
			h.logger.Warn("post-signup verification email failed",
				"request_id", requestID,
				"user_id", sharedhttp.UUIDToString(user.ID),
				"error", err,
			)
		}
	}

	sharedhttp.WriteJSON(w, http.StatusCreated, authSessionResponse{
		User:         userToResponse(user),
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
	})
}

func validateSignupRequest(req signupRequest) (signupInput, map[string]string) {
	input := signupInput{
		Email:    strings.ToLower(strings.TrimSpace(req.Email)),
		Username: req.Username,
		Password: req.Password,
	}
	fieldErrors := make(map[string]string)

	if input.Email == "" {
		fieldErrors["email"] = "email is required"
	} else if !emailRegex.MatchString(input.Email) {
		fieldErrors["email"] = "invalid email format"
	}

	if input.Username == "" {
		fieldErrors["username"] = "username is required"
	} else if !usernameRegex.MatchString(input.Username) {
		fieldErrors["username"] = "username must be 3-30 characters and contain only letters, numbers, underscores, and hyphens"
	}

	validatePasswordField("password", input.Password, fieldErrors)

	return input, fieldErrors
}

// validatePasswordField applies the shared signup password policy to the named field.
func validatePasswordField(fieldName, password string, fieldErrors map[string]string) {
	// Max password length check prevents CPU/memory exhaustion DoS during Argon2id hashing.
	if password == "" {
		fieldErrors[fieldName] = fieldName + " is required"
	} else if len(password) < 8 {
		fieldErrors[fieldName] = fieldName + " must be at least 8 characters"
	} else if len(password) > 128 {
		fieldErrors[fieldName] = fieldName + " must be at most 128 characters"
	}
}

func (h *RegistrationHandler) handleInsertUserError(w http.ResponseWriter, r *http.Request, err error) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		switch pgErr.ConstraintName {
		case "users_email_key":
			sharedhttp.WriteError(w, http.StatusConflict, "USER_EMAIL_TAKEN", "Email already registered")
			return
		case "users_username_lower_idx":
			sharedhttp.WriteError(w, http.StatusConflict, "USER_USERNAME_TAKEN", "Username already taken")
			return
		}
	}
	sharedhttp.WriteInternal(w, r, err, h.logger)
}
