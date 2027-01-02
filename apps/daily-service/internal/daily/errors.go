package daily

import "errors"

var (
	// ErrDailyNotFound indicates the requested daily task does not exist.
	ErrDailyNotFound = errors.New("daily not found")

	// ErrDailyNotPending indicates a mutation was attempted on a daily that is not pending.
	ErrDailyNotPending = errors.New("daily is not pending")

	// ErrDailyAlreadyCompleted indicates completion was attempted on a non-pending daily.
	ErrDailyAlreadyCompleted = errors.New("daily already completed")

	// ErrInvalidDifficulty indicates an unsupported difficulty tier.
	ErrInvalidDifficulty = errors.New("invalid difficulty")

	// ErrInvalidTimeZone indicates an unsupported IANA time zone.
	ErrInvalidTimeZone = errors.New("invalid daily time zone")

	// ErrInvalidHistoryCursor indicates a continuation token that is malformed,
	// tampered with, or no longer structurally recognisable. The handler maps it
	// to a field-scoped validation error without echoing the token's contents.
	ErrInvalidHistoryCursor = errors.New("invalid daily history cursor")

	// ErrInvalidStreakCursor indicates a streak continuation token that is
	// malformed, tampered with, or no longer structurally recognisable.
	ErrInvalidStreakCursor = errors.New("invalid daily streak cursor")

	// ErrTitleTooLong indicates a Daily title exceeds MaxTitleLength.
	ErrTitleTooLong = errors.New("daily title exceeds maximum length")

	// ErrDescriptionTooLong indicates a Daily description exceeds MaxDescriptionLength.
	ErrDescriptionTooLong = errors.New("daily description exceeds maximum length")

	// ErrPlayerNotReady indicates the Player's Daily state has not finished
	// provisioning: the user.created consumer has not yet populated users_cache,
	// so Daily facts cannot be established. It is retryable, not terminal.
	ErrPlayerNotReady = errors.New("daily player state not ready")

	// ErrInvalidHistoryStatus indicates an unsupported Daily History status filter.
	ErrInvalidHistoryStatus = errors.New("invalid daily history status")

	// ErrInvalidDateRange indicates a [from, to) instant range where from is not before to.
	ErrInvalidDateRange = errors.New("invalid date range: to must be after from")

	// ErrInvalidConsistencyWindow indicates an unsupported consistency rolling window.
	ErrInvalidConsistencyWindow = errors.New("invalid consistency window")

	// ErrSafeOrbitAlreadyActive indicates Safe Orbit is already active for the Player.
	ErrSafeOrbitAlreadyActive = errors.New("safe orbit already active")

	// ErrSafeOrbitNotActive indicates no Safe Orbit interval is currently active for the Player.
	ErrSafeOrbitNotActive = errors.New("safe orbit not active")

	// ErrSafeOrbitMinDuration indicates a requested Safe Orbit end or manual exit
	// would violate the 1-hour minimum duration.
	ErrSafeOrbitMinDuration = errors.New("safe orbit minimum duration is 1 hour")
)
