package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/thalesraymond/galaxify-monorepo/apps/daily-service/internal/daily"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

// dailyPlayerNotReadyCode is the service-specific retryable not-ready code the
// frontend maps to a typed provisioning outcome while users_cache is populated.
const dailyPlayerNotReadyCode = "DAILY_PLAYER_NOT_READY"

// dailyManager is the domain interface used by DailyHandler.
type dailyManager interface {
	Create(ctx context.Context, input daily.CreateInput) (daily.Daily, error)
	Get(ctx context.Context, userID, id uuid.UUID) (daily.Daily, error)
	List(ctx context.Context, userID uuid.UUID, filter daily.ListFilter) ([]daily.Daily, error)
	ListHistory(ctx context.Context, userID uuid.UUID, query daily.HistoryQuery) (daily.HistoryPage, error)
	ListStreaks(ctx context.Context, userID uuid.UUID, query daily.StreaksQuery) (daily.StreaksPage, error)
	Consistency(ctx context.Context, userID uuid.UUID, query daily.ConsistencyQuery) (daily.ConsistencySummary, error)
	Update(ctx context.Context, userID, id uuid.UUID, input daily.UpdateInput) (daily.Daily, error)
	Delete(ctx context.Context, userID, id uuid.UUID) error
	Complete(ctx context.Context, userID, id uuid.UUID) (daily.Completion, error)
	Difficulties(ctx context.Context) ([]daily.DifficultyMetadata, error)
}

// DailyHandler handles auth-protected CRUD endpoints for /dailies.
type DailyHandler struct {
	manager       dailyManager
	authHandshake *sharedhttp.AuthHandshake
	logger        *slog.Logger
}

// NewDailyHandler creates a DailyHandler.
func NewDailyHandler(manager dailyManager, authHandshake *sharedhttp.AuthHandshake, logger *slog.Logger) *DailyHandler {
	return &DailyHandler{
		manager:       manager,
		authHandshake: authHandshake,
		logger:        logger,
	}
}

// RegisterDailyRoutes wires the auth-protected /dailies routes into the given mux.
func (h *DailyHandler) RegisterDailyRoutes(mux *http.ServeMux) {
	mux.Handle("POST /dailies", h.authHandshake.RequireAuth(h.CreateDaily))
	mux.Handle("GET /dailies", h.authHandshake.RequireAuth(h.ListDailies))
	mux.Handle("GET /dailies/history", h.authHandshake.RequireAuth(h.ListDailyHistory))
	mux.Handle("GET /dailies/streaks", h.authHandshake.RequireAuth(h.ListDailyStreaks))
	mux.Handle("GET /dailies/consistency", h.authHandshake.RequireAuth(h.GetConsistency))
	mux.Handle("GET /dailies/difficulties", h.authHandshake.RequireAuth(h.ListDifficulties))
	mux.Handle("GET /dailies/{id}", h.authHandshake.RequireAuth(h.GetDaily))
	mux.Handle("PATCH /dailies/{id}", h.authHandshake.RequireAuth(h.UpdateDaily))
	mux.Handle("DELETE /dailies/{id}", h.authHandshake.RequireAuth(h.DeleteDaily))
	mux.Handle("POST /dailies/{id}/complete", h.authHandshake.RequireAuth(h.CompleteDaily))
}

// dailyResponse is the on-the-wire shape for a daily resource.
type dailyResponse struct {
	ID           string `json:"id"`
	UserID       string `json:"user_id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	Difficulty   string `json:"difficulty"`
	DueDate      string `json:"due_date"`
	TimeZone     string `json:"time_zone"`
	DueLocalDate string `json:"due_local_date"`
	DueLocalTime string `json:"due_local_time"`
	Status       string `json:"status"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
}

// dailyHistoryResponse is the on-the-wire shape for a daily history record.
type dailyHistoryResponse struct {
	ID           string  `json:"id"`
	DailyID      string  `json:"daily_id"`
	UserID       string  `json:"user_id"`
	Title        string  `json:"title"`
	Description  string  `json:"description"`
	Difficulty   string  `json:"difficulty"`
	DueDate      string  `json:"due_date"`
	TimeZone     string  `json:"time_zone"`
	DueLocalDate string  `json:"due_local_date"`
	DueLocalTime string  `json:"due_local_time"`
	Status       string  `json:"status"`
	CompletedAt  *string `json:"completed_at"`
	MissedAt     *string `json:"missed_at"`
	ArchivedAt   string  `json:"archived_at"`
}

// dailyHistoryPageResponse is the on-the-wire shape for one history page.
// next_cursor is null exactly when items is the final page.
type dailyHistoryPageResponse struct {
	Items      []dailyHistoryResponse `json:"items"`
	NextCursor *string                `json:"next_cursor"`
}

// dailyStreakResponse is the on-the-wire shape for one per-Daily streak.
type dailyStreakResponse struct {
	DailyID        string  `json:"daily_id"`
	Title          string  `json:"title"`
	IsDeleted      bool    `json:"is_deleted"`
	CurrentStreak  int     `json:"current_streak"`
	BestStreak     int     `json:"best_streak"`
	FrozenByPause  bool    `json:"frozen_by_pause"`
	LastResolvedAt *string `json:"last_resolved_at"`
}

// dailyStreaksPageResponse is the on-the-wire shape for one streaks page.
type dailyStreaksPageResponse struct {
	Items      []dailyStreakResponse `json:"items"`
	NextCursor *string               `json:"next_cursor"`
}

type consistencyDayPointResponse struct {
	Date           string `json:"date"`
	CompletedCount int    `json:"completed_count"`
	MissedCount    int    `json:"missed_count"`
	SkippedCount   int    `json:"skipped_count"`
}

type perDailyConsistencyResponse struct {
	DailyID         string   `json:"daily_id"`
	Title           string   `json:"title"`
	IsDeleted       bool     `json:"is_deleted"`
	CompletedCount  int      `json:"completed_count"`
	MissedCount     int      `json:"missed_count"`
	SkippedCount    int      `json:"skipped_count"`
	ConsistencyRate *float64 `json:"consistency_rate"`
}

type consistencySummaryResponse struct {
	Window            string                        `json:"window"`
	TimeZone          string                        `json:"time_zone"`
	CompletedCount    int                           `json:"completed_count"`
	MissedCount       int                           `json:"missed_count"`
	SkippedCount      int                           `json:"skipped_count"`
	ConsistencyRate   *float64                      `json:"consistency_rate"`
	DailySeries       []consistencyDayPointResponse `json:"daily_series"`
	PerDaily          []perDailyConsistencyResponse `json:"per_daily"`
	PerDailyTruncated bool                          `json:"per_daily_truncated"`
}

// dailyDifficultyResponse is the on-the-wire shape for one difficulty's
// backend-owned reward and missed-damage metadata.
type dailyDifficultyResponse struct {
	Difficulty      string `json:"difficulty"`
	RewardMaterials int    `json:"reward_materials"`
	DamageAmount    int    `json:"damage_amount"`
}

// dailyCompletionResponse is a completed Daily plus its typed awarded-material
// effect. It embeds dailyResponse so the completion payload is a superset of
// the Daily resource and remains reconcilable by the frontend.
type dailyCompletionResponse struct {
	dailyResponse
	AwardedMaterials int `json:"awarded_materials"`
}

type createDailyRequest struct {
	Title        string `json:"title"`
	Description  string `json:"description"`
	Difficulty   string `json:"difficulty"`
	DueDate      string `json:"due_date"`
	TimeZone     string `json:"time_zone"`
	DueLocalDate string `json:"due_local_date"`
	DueLocalTime string `json:"due_local_time"`
}

// deadlineFields groups the mutually related deadline inputs so the create and
// update validators share one resolution path.
type deadlineFields struct {
	DueDate      string
	DueLocalDate string
	DueLocalTime string
	TimeZone     string
}

func (req createDailyRequest) deadlineFields() deadlineFields {
	return deadlineFields{
		DueDate:      req.DueDate,
		DueLocalDate: req.DueLocalDate,
		DueLocalTime: req.DueLocalTime,
		TimeZone:     req.TimeZone,
	}
}

type updateDailyRequest struct {
	Title        string `json:"title"`
	Description  string `json:"description"`
	Difficulty   string `json:"difficulty"`
	DueDate      string `json:"due_date"`
	TimeZone     string `json:"time_zone"`
	DueLocalDate string `json:"due_local_date"`
	DueLocalTime string `json:"due_local_time"`
}

func (req updateDailyRequest) deadlineFields() deadlineFields {
	return deadlineFields{
		DueDate:      req.DueDate,
		DueLocalDate: req.DueLocalDate,
		DueLocalTime: req.DueLocalTime,
		TimeZone:     req.TimeZone,
	}
}

func parseUserID(w http.ResponseWriter, userID string) (uuid.UUID, bool) {
	id, err := uuid.Parse(userID)
	if err != nil {
		sharedhttp.WriteValidationError(w, map[string]string{"user_id": "invalid UUID"})
		return uuid.Nil, false
	}
	return id, true
}

func (h *DailyHandler) parseUserID(w http.ResponseWriter, userID string) (uuid.UUID, bool) {
	return parseUserID(w, userID)
}

func (h *DailyHandler) parsePathID(w http.ResponseWriter, rawID string) (uuid.UUID, bool) {
	id, err := uuid.Parse(rawID)
	if err != nil {
		sharedhttp.WriteValidationError(w, map[string]string{"id": "invalid UUID"})
		return uuid.Nil, false
	}
	return id, true
}

// CreateDaily creates a new daily for the authenticated user.
func (h *DailyHandler) CreateDaily(w http.ResponseWriter, r *http.Request, userID string) {
	userUUID, ok := h.parseUserID(w, userID)
	if !ok {
		return
	}

	var req createDailyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sharedhttp.WriteValidationError(w, map[string]string{"body": "invalid JSON body"})
		return
	}

	fieldErrors, dueDate := validateCreateDailyRequest(req)
	if len(fieldErrors) > 0 {
		sharedhttp.WriteValidationError(w, fieldErrors)
		return
	}

	item, err := h.manager.Create(r.Context(), daily.CreateInput{
		UserID:      userUUID,
		Title:       req.Title,
		Description: req.Description,
		Difficulty:  daily.Difficulty(req.Difficulty),
		DueDate:     dueDate,
		TimeZone:    createDailyTimeZone(req),
	})
	if err != nil {
		if errors.Is(err, daily.ErrPlayerNotReady) {
			writePlayerNotReady(w)
			return
		}
		if errors.Is(err, daily.ErrInvalidDifficulty) {
			sharedhttp.WriteValidationError(w, map[string]string{"difficulty": "must be one of: EASY, MEDIUM, HARD"})
			return
		}
		if errors.Is(err, daily.ErrInvalidTimeZone) {
			sharedhttp.WriteValidationError(w, map[string]string{"time_zone": "must be a valid IANA time zone"})
			return
		}
		if errors.Is(err, daily.ErrTitleTooLong) {
			sharedhttp.WriteValidationError(w, map[string]string{"title": maxLengthError(daily.MaxTitleLength)})
			return
		}
		if errors.Is(err, daily.ErrDescriptionTooLong) {
			sharedhttp.WriteValidationError(w, map[string]string{"description": maxLengthError(daily.MaxDescriptionLength)})
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	sharedhttp.WriteJSON(w, http.StatusCreated, dailyToResponse(item))
}

// ListDailies returns all dailies for the authenticated user, optionally filtered by status and an instant range.
func (h *DailyHandler) ListDailies(w http.ResponseWriter, r *http.Request, userID string) {
	userUUID, ok := h.parseUserID(w, userID)
	if !ok {
		return
	}

	filter := daily.ListFilter{}
	q := r.URL.Query()

	if status := q.Get("status"); status != "" {
		s := daily.Status(status)
		if !daily.IsValidActiveStatus(s) {
			sharedhttp.WriteValidationError(w, map[string]string{"status": "must be one of: PENDING, COMPLETED, MISSED"})
			return
		}
		filter.Status = &s
	}

	for name, target := range map[string]**time.Time{"from": &filter.From, "to": &filter.To} {
		if value := q.Get(name); value != "" {
			instant, err := time.Parse(time.RFC3339, value)
			if err != nil {
				sharedhttp.WriteValidationError(w, map[string]string{name: "must be a valid RFC3339 timestamp"})
				return
			}
			*target = &instant
		}
	}
	if filter.From == nil && filter.To == nil {
		from, to, errMsg := parseLegacyDateRange(q.Get("date"), q.Get("due_date"))
		if errMsg != "" {
			sharedhttp.WriteValidationError(w, map[string]string{"date": errMsg})
			return
		}
		filter.From, filter.To = from, to
	}
	if filter.From != nil && filter.To != nil && !filter.From.Before(*filter.To) {
		sharedhttp.WriteValidationError(w, map[string]string{"to": "must be after from"})
		return
	}

	items, err := h.manager.List(r.Context(), userUUID, filter)
	if err != nil {
		if errors.Is(err, daily.ErrPlayerNotReady) {
			writePlayerNotReady(w)
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	resp := make([]dailyResponse, len(items))
	for i, item := range items {
		resp[i] = dailyToResponse(item)
	}

	sharedhttp.WriteJSON(w, http.StatusOK, resp)
}

// ListDailyHistory returns one stable descending page of the user's archived
// daily outcomes. A request may carry a bounded `limit`, the opaque `cursor`
// from a previous page's `next_cursor`, and optional `status`, `from`, `to`,
// and `daily_id` filters.
func (h *DailyHandler) ListDailyHistory(w http.ResponseWriter, r *http.Request, userID string) {
	userUUID, ok := h.parseUserID(w, userID)
	if !ok {
		return
	}

	q := r.URL.Query()
	query := daily.HistoryQuery{Cursor: q.Get("cursor")}
	if rawStatus := q.Get("status"); rawStatus != "" {
		s := daily.Status(rawStatus)
		if !daily.IsValidHistoryStatus(s) {
			sharedhttp.WriteValidationError(w, map[string]string{"status": "must be one of: COMPLETED, MISSED, SKIPPED"})
			return
		}
		query.Status = &s
	}
	timeFieldErrors := make(map[string]string)
	for _, pair := range []struct {
		name   string
		target **time.Time
	}{
		{name: "from", target: &query.From},
		{name: "to", target: &query.To},
	} {
		if value := q.Get(pair.name); value != "" {
			instant, err := time.Parse(time.RFC3339, value)
			if err != nil {
				timeFieldErrors[pair.name] = "must be a valid RFC3339 timestamp"
				continue
			}
			*pair.target = &instant
		}
	}
	if len(timeFieldErrors) > 0 {
		sharedhttp.WriteValidationError(w, timeFieldErrors)
		return
	}
	if query.From != nil && query.To != nil && !query.From.Before(*query.To) {
		sharedhttp.WriteValidationError(w, map[string]string{"to": "must be after from"})
		return
	}
	if rawDailyID := q.Get("daily_id"); rawDailyID != "" {
		parsedDailyID, err := uuid.Parse(rawDailyID)
		if err != nil {
			sharedhttp.WriteValidationError(w, map[string]string{"daily_id": "invalid UUID"})
			return
		}
		query.DailyID = &parsedDailyID
	}
	if raw := q.Get("limit"); raw != "" {
		limit, ok := parsePageLimit(w, raw)
		if !ok {
			return
		}
		query.Limit = limit
	}

	page, err := h.manager.ListHistory(r.Context(), userUUID, query)
	if err != nil {
		if errors.Is(err, daily.ErrInvalidHistoryCursor) {
			sharedhttp.WriteValidationError(w, map[string]string{"cursor": "is invalid or expired"})
			return
		}
		if errors.Is(err, daily.ErrInvalidHistoryStatus) {
			sharedhttp.WriteValidationError(w, map[string]string{"status": "must be one of: COMPLETED, MISSED, SKIPPED"})
			return
		}
		if errors.Is(err, daily.ErrInvalidDateRange) {
			sharedhttp.WriteValidationError(w, map[string]string{"to": "must be after from"})
			return
		}
		if errors.Is(err, daily.ErrPlayerNotReady) {
			writePlayerNotReady(w)
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	resp := dailyHistoryPageResponse{Items: make([]dailyHistoryResponse, 0, len(page.Items))}
	for _, item := range page.Items {
		resp.Items = append(resp.Items, dailyHistoryToResponse(item))
	}
	if page.NextCursor != "" {
		cursor := page.NextCursor
		resp.NextCursor = &cursor
	}

	sharedhttp.WriteJSON(w, http.StatusOK, resp)
}

// ListDailyStreaks returns one deterministically ordered page of per-Daily
// streaks computed on read from daily_history.
func (h *DailyHandler) ListDailyStreaks(w http.ResponseWriter, r *http.Request, userID string) {
	userUUID, ok := h.parseUserID(w, userID)
	if !ok {
		return
	}

	q := r.URL.Query()
	query := daily.StreaksQuery{
		IncludeDeleted: true,
		Cursor:         q.Get("cursor"),
	}
	if rawIncludeDeleted := q.Get("include_deleted"); rawIncludeDeleted != "" {
		switch rawIncludeDeleted {
		case "true":
			query.IncludeDeleted = true
		case "false":
			query.IncludeDeleted = false
		default:
			sharedhttp.WriteValidationError(w, map[string]string{"include_deleted": "must be a boolean (true or false)"})
			return
		}
	}
	if rawLimit := q.Get("limit"); rawLimit != "" {
		limit, ok := parsePageLimit(w, rawLimit)
		if !ok {
			return
		}
		query.Limit = limit
	}

	page, err := h.manager.ListStreaks(r.Context(), userUUID, query)
	if err != nil {
		if errors.Is(err, daily.ErrInvalidStreakCursor) {
			sharedhttp.WriteValidationError(w, map[string]string{"cursor": "is invalid or expired"})
			return
		}
		if errors.Is(err, daily.ErrPlayerNotReady) {
			writePlayerNotReady(w)
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	resp := dailyStreaksPageResponse{Items: make([]dailyStreakResponse, 0, len(page.Items))}
	for _, item := range page.Items {
		resp.Items = append(resp.Items, dailyStreakToResponse(item))
	}
	if page.NextCursor != "" {
		cursor := page.NextCursor
		resp.NextCursor = &cursor
	}

	sharedhttp.WriteJSON(w, http.StatusOK, resp)
}

// GetConsistency returns the authenticated Player's read-time rolling
// consistency summary over 7d or 30d in the requested IANA time zone.
func (h *DailyHandler) GetConsistency(w http.ResponseWriter, r *http.Request, userID string) {
	userUUID, ok := h.parseUserID(w, userID)
	if !ok {
		return
	}

	q := r.URL.Query()
	window := daily.ConsistencyWindow30d
	if rawWindow := q.Get("window"); rawWindow != "" {
		wVal := daily.ConsistencyWindow(rawWindow)
		if !daily.IsValidConsistencyWindow(wVal) {
			sharedhttp.WriteValidationError(w, map[string]string{"window": "must be one of: 7d, 30d"})
			return
		}
		window = wVal
	}

	tz := "UTC"
	if rawTZ := q.Get("tz"); rawTZ != "" {
		if _, err := daily.LoadTimeZone(rawTZ); err != nil {
			sharedhttp.WriteValidationError(w, map[string]string{"tz": "must be a valid IANA time zone"})
			return
		}
		tz = rawTZ
	}

	summary, err := h.manager.Consistency(r.Context(), userUUID, daily.ConsistencyQuery{
		Window:   window,
		TimeZone: tz,
	})
	if err != nil {
		if errors.Is(err, daily.ErrInvalidConsistencyWindow) {
			sharedhttp.WriteValidationError(w, map[string]string{"window": "must be one of: 7d, 30d"})
			return
		}
		if errors.Is(err, daily.ErrInvalidTimeZone) {
			sharedhttp.WriteValidationError(w, map[string]string{"tz": "must be a valid IANA time zone"})
			return
		}
		if errors.Is(err, daily.ErrPlayerNotReady) {
			writePlayerNotReady(w)
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	sharedhttp.WriteJSON(w, http.StatusOK, consistencySummaryToResponse(summary))
}

// ListDifficulties returns the backend-owned reward and missed-damage metadata
// for every difficulty tier so the frontend never duplicates those rules.
func (h *DailyHandler) ListDifficulties(w http.ResponseWriter, r *http.Request, _ string) {
	items, err := h.manager.Difficulties(r.Context())
	if err != nil {
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	resp := make([]dailyDifficultyResponse, len(items))
	for i, item := range items {
		resp[i] = dailyDifficultyToResponse(item)
	}

	sharedhttp.WriteJSON(w, http.StatusOK, resp)
}

// GetDaily returns a single daily owned by the authenticated user.
func (h *DailyHandler) GetDaily(w http.ResponseWriter, r *http.Request, userID string) {
	userUUID, ok := h.parseUserID(w, userID)
	if !ok {
		return
	}

	dailyUUID, ok := h.parsePathID(w, r.PathValue("id"))
	if !ok {
		return
	}

	item, err := h.manager.Get(r.Context(), userUUID, dailyUUID)
	if err != nil {
		if errors.Is(err, daily.ErrPlayerNotReady) {
			writePlayerNotReady(w)
			return
		}
		if errors.Is(err, daily.ErrDailyNotFound) {
			sharedhttp.WriteError(w, http.StatusNotFound, "DAILY_NOT_FOUND", "Daily not found")
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	sharedhttp.WriteJSON(w, http.StatusOK, dailyToResponse(item))
}

// UpdateDaily edits a daily.
func (h *DailyHandler) UpdateDaily(w http.ResponseWriter, r *http.Request, userID string) {
	userUUID, ok := h.parseUserID(w, userID)
	if !ok {
		return
	}

	dailyUUID, ok := h.parsePathID(w, r.PathValue("id"))
	if !ok {
		return
	}

	var req updateDailyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sharedhttp.WriteValidationError(w, map[string]string{"body": "invalid JSON body"})
		return
	}

	fieldErrors, dueDate := validateUpdateDailyRequest(req)
	if len(fieldErrors) > 0 {
		sharedhttp.WriteValidationError(w, fieldErrors)
		return
	}

	input := daily.UpdateInput{}
	if req.Title != "" {
		input.Title = &req.Title
	}
	if req.Description != "" {
		input.Description = &req.Description
	}
	if req.Difficulty != "" {
		d := daily.Difficulty(req.Difficulty)
		input.Difficulty = &d
	}
	if dueDate != nil {
		input.DueDate = dueDate
	}
	if req.TimeZone != "" {
		input.TimeZone = &req.TimeZone
	}

	item, err := h.manager.Update(r.Context(), userUUID, dailyUUID, input)
	if err != nil {
		if errors.Is(err, daily.ErrDailyNotFound) {
			sharedhttp.WriteError(w, http.StatusNotFound, "DAILY_NOT_FOUND", "Daily not found")
			return
		}
		if errors.Is(err, daily.ErrInvalidDifficulty) {
			sharedhttp.WriteValidationError(w, map[string]string{"difficulty": "must be one of: EASY, MEDIUM, HARD"})
			return
		}
		if errors.Is(err, daily.ErrInvalidTimeZone) {
			sharedhttp.WriteValidationError(w, map[string]string{"time_zone": "must be a valid IANA time zone"})
			return
		}
		if errors.Is(err, daily.ErrTitleTooLong) {
			sharedhttp.WriteValidationError(w, map[string]string{"title": maxLengthError(daily.MaxTitleLength)})
			return
		}
		if errors.Is(err, daily.ErrDescriptionTooLong) {
			sharedhttp.WriteValidationError(w, map[string]string{"description": maxLengthError(daily.MaxDescriptionLength)})
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	sharedhttp.WriteJSON(w, http.StatusOK, dailyToResponse(item))
}

// DeleteDaily removes a daily.
func (h *DailyHandler) DeleteDaily(w http.ResponseWriter, r *http.Request, userID string) {
	userUUID, ok := h.parseUserID(w, userID)
	if !ok {
		return
	}

	dailyUUID, ok := h.parsePathID(w, r.PathValue("id"))
	if !ok {
		return
	}

	err := h.manager.Delete(r.Context(), userUUID, dailyUUID)
	if err != nil {
		if errors.Is(err, daily.ErrDailyNotFound) {
			sharedhttp.WriteError(w, http.StatusNotFound, "DAILY_NOT_FOUND", "Daily not found")
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// CompleteDaily marks a pending daily as COMPLETED and publishes a daily.completed event.
func (h *DailyHandler) CompleteDaily(w http.ResponseWriter, r *http.Request, userID string) {
	userUUID, ok := h.parseUserID(w, userID)
	if !ok {
		return
	}

	dailyUUID, ok := h.parsePathID(w, r.PathValue("id"))
	if !ok {
		return
	}

	item, err := h.manager.Complete(r.Context(), userUUID, dailyUUID)
	if err != nil {
		if errors.Is(err, daily.ErrPlayerNotReady) {
			writePlayerNotReady(w)
			return
		}
		if errors.Is(err, daily.ErrDailyNotFound) {
			sharedhttp.WriteError(w, http.StatusNotFound, "DAILY_NOT_FOUND", "Daily not found")
			return
		}
		if errors.Is(err, daily.ErrDailyAlreadyCompleted) || errors.Is(err, daily.ErrDailyNotPending) {
			sharedhttp.WriteError(w, http.StatusConflict, "DAILY_ALREADY_COMPLETED", "Daily is not pending")
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	sharedhttp.WriteJSON(w, http.StatusOK, dailyCompletionToResponse(item))
}

func validateCreateDailyRequest(req createDailyRequest) (map[string]string, time.Time) {
	fieldErrors := make(map[string]string)
	if req.Title == "" {
		fieldErrors["title"] = "title is required"
	} else if utf8.RuneCountInString(req.Title) > daily.MaxTitleLength {
		fieldErrors["title"] = maxLengthError(daily.MaxTitleLength)
	}
	if utf8.RuneCountInString(req.Description) > daily.MaxDescriptionLength {
		fieldErrors["description"] = maxLengthError(daily.MaxDescriptionLength)
	}
	if !daily.IsValidDifficulty(daily.Difficulty(req.Difficulty)) {
		fieldErrors["difficulty"] = "must be one of: EASY, MEDIUM, HARD"
	}

	// A Daily created without a deadline is due at the end of today in its
	// detected zone (UTC when no zone was supplied). The server owns the date.
	if req.DueDate == "" && req.DueLocalDate == "" && req.DueLocalTime == "" {
		zone := createDailyTimeZone(req)
		location, err := daily.LoadTimeZone(zone)
		if err != nil {
			fieldErrors["time_zone"] = "must be a valid IANA time zone"
			return fieldErrors, time.Time{}
		}
		localDay := time.Now().In(location).Format("2006-01-02")
		deadline, err := daily.ResolveLocalDeadline(localDay, "23:59", zone)
		if err != nil {
			fieldErrors["due_date"] = "could not resolve today's deadline"
			return fieldErrors, time.Time{}
		}
		return fieldErrors, deadline.Add(59 * time.Second)
	}

	zoneValid := true
	if req.TimeZone == "" {
		fieldErrors["time_zone"] = "time_zone is required"
		zoneValid = false
	} else if _, err := daily.LoadTimeZone(req.TimeZone); err != nil {
		fieldErrors["time_zone"] = "must be a valid IANA time zone"
		zoneValid = false
	}

	if !zoneValid {
		// A wall-clock deadline cannot be resolved without a valid zone, but do
		// not mask a missing deadline behind the zone error.
		fields := req.deadlineFields()
		if fields.DueDate == "" && fields.DueLocalDate == "" && fields.DueLocalTime == "" {
			fieldErrors["due_date"] = "due_date or a local deadline is required"
		}
		return fieldErrors, time.Time{}
	}

	dueDate, field, msg := resolveDeadline(req.deadlineFields(), true)
	if field != "" {
		fieldErrors[field] = msg
	}
	return fieldErrors, dueDate
}

func createDailyTimeZone(req createDailyRequest) string {
	if req.TimeZone == "" {
		return "UTC"
	}
	return req.TimeZone
}

func validateUpdateDailyRequest(req updateDailyRequest) (map[string]string, *time.Time) {
	fieldErrors := make(map[string]string)
	if req.Title != "" && utf8.RuneCountInString(req.Title) > daily.MaxTitleLength {
		fieldErrors["title"] = maxLengthError(daily.MaxTitleLength)
	}
	if req.Description != "" && utf8.RuneCountInString(req.Description) > daily.MaxDescriptionLength {
		fieldErrors["description"] = maxLengthError(daily.MaxDescriptionLength)
	}
	if req.Difficulty != "" {
		if !daily.IsValidDifficulty(daily.Difficulty(req.Difficulty)) {
			fieldErrors["difficulty"] = "must be one of: EASY, MEDIUM, HARD"
		}
	}

	zoneValid := true
	if req.TimeZone != "" {
		if _, err := daily.LoadTimeZone(req.TimeZone); err != nil {
			fieldErrors["time_zone"] = "must be a valid IANA time zone"
			zoneValid = false
		}
	}

	fields := req.deadlineFields()
	if fields.DueDate == "" && fields.DueLocalDate == "" && fields.DueLocalTime == "" {
		return fieldErrors, nil
	}
	if fields.DueLocalDate != "" || fields.DueLocalTime != "" {
		if req.TimeZone == "" {
			fieldErrors["time_zone"] = "is required with a local deadline"
			return fieldErrors, nil
		}
		if !zoneValid {
			return fieldErrors, nil
		}
	}

	dueDate, field, msg := resolveDeadline(fields, false)
	if field != "" {
		fieldErrors[field] = msg
		return fieldErrors, nil
	}
	return fieldErrors, &dueDate
}

// resolveDeadline returns the UTC deadline instant from either an explicit
// local wall-clock deadline resolved in time_zone, or a legacy RFC3339 instant.
// On failure it returns the offending field and message so the handler can
// surface a field-scoped validation error.
func resolveDeadline(fields deadlineFields, required bool) (time.Time, string, string) {
	if fields.DueLocalDate != "" || fields.DueLocalTime != "" {
		if fields.DueDate != "" {
			return time.Time{}, "due_date", "must not be supplied with due_local_date or due_local_time"
		}
		if fields.DueLocalDate == "" {
			return time.Time{}, "due_local_date", "is required with due_local_time"
		}
		if fields.DueLocalTime == "" {
			return time.Time{}, "due_local_time", "is required with due_local_date"
		}
		deadline, err := daily.ResolveLocalDeadline(fields.DueLocalDate, fields.DueLocalTime, fields.TimeZone)
		if err != nil {
			return time.Time{}, "due_local_date", "must be a valid local date and time"
		}
		return deadline, "", ""
	}
	if fields.DueDate == "" {
		if required {
			return time.Time{}, "due_date", "due_date or a local deadline is required"
		}
		return time.Time{}, "", ""
	}
	deadline, err := time.Parse(time.RFC3339, fields.DueDate)
	if err != nil {
		return time.Time{}, "due_date", "must be a valid RFC3339 timestamp"
	}
	return deadline, "", ""
}

// parseLegacyDateRange preserves the pre-#148 `date`/`due_date` filter contract:
// `date` wins over its `due_date` alias, and either a YYYY-MM-DD calendar day or
// an RFC3339 instant selects the single UTC calendar day it falls in.
func parseLegacyDateRange(date, dueDate string) (*time.Time, *time.Time, string) {
	value := date
	if value == "" {
		value = dueDate
	}
	if value == "" {
		return nil, nil, ""
	}
	day, err := time.Parse("2006-01-02", value)
	if err != nil {
		instant, rfcErr := time.Parse(time.RFC3339, value)
		if rfcErr != nil {
			return nil, nil, "date must be YYYY-MM-DD or RFC3339"
		}
		day = instant
	}
	from := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 1)
	return &from, &to, ""
}

// maxLengthError renders the shared "at most N characters" field message from
// the domain limit so the API and domain cannot drift.
func maxLengthError(limit int) string {
	return fmt.Sprintf("must be at most %d characters", limit)
}

// writePlayerNotReady reports the retryable provisioning outcome (503) that the
// frontend maps to a typed not-ready state.
func writePlayerNotReady(w http.ResponseWriter) {
	sharedhttp.WriteError(w, http.StatusServiceUnavailable, dailyPlayerNotReadyCode, "Daily player state is not ready")
}

func parsePageLimit(w http.ResponseWriter, raw string) (int, bool) {
	limit, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || limit < 1 {
		sharedhttp.WriteValidationError(w, map[string]string{"limit": "must be a positive integer"})
		return 0, false
	}
	if limit > int64(daily.MaxHistoryPageSize) {
		sharedhttp.WriteValidationError(w, map[string]string{
			"limit": fmt.Sprintf("must be at most %d", daily.MaxHistoryPageSize),
		})
		return 0, false
	}
	return int(limit), true
}

func dailyDifficultyToResponse(item daily.DifficultyMetadata) dailyDifficultyResponse {
	return dailyDifficultyResponse{
		Difficulty:      string(item.Difficulty),
		RewardMaterials: item.RewardMaterials,
		DamageAmount:    item.DamageAmount,
	}
}

func dailyCompletionToResponse(item daily.Completion) dailyCompletionResponse {
	return dailyCompletionResponse{
		dailyResponse:    dailyToResponse(item.Daily),
		AwardedMaterials: item.AwardedMaterials,
	}
}

func dailyToResponse(item daily.Daily) dailyResponse {
	localDate, localTime := formatLocalDeadline(item.DueDate, item.TimeZone)
	return dailyResponse{
		ID:           item.ID.String(),
		UserID:       item.UserID.String(),
		Title:        item.Title,
		Description:  item.Description,
		Difficulty:   string(item.Difficulty),
		DueDate:      formatTime(item.DueDate),
		TimeZone:     item.TimeZone,
		DueLocalDate: localDate,
		DueLocalTime: localTime,
		Status:       string(item.Status),
		CreatedAt:    formatTime(item.CreatedAt),
		UpdatedAt:    formatTime(item.UpdatedAt),
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func formatOptionalTime(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

func dailyHistoryToResponse(item daily.DailyHistory) dailyHistoryResponse {
	localDate, localTime := formatLocalDeadline(item.DueDate, item.TimeZone)
	return dailyHistoryResponse{
		ID:           item.ID.String(),
		DailyID:      item.DailyID.String(),
		UserID:       item.UserID.String(),
		Title:        item.Title,
		Description:  item.Description,
		Difficulty:   string(item.Difficulty),
		DueDate:      formatTime(item.DueDate),
		TimeZone:     item.TimeZone,
		DueLocalDate: localDate,
		DueLocalTime: localTime,
		Status:       string(item.Status),
		CompletedAt:  formatOptionalTime(item.CompletedAt),
		MissedAt:     formatOptionalTime(item.MissedAt),
		ArchivedAt:   formatTime(item.ArchivedAt),
	}
}

func dailyStreakToResponse(item daily.DailyStreak) dailyStreakResponse {
	return dailyStreakResponse{
		DailyID:        item.DailyID.String(),
		Title:          item.Title,
		IsDeleted:      item.IsDeleted,
		CurrentStreak:  item.CurrentStreak,
		BestStreak:     item.BestStreak,
		FrozenByPause:  item.FrozenByPause,
		LastResolvedAt: formatOptionalTime(item.LastResolvedAt),
	}
}

func formatLocalDeadline(dueDate time.Time, timeZone string) (string, string) {
	location, err := daily.LoadTimeZone(timeZone)
	if err != nil || dueDate.IsZero() {
		return "", ""
	}
	local := dueDate.In(location)
	return local.Format("2006-01-02"), local.Format("15:04")
}

func consistencySummaryToResponse(summary daily.ConsistencySummary) consistencySummaryResponse {
	series := make([]consistencyDayPointResponse, len(summary.DailySeries))
	for i, point := range summary.DailySeries {
		series[i] = consistencyDayPointResponse{
			Date:           point.Date,
			CompletedCount: point.CompletedCount,
			MissedCount:    point.MissedCount,
			SkippedCount:   point.SkippedCount,
		}
	}
	perDaily := make([]perDailyConsistencyResponse, len(summary.PerDaily))
	for i, item := range summary.PerDaily {
		perDaily[i] = perDailyConsistencyResponse{
			DailyID:         item.DailyID.String(),
			Title:           item.Title,
			IsDeleted:       item.IsDeleted,
			CompletedCount:  item.CompletedCount,
			MissedCount:     item.MissedCount,
			SkippedCount:    item.SkippedCount,
			ConsistencyRate: item.ConsistencyRate,
		}
	}
	return consistencySummaryResponse{
		Window:            string(summary.Window),
		TimeZone:          summary.TimeZone,
		CompletedCount:    summary.CompletedCount,
		MissedCount:       summary.MissedCount,
		SkippedCount:      summary.SkippedCount,
		ConsistencyRate:   summary.ConsistencyRate,
		DailySeries:       series,
		PerDaily:          perDaily,
		PerDailyTruncated: summary.PerDailyTruncated,
	}
}
