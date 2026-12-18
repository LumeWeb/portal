package core

import (
	"context"
	"encoding/json"

	"go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/queryutil"
)

const USER_SERVICE = "user"

type UserService interface {
	// Exists checks if a record with the given conditions exists.
	Exists(ctx context.Context, model any, conditions map[string]any) (bool, any, error)

	// EmailExists checks if an email already exists in the system.
	EmailExists(ctx context.Context, email string) (bool, *models.User, error)

	// KeyIdentityExists checks if a key identity of the given type exists.
	// Returns the KeyIdentity record if found.
	KeyIdentityExists(ctx context.Context, keyType string, key string) (bool, *models.KeyIdentity, error)

	// AccountExists checks if an account with the given ID exists.
	AccountExists(ctx context.Context, id uint) (bool, *models.User, error)

	// HashPassword hashes the provided password using bcrypt.
	HashPassword(password string) (string, error)

	// CreateAccount creates a new user account with the given email and password.
	CreateAccount(ctx context.Context, email string, password string, verifyEmail bool, opts ...CreateAccountOption) (*models.User, error)

	// UpdateAccountInfo updates the account information of the user with the given ID.
	UpdateAccountInfo(ctx context.Context, userId uint, info map[string]any) error

	// UpdateAccountName updates the first and last name of the user with the given ID.
	UpdateAccountName(ctx context.Context, userId uint, firstName string, lastName string) error

	// UpdateAccountEmail updates the email of the user with the given ID after verifying the password.
	UpdateAccountEmail(ctx context.Context, userId uint, email string, password string) error

	// UpdateAccountPassword updates the password of the user with the given ID after verifying the old password.
	UpdateAccountPassword(ctx context.Context, userId uint, password string, newPassword string) error

	// AddKeyIdentity links a key identity to a user account.
	// keyType is a registry key (e.g., "ethereum", "solana").
	// metadata is optional type-specific data (chain_id, relays, etc.).
	// If metadata is nil, it defaults to empty JSON {}.
	AddKeyIdentity(ctx context.Context, userId uint, keyType string, key string, metadata json.RawMessage) error

	// RemoveKeyIdentity unlinks a key identity from a user account.
	// Only removes the key if it belongs to the given user.
	// Returns an error if the key is not found or does not belong to the user.
	RemoveKeyIdentity(ctx context.Context, userId uint, keyType string, key string) error

	// ListKeyIdentities returns all key identities linked to the given user.
	ListKeyIdentities(ctx context.Context, userId uint, filters []queryutil.CrudFilter, sorts []queryutil.Sort, pagination queryutil.Pagination) ([]*models.KeyIdentity, int64, error)

	// SendEmailVerification sends an email verification email to the user with the given ID.
	// It returns an error if any.
	SendEmailVerification(ctx context.Context, userId uint) error

	// VerifyEmail verifies the email for the given email address and token.
	// It returns an error if any.
	VerifyEmail(ctx context.Context, email string, token string) error

	// IsAccountVerified checks if the email of the user with the given ID is verified.
	IsAccountVerified(ctx context.Context, userId uint) (bool, error)

	// DeleteAccount deletes the account of the user with the given ID.
	DeleteAccount(ctx context.Context, userId uint) error

	// RequestAccountDeletion requests the deletion of the account of the user with the given ID.
	RequestAccountDeletion(ctx context.Context, userId uint, userIP string) error

	// IsAccountPendingDeletion checks if the account deletion is pending for the user with the given ID.
	IsAccountPendingDeletion(ctx context.Context, userId uint) (bool, error)

	// GetAccountsPendingDeletion returns a list of accounts that are pending deletion.
	GetAccountsPendingDeletion(ctx context.Context) ([]*models.User, error)

	Service
}

// CreateAccountOption configures UserService.CreateAccount behavior.
type CreateAccountOption func(*CreateAccountOptions)

// CreateAccountOptions holds the tunables for UserService.CreateAccount.
type CreateAccountOptions struct {
	// BootstrapAdmin controls whether the first account in an empty database is
	// promoted to the portal administrator. Enabled by default.
	BootstrapAdmin bool
	// InternalAnonEmail opts a caller into creating accounts whose email uses
	// the anonymous wallet-registration format (AnonEmailFormat). Only the
	// internal key-identity registration path should set this; all other
	// callers must leave it false so they cannot squat anon emails.
	InternalAnonEmail bool
}

// WithInternalAnonEmail opts a caller into the anon email format reserved for
// internal wallet registration. Without it, CreateAccount rejects emails
// matching AnonEmailFormat.
func WithInternalAnonEmail(enabled bool) CreateAccountOption {
	return func(o *CreateAccountOptions) {
		o.InternalAnonEmail = enabled
	}
}

// WithBootstrapAdmin controls whether CreateAccount promotes the first account
// in an empty database to administrator. Pass false for unauthenticated
// provisioning paths (e.g. social login) so the first external identity cannot
// self-appoint as admin.
func WithBootstrapAdmin(enabled bool) CreateAccountOption {
	return func(o *CreateAccountOptions) {
		o.BootstrapAdmin = enabled
	}
}
