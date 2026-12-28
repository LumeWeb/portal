package models

import (
	"gorm.io/gorm"
)

func init() {
	registerModel(&RenterSpace{})
}

// RenterSpace records a user's shared space on a storage protocol (sia backend); one
// per user per protocol, settled by UNIQUE(UserID, Protocol). SpaceKeySeed opens the
// space and is secret; SyncCursor is its sealed-data sync resume point.
type RenterSpace struct {
	gorm.Model
	UserID         uint   `json:"user_id"`
	User           User   `gorm:"foreignKey:UserID" json:"-"`
	Protocol       string `json:"protocol"`
	SpacePublicKey string `json:"space_public_key"`
	SpaceKeySeed   string `json:"-"`
	SyncCursor     string `json:"-"`
}

func (RenterSpace) TableName() string {
	return "renter_spaces"
}
