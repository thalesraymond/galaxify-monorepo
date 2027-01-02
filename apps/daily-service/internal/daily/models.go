package daily

import (
	"time"

	"github.com/google/uuid"
)

// Difficulty represents the task difficulty level.
type Difficulty string

// Valid difficulty levels
const (
	DifficultyEasy   Difficulty = "EASY"
	DifficultyMedium Difficulty = "MEDIUM"
	DifficultyHard   Difficulty = "HARD"
)

var validDifficulties = map[Difficulty]struct{}{
	DifficultyEasy:   {},
	DifficultyMedium: {},
	DifficultyHard:   {},
}

// IsValidDifficulty checks if the given difficulty tier is supported.
func IsValidDifficulty(d Difficulty) bool {
	_, ok := validDifficulties[d]
	return ok
}

// Status represents the state of a daily task in its lifecycle.
type Status string

// Valid task statuses
const (
	StatusPending   Status = "PENDING"
	StatusCompleted Status = "COMPLETED"
	StatusMissed    Status = "MISSED"
	StatusSkipped   Status = "SKIPPED"
)

var validStatuses = map[Status]struct{}{
	StatusPending:   {},
	StatusCompleted: {},
	StatusMissed:    {},
	StatusSkipped:   {},
}

var validActiveStatuses = map[Status]struct{}{
	StatusPending:   {},
	StatusCompleted: {},
	StatusMissed:    {},
}

var validHistoryStatuses = map[Status]struct{}{
	StatusCompleted: {},
	StatusMissed:    {},
	StatusSkipped:   {},
}

// IsValidStatus checks if the given status is supported.
func IsValidStatus(s Status) bool {
	_, ok := validStatuses[s]
	return ok
}

// IsValidActiveStatus checks if the given status is supported for active Daily filtering.
func IsValidActiveStatus(s Status) bool {
	_, ok := validActiveStatuses[s]
	return ok
}

// IsValidHistoryStatus checks if the given status is supported for Daily History entries and filtering.
func IsValidHistoryStatus(s Status) bool {
	_, ok := validHistoryStatuses[s]
	return ok
}

// Content length limits for a Daily. They mirror the web form limits in the
// Web Frontend Specification §5.3 and bound both create and update.
const (
	MaxTitleLength       = 120
	MaxDescriptionLength = 1000
)

// DifficultyMetadata describes the backend-owned reward and missed-hull-damage
// facts for one difficulty tier. It is the single source of truth for the
// difficulty metadata endpoint and the awarded-material effect of completion.
type DifficultyMetadata struct {
	Difficulty      Difficulty
	RewardMaterials int
	DamageAmount    int
}

// Daily represents a task in the domain model.
type Daily struct {
	ID          uuid.UUID
	UserID      uuid.UUID
	Title       string
	Description string
	Difficulty  Difficulty
	DueDate     time.Time
	TimeZone    string
	Status      Status
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// DailyHistory represents an archival log entry of a completed or missed daily task cycle.
type DailyHistory struct {
	ID          uuid.UUID
	DailyID     uuid.UUID
	UserID      uuid.UUID
	Title       string
	Description string
	Difficulty  Difficulty
	DueDate     time.Time
	TimeZone    string
	Status      Status
	CompletedAt *time.Time
	MissedAt    *time.Time
	ArchivedAt  time.Time
}

// Completion is the outcome of marking a Daily COMPLETED: the completed Daily
// plus the awarded-material effect sourced from the difficulty_rewards table.
type Completion struct {
	Daily
	AwardedMaterials int
}

// CreateInput defines parameters required to create a new daily task.
type CreateInput struct {
	UserID      uuid.UUID
	Title       string
	Description string
	Difficulty  Difficulty
	DueDate     time.Time
	TimeZone    string
}

// ListFilter defines optional filtering criteria when querying dailies.
type ListFilter struct {
	Status *Status
	From   *time.Time
	To     *time.Time
}

// HistoryQuery bounds one Daily History page. Limit is clamped to
// [1, MaxHistoryPageSize]; a non-positive Limit selects DefaultHistoryPageSize.
// Cursor is the opaque continuation token returned as the previous page's
// NextCursor; an empty Cursor starts at the newest occurrence. Status, From, To,
// and DailyID optionally narrow results before pagination.
type HistoryQuery struct {
	Limit   int
	Cursor  string
	Status  *Status
	From    *time.Time
	To      *time.Time
	DailyID *uuid.UUID
}

// ConsistencyWindow identifies a rolling consistency evaluation window.
type ConsistencyWindow string

const (
	ConsistencyWindow7d  ConsistencyWindow = "7d"
	ConsistencyWindow30d ConsistencyWindow = "30d"

	// MaxPerDailyConsistencyItems caps the per_daily breakdown to keep payloads bounded.
	MaxPerDailyConsistencyItems = 50
)

// IsValidConsistencyWindow checks whether w is a supported consistency window.
func IsValidConsistencyWindow(w ConsistencyWindow) bool {
	return w == ConsistencyWindow7d || w == ConsistencyWindow30d
}

// Days returns the number of contiguous local calendar days in the window.
func (w ConsistencyWindow) Days() int {
	if w == ConsistencyWindow7d {
		return 7
	}
	return 30
}

// ConsistencyQuery specifies the reporting window and IANA time zone for a
// read-time consistency summary.
type ConsistencyQuery struct {
	Window   ConsistencyWindow
	TimeZone string
}

// ConsistencyDayPoint holds the daily outcome counts for one local calendar date.
type ConsistencyDayPoint struct {
	Date           string
	CompletedCount int
	MissedCount    int
	SkippedCount   int
}

// PerDailyConsistency holds the consistency breakdown for one active or deleted Daily.
type PerDailyConsistency struct {
	DailyID         uuid.UUID
	Title           string
	IsDeleted       bool
	CompletedCount  int
	MissedCount     int
	SkippedCount    int
	ConsistencyRate *float64
}

// ConsistencySummary holds the read-time rolling consistency aggregates for a Player.
type ConsistencySummary struct {
	Window            ConsistencyWindow
	TimeZone          string
	CompletedCount    int
	MissedCount       int
	SkippedCount      int
	ConsistencyRate   *float64
	DailySeries       []ConsistencyDayPoint
	PerDaily          []PerDailyConsistency
	PerDailyTruncated bool
}

// HistoryPage is one stable descending page of a user's Daily History. Items
// never overlap or skip entries when traversed with NextCursor. NextCursor is
// empty exactly when this is the final page, so clients stop unambiguously on
// both an empty page and a partially-filled last page.
type HistoryPage struct {
	Items      []DailyHistory
	NextCursor string
}

// HistoryCursor is the unique, tie-breaker-complete position of the last item
// on a page: the (DueDate, ArchivedAt, ID) sort key the next page continues
// strictly after.
type HistoryCursor struct {
	DueDate    time.Time
	ArchivedAt time.Time
	ID         uuid.UUID
}

// DailyStreak is the informational per-Daily streak summary computed on read
// from daily_history. Streaks carry no material or hull effects.
type DailyStreak struct {
	DailyID        uuid.UUID
	Title          string
	IsDeleted      bool
	CurrentStreak  int
	BestStreak     int
	FrozenByPause  bool
	LastResolvedAt *time.Time
}

// StreaksQuery bounds one Daily Streaks page. Limit is clamped to
// [1, MaxHistoryPageSize]; a non-positive Limit selects DefaultHistoryPageSize.
// IncludeDeleted defaults to true at the HTTP boundary; when false, deleted
// Dailies are excluded.
type StreaksQuery struct {
	IncludeDeleted bool
	Limit          int
	Cursor         string
}

// StreaksPage is one deterministically ordered page of per-Daily streaks.
// NextCursor is empty exactly when this is the final page.
type StreaksPage struct {
	Items      []DailyStreak
	NextCursor string
}

// StreakCursor is the unique, tie-breaker-complete position of the last item on
// a streaks page: the (IsDeleted, CurrentStreak, BestStreak, DailyID) sort key
// the next page continues strictly after.
type StreakCursor struct {
	IsDeleted     bool
	CurrentStreak int
	BestStreak    int
	DailyID       uuid.UUID
}

// UpdateInput defines optional fields when editing a pending daily task.
type UpdateInput struct {
	Title       *string
	Description *string
	Difficulty  *Difficulty
	DueDate     *time.Time
	TimeZone    *string
}
