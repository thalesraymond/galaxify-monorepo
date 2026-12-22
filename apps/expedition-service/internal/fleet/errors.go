package fleet

import "errors"

var (
	// ErrInvalidInput indicates a caller-supplied argument failed domain validation.
	ErrInvalidInput = errors.New("invalid fleet input")

	// ErrAlreadyInFleet indicates the player already belongs to an active Fleet.
	ErrAlreadyInFleet = errors.New("player already in a fleet")

	// ErrFleetFull indicates the Fleet has reached its maximum member capacity.
	ErrFleetFull = errors.New("fleet is full")

	// ErrOwnerRequired indicates an owner-only operation was attempted by a non-owner member.
	ErrOwnerRequired = errors.New("fleet owner role required")

	// ErrFleetNotFound indicates the player is not in an active Fleet or the target member is absent.
	ErrFleetNotFound = errors.New("fleet not found")

	// ErrInvitationInvalid uniformly reports unknown, expired, revoked, or already-used invite codes.
	ErrInvitationInvalid = errors.New("fleet invitation invalid")

	// ErrGoalAlreadyActive indicates the Fleet already has an ACTIVE goal.
	ErrGoalAlreadyActive = errors.New("fleet goal already active")

	// ErrCannotKickSelf indicates an owner attempted to kick themselves.
	ErrCannotKickSelf = errors.New("cannot kick yourself from fleet")

	// ErrConcurrentMembershipChange indicates the player's Fleet membership kept
	// changing across lock retries and callers should retry the operation.
	ErrConcurrentMembershipChange = errors.New("fleet membership changed concurrently during lock")
)
