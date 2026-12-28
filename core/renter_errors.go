package core

import (
	"net/http"
)

const renterErrorNamespace = "renter"

type RenterErrorType = ErrorType

const (
	// ErrKeyRenterObjectNotImportable marks a stored object that ImportObjectToSpace
	// cannot reconstruct: no renter_objects row, a status other than uploaded, or
	// empty sealed_data. Callers fall back to upload; the import path never fabricates bytes.
	ErrKeyRenterObjectNotImportable RenterErrorType = "ErrRenterObjectNotImportable"
)

var defaultRenterErrorMessages = map[RenterErrorType]ErrorDefinition{
	ErrKeyRenterObjectNotImportable: {
		Key:     ErrKeyRenterObjectNotImportable,
		Message: "Stored object has no sealed record to import from",
	},
}

var renterErrorCodeToHttpStatus = map[RenterErrorType]int{
	ErrKeyRenterObjectNotImportable: http.StatusConflict,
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
