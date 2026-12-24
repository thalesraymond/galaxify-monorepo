package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/account"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/ratelimit"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

var (
	emailRegex    = regexp.MustCompile(`^[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}$`)
	usernameRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]{3,30}$`)
)

// AccountRegistrar is the narrow domain surface used by RegistrationHandler.
type AccountRegistrar interface {
	Register(ctx context.Context, input account.RegisterInput) (account.Account, error)
}

// SignupVerifier issues an initial email verification challenge after signup.
type SignupVerifier interface {
	IssueForSignup(ctx context.Context, userID pgtype.UUID, email, username string) error
}

// RegistrationHandler handles user registration.
type RegistrationHandler struct {
	accounts    AccountRegistrar
	tokenIssuer *TokenIssuer
	verifier    SignupVerifier
	rateLimiter *ratelimit.IPLimiter
	logger      *slog.Logger
}

// NewRegistrationHandler creates a RegistrationHandler.
func NewRegistrationHandler(
	accounts AccountRegistrar,
	tokenIssuer *TokenIssuer,
	logger *slog.Logger,
) *RegistrationHandler {
	return &RegistrationHandler{
		accounts:    accounts,
		tokenIssuer: tokenIssuer,
		logger:      logger,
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

	acc, err := h.accounts.Register(r.Context(), account.RegisterInput{
		Email:    input.Email,
		Username: input.Username,
		Password: input.Password,
	})
	if err != nil {
		switch {
		case errors.Is(err, account.ErrEmailTaken):
			sharedhttp.WriteError(w, http.StatusConflict, "USER_EMAIL_TAKEN", "Email already registered")
		case errors.Is(err, account.ErrUsernameTaken):
			sharedhttp.WriteError(w, http.StatusConflict, "USER_USERNAME_TAKEN", "Username already taken")
		default:
			sharedhttp.WriteInternal(w, r, err, h.logger)
		}
		return
	}

	pgID := pgtype.UUID{Bytes: acc.ID, Valid: true}
	accessToken, refreshToken, err := h.tokenIssuer.IssueSession(r.Context(), pgID, acc.Email, acc.EmailVerified)
	if err != nil {
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	if h.verifier != nil {
		// IssueForSignup commits its own short tx and deletes unsent rows on failure;
		// signup still returns 201 Created even if mail delivery fails.
		if err := h.verifier.IssueForSignup(r.Context(), pgID, acc.Email, acc.Username); err != nil {
			h.logger.Warn("post-signup verification email failed",
				"request_id", sharedhttp.RequestIDFromContext(r.Context()),
				"user_id", acc.ID.String(),
				"error", err,
			)
		}
	}

	sharedhttp.WriteJSON(w, http.StatusCreated, authSessionResponse{
		User:         accountToResponse(acc),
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
