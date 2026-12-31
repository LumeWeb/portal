package core

import (
	"errors"
	"net/http"
)

const renterErrorNamespace = "renter"

type RenterErrorType = ErrorType

const (
	// ErrKeyRenterObjectNotImportable marks a stored object that ImportObjectToSpace
	// cannot reconstruct: no renter_objects row, a status other than uploaded, or
	// empty sealed_data. Callers fall back to upload; the import path never fabricates bytes.
	ErrKeyRenterObjectNotImportable RenterErrorType = "ErrRenterObjectNotImportable"

	// ErrKeyInsufficientRedundancy marks an object whose sealed footprint is below the configured
	// data+parity expansion. The ratio is a footprint proxy, not proof that every sector landed.
	// Uploads fail closed on this key.
	ErrKeyInsufficientRedundancy RenterErrorType = "ErrInsufficientRedundancy"
)

// ErrInsufficientRedundancy is the unwrap sentinel behind ErrKeyInsufficientRedundancy so callers
// can match it with errors.Is; it is distinct from every other renter sentinel.
var ErrInsufficientRedundancy = errors.New("sealed object redundancy below configured erasure-coded expansion")

var defaultRenterErrorMessages = map[RenterErrorType]ErrorDefinition{
	ErrKeyRenterObjectNotImportable: {
		Key:     ErrKeyRenterObjectNotImportable,
		Message: "Stored object has no sealed record to import from",
	},
	ErrKeyInsufficientRedundancy: {
		Key:     ErrKeyInsufficientRedundancy,
		Message: "Sealed object does not reach the configured erasure-coded redundancy",
	},
}

var renterErrorCodeToHttpStatus = map[RenterErrorType]int{
	ErrKeyRenterObjectNotImportable: http.StatusConflict,
	ErrKeyInsufficientRedundancy:    http.StatusConflict,
}

func init() {
	MustRegisterNamespace(renterErrorNamespace)
	MustRegisterDefaultErrorMessages(renterErrorNamespace, defaultRenterErrorMessages)
	MustRegisterErrorCodes(renterErrorNamespace, renterErrorCodeToHttpStatus)
}

// NewRenterError creates a new Error instance using the core error registry.
func NewRenterError(key RenterErrorType, err error, args ...interface{}) *Error {
	return NewError(renterErrorNamespace, key, err, args...)
}

// IsRenterError checks if the error is a renter error.
func IsRenterError(err error) bool {
	return IsNamespaceError(err, renterErrorNamespace)
}

// AsRenterError casts the error to a Error if possible.
func AsRenterError(err error) *Error {
	if err == nil {
		return nil
	}
	e, ok := err.(*Error)
	if !ok {
		return nil
	}
	if !e.IsNamespace(renterErrorNamespace) {
		return nil
	}
	return e
}

// IsRenterErrorType checks if the error is a specific renter error type.
func IsRenterErrorType(err error, errorType RenterErrorType) bool {
	if err == nil {
		return false
	}
	e := AsRenterError(err)
	if e == nil {
		return false
	}
	return e.IsErrorType(errorType)
}
