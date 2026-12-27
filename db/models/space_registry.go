package models

import (
	"gorm.io/gorm"
)

func init() {
	registerModel(&SpaceRegistry{})
}

// SpaceRegistryStatus tracks the lifecycle state of a registered space.
type SpaceRegistryStatus string

const (
	// SpaceRegistryStatusActive: the space exists on the renter and accepts
	// uploads. Only status is created today; deactivation would keep the row
	// (and its key material) while rejecting new writes.
	SpaceRegistryStatusActive SpaceRegistryStatus = "active"
)

// SpaceRegistry records a user's shared space on a storage protocol. Each
// user has at most one space per protocol (UNIQUE(UserID, Protocol), defined
// in the SQL migrations). SpacePublicKey is the hex-encoded ed25519 public
// key that identifies the space on the renter; SpaceKeySeed is the
// hex-encoded ed25519 seed used to derive sealed access — it is secret and
// must never be serialized or logged.
type SpaceRegistry struct {
	gorm.Model
	UserID         uint   `json:"user_id"`
	User           User   `gorm:"foreignKey:UserID" json:"-"`
	Protocol       string              `json:"protocol"`
	SpacePublicKey string              `json:"space_public_key"`
	SpaceKeySeed   string              `json:"-"`
	Status         SpaceRegistryStatus `gorm:"default:active" json:"status"`
}

func (SpaceRegistry) TableName() string {
	return "space_registry"
}