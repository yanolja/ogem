package files

import "errors"

var (
	// ErrAccessDenied is returned when a caller lacks a valid access Scope.
	ErrAccessDenied = errors.New("file access denied")

	// ErrNotFound is returned when a file does not exist or is outside the caller's Scope.
	ErrNotFound = errors.New("file not found")

	// ErrInvalidPurpose is returned when a file upload specifies an unsupported purpose.
	ErrInvalidPurpose = errors.New("invalid purpose")
)

// scopeKind is the closed 3-state access mode for file operations.
// Zero value is scopeDenied (fail-closed).
type scopeKind uint8

const (
	scopeDenied scopeKind = iota
	scopeOwner
	scopeAdmin
)

// Scope is an immutable, fail-closed access capability passed across the files boundary.
// Its zero value denies all operations. Invalid combinations (e.g. an empty owner ID)
// cannot be constructed.
type Scope struct {
	kind    scopeKind
	ownerID string // invariant: non-empty iff kind == scopeOwner
}

// AdminScope grants full access across all files (e.g. master API key or open single-tenant mode).
func AdminScope() Scope {
	return Scope{kind: scopeAdmin}
}

// OwnerScope restricts all operations strictly to files owned by ownerID.
// Passing an empty ownerID fails closed to a denied Scope.
func OwnerScope(ownerID string) Scope {
	if ownerID == "" {
		return Scope{}
	}
	return Scope{kind: scopeOwner, ownerID: ownerID}
}

func (s Scope) allowed() bool {
	return s.kind == scopeAdmin || (s.kind == scopeOwner && s.ownerID != "")
}

func (s Scope) canAccess(fileOwner string) bool {
	switch s.kind {
	case scopeAdmin:
		return true
	case scopeOwner:
		return s.ownerID != "" && fileOwner != "" && fileOwner == s.ownerID
	default:
		return false
	}
}

func (s Scope) ownerForUpload() string {
	if s.kind == scopeOwner {
		return s.ownerID
	}
	return ""
}
