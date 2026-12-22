package events

const (
	// ExpeditionFundingRequestedEventType is emitted by expedition-service when a Player requests an Expedition launch.
	ExpeditionFundingRequestedEventType = "expedition.funding_requested"
	// ExpeditionFundingConfirmedEventType is emitted by ship-service after atomically debiting materials.
	ExpeditionFundingConfirmedEventType = "expedition.funding_confirmed"
	// ExpeditionFundingRejectedEventType is emitted by ship-service when a Ship cannot fund the requested investment.
	ExpeditionFundingRejectedEventType = "expedition.funding_rejected"

	// ExpeditionFundingVersion1 is the current payload version for the expedition funding events.
	ExpeditionFundingVersion1 = 1

	// ExpeditionFundingRejectReasonInsufficientMaterials indicates the Ship lacked materials to fund the Expedition.
	ExpeditionFundingRejectReasonInsufficientMaterials = "INSUFFICIENT_MATERIALS"
)

// ExpeditionFundingRequested requests an authoritative atomic material debit for an Expedition launch.
type ExpeditionFundingRequested struct {
	Version           int    `json:"version"`            // 1
	ExpeditionID      string `json:"expedition_id"`      // UUID
	UserID            string `json:"user_id"`            // UUID
	MaterialsInvested int    `json:"materials_invested"` // > 0
}

// ExpeditionFundingConfirmed reports that ship-service atomically debited materials for an Expedition.
type ExpeditionFundingConfirmed struct {
	Version           int    `json:"version"`            // 1
	ExpeditionID      string `json:"expedition_id"`      // UUID
	UserID            string `json:"user_id"`            // UUID
	MaterialsInvested int    `json:"materials_invested"` // > 0
	HullHealth        int    `json:"hull_health"`        // 0-100
	MaterialsBalance  int    `json:"materials_balance"`  // >= 0
}

// ExpeditionFundingRejected reports that ship-service rejected funding without mutating the Ship.
type ExpeditionFundingRejected struct {
	Version           int    `json:"version"`            // 1
	ExpeditionID      string `json:"expedition_id"`      // UUID
	UserID            string `json:"user_id"`            // UUID
	MaterialsInvested int    `json:"materials_invested"` // > 0
	Reason            string `json:"reason"`             // "INSUFFICIENT_MATERIALS"
}
