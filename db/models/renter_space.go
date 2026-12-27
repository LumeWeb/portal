package models

import (
	"gorm.io/gorm"
)

func init() {
	registerModel(&RenterSpace{})
}

// RenterSpace records a user's shared space on a storage protocol (sia backend).
// Each user has at most one space per protocol, settled by the UNIQUE(UserID,
// Protocol) constraint in the migrations. SpaceKeySeed opens the space and is secret.
type RenterSpace struct {
	gorm.Model
	UserID         uint   `json:"user_id"`
	User           User   `gorm:"foreignKey:UserID" json:"-"`
	Protocol       string `json:"protocol"`
	SpacePublicKey string `json:"space_public_key"`
	SpaceKeySeed   string `json:"-"`
}

func (RenterSpace) TableName() string {
	return "renter_spaces"
}
