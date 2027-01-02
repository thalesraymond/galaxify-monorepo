package handler

import (
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/account"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

// userResponse is the shared on-the-wire shape for a user resource.
type userResponse struct {
	ID              string  `json:"id"`
	Email           string  `json:"email"`
	Username        string  `json:"username"`
	EmailVerified   bool    `json:"email_verified"`
	EmailVerifiedAt *string `json:"email_verified_at"`
	PendingEmail    *string `json:"pending_email"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
}

func accountToResponse(acc account.Account) userResponse {
	var verifiedAt *string
	if acc.EmailVerifiedAt != nil {
		ts := formatTimestamp(*acc.EmailVerifiedAt)
		verifiedAt = &ts
	}
	return userResponse{
		ID:              acc.ID.String(),
		Email:           acc.Email,
		Username:        acc.Username,
		EmailVerified:   acc.EmailVerified,
		EmailVerifiedAt: verifiedAt,
		PendingEmail:    acc.PendingEmail,
		CreatedAt:       formatTimestamp(acc.CreatedAt),
		UpdatedAt:       formatTimestamp(acc.UpdatedAt),
	}
}

func userToResponse(user database.User, pendingEmail *string) userResponse {
	var verifiedAt *string
	if user.EmailVerifiedAt.Valid {
		ts := formatTimestamp(user.EmailVerifiedAt.Time)
		verifiedAt = &ts
	}
	return userResponse{
		ID:              sharedhttp.UUIDToString(user.ID),
		Email:           user.Email,
		Username:        user.Username,
		EmailVerified:   user.EmailVerified,
		EmailVerifiedAt: verifiedAt,
		PendingEmail:    pendingEmail,
		CreatedAt:       formatTimestamp(user.CreatedAt.Time),
		UpdatedAt:       formatTimestamp(user.UpdatedAt.Time),
	}
}

// authSessionResponse is the shared success envelope for signup, login, and
// refresh. Concrete aliases keep handler response types self-describing.
type authSessionResponse struct {
	User         userResponse `json:"user"`
	AccessToken  string       `json:"access_token"`
	RefreshToken string       `json:"refresh_token"`
}

type signupResponse = authSessionResponse
type loginResponse = authSessionResponse

// refreshResponse is the slim envelope returned by POST /auth/refresh.
// Per spec §3.3 it carries only the two tokens (no user object).
type refreshResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}
