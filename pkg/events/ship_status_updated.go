package events

const (
	ShipStatusUpdatedVersion1 = 1
	ShipStatusUpdatedVersion2 = 2
)

type ShipStatusUpdated struct {
	Version          int    `json:"version"`            // 2 (1 is legacy)
	UserID           string `json:"user_id"`            // UUID
	HullHealth       int    `json:"hull_health"`        // 0-100
	MaterialsBalance int    `json:"materials_balance"`
	Revision         int64  `json:"revision,omitempty"` // positive per-Ship aggregate revision (required in v2)
}
