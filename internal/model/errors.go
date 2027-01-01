package model

import (
	"errors"
	"fmt"
	"time"
)

// Sentinel errors for archive operations (usable with errors.Is).
var (
	ErrArchive              = errors.New("archive error")
	ErrArchiveOffline       = errors.New("archive mount offline")
	ErrArchiveCorrupt       = errors.New("archive corrupt")
	ErrArchiveActiveSession = errors.New("archive active session")
	ErrArchiveVerification  = errors.New("archive verification failed")
	ErrArchiveRelocated     = errors.New("archive session relocated")
)

// ArchiveError is the base typed error for all sessiondex archive operations.
// All concrete archive error types match both errors.Is(err, ErrArchive) and
// errors.As(err, new(*ArchiveError)).
type ArchiveError struct {
	Message string
	Cause   error
}

func NewArchiveError(msg string, cause ...error) *ArchiveError {
	var c error
	if len(cause) > 0 {
		c = cause[0]
	}
	return &ArchiveError{Message: msg, Cause: c}
}

func (e *ArchiveError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return ErrArchive.Error()
}

func (e *ArchiveError) Unwrap() error {
	return e.Cause
}

func (e *ArchiveError) Is(target error) bool {
	return target == ErrArchive
}

// ArchiveOfflineError is returned when an archive bundle lives on a missing or
// unmounted archive root (matching Python ArchiveOfflineError).
type ArchiveOfflineError struct {
	MountID  string
	Label    string
	RootPath string
	Relpath  string
	Message  string
	Cause    error
}

func NewArchiveOfflineError(mountID, label, rootPath, relpath, message string) *ArchiveOfflineError {
	effLabel := label
	if effLabel == "" {
		effLabel = mountID
	}
	return &ArchiveOfflineError{
		MountID:  mountID,
		Label:    effLabel,
		RootPath: rootPath,
		Relpath:  relpath,
		Message:  message,
	}
}

func (e *ArchiveOfflineError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	desc := e.Label
	if desc == "" {
		desc = e.MountID
	}
	if desc == "" {
		desc = "unknown"
	}
	loc := ""
	if e.RootPath != "" {
		loc = " at " + e.RootPath
	}
	target := ""
	if e.Relpath != "" {
		target = " (" + e.Relpath + ")"
	}
	return fmt.Sprintf(
		"Archive mount '%s'%s is offline or unavailable%s. Attach/mount the archive volume and retry.",
		desc, loc, target,
	)
}

func (e *ArchiveOfflineError) Unwrap() error {
	return e.Cause
}

func (e *ArchiveOfflineError) Is(target error) bool {
	return target == ErrArchiveOffline || target == ErrArchive
}

func (e *ArchiveOfflineError) As(target any) bool {
	if ae, ok := target.(**ArchiveError); ok {
		*ae = &ArchiveError{Message: e.Error(), Cause: e.Cause}
		return true
	}
	return false
}

// ArchiveCorruptError is returned when a .sdx container or internal structure
// is malformed or corrupt.
type ArchiveCorruptError struct {
	Message string
	Cause   error
}

func NewArchiveCorruptError(msg string, cause ...error) *ArchiveCorruptError {
	var c error
	if len(cause) > 0 {
		c = cause[0]
	}
	return &ArchiveCorruptError{Message: msg, Cause: c}
}

func (e *ArchiveCorruptError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return ErrArchiveCorrupt.Error()
}

func (e *ArchiveCorruptError) Unwrap() error {
	return e.Cause
}

func (e *ArchiveCorruptError) Is(target error) bool {
	return target == ErrArchiveCorrupt || target == ErrArchive
}

func (e *ArchiveCorruptError) As(target any) bool {
	if ae, ok := target.(**ArchiveError); ok {
		*ae = &ArchiveError{Message: e.Error(), Cause: e.Cause}
		return true
	}
	return false
}

// ArchiveActiveSessionError is returned when refusing to mutate or purge an
// active/locked live session.
type ArchiveActiveSessionError struct {
	Message string
	Cause   error
}

func NewArchiveActiveSessionError(msg string, cause ...error) *ArchiveActiveSessionError {
	var c error
	if len(cause) > 0 {
		c = cause[0]
	}
	return &ArchiveActiveSessionError{Message: msg, Cause: c}
}

func (e *ArchiveActiveSessionError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return ErrArchiveActiveSession.Error()
}

func (e *ArchiveActiveSessionError) Unwrap() error {
	return e.Cause
}

func (e *ArchiveActiveSessionError) Is(target error) bool {
	return target == ErrArchiveActiveSession || target == ErrArchive
}

func (e *ArchiveActiveSessionError) As(target any) bool {
	if ae, ok := target.(**ArchiveError); ok {
		*ae = &ArchiveError{Message: e.Error(), Cause: e.Cause}
		return true
	}
	return false
}

// ArchiveVerificationError is returned when checksum, schema, manifest, or
// receipt verification fails.
type ArchiveVerificationError struct {
	Message string
	Cause   error
}

func NewArchiveVerificationError(msg string, cause ...error) *ArchiveVerificationError {
	var c error
	if len(cause) > 0 {
		c = cause[0]
	}
	return &ArchiveVerificationError{Message: msg, Cause: c}
}

func (e *ArchiveVerificationError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return ErrArchiveVerification.Error()
}

func (e *ArchiveVerificationError) Unwrap() error {
	return e.Cause
}

func (e *ArchiveVerificationError) Is(target error) bool {
	return target == ErrArchiveVerification || target == ErrArchive
}

func (e *ArchiveVerificationError) As(target any) bool {
	if ae, ok := target.(**ArchiveError); ok {
		*ae = &ArchiveError{Message: e.Error(), Cause: e.Cause}
		return true
	}
	return false
}

// ArchiveRelocatedError is returned when a session was migrated off-host and
// only a ledger stub remains (matching Python ArchiveRelocatedError).
type ArchiveRelocatedError struct {
	Agent     string
	SessionID string
	DestLabel string
	MovedAt   int64
	MountID   string
	Message   string
	Cause     error
}

func NewArchiveRelocatedError(agent, sessionID, destLabel string, movedAt int64, mountID, message string) *ArchiveRelocatedError {
	return &ArchiveRelocatedError{
		Agent:     agent,
		SessionID: sessionID,
		DestLabel: destLabel,
		MovedAt:   movedAt,
		MountID:   mountID,
		Message:   message,
	}
}

func (e *ArchiveRelocatedError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	when := ""
	if e.MovedAt > 0 {
		when = " on " + time.UnixMilli(e.MovedAt).UTC().Format("2006-01-02")
	}
	dest := e.DestLabel
	if dest == "" {
		dest = e.MountID
	}
	if dest == "" {
		dest = "external archive"
	}
	sidRef := e.SessionID
	if e.Agent != "" {
		sidRef = e.Agent + "/" + e.SessionID
	}
	return fmt.Sprintf("Session %s was losslessly moved off-host to '%s'%s.", sidRef, dest, when)
}

func (e *ArchiveRelocatedError) Unwrap() error {
	return e.Cause
}

func (e *ArchiveRelocatedError) Is(target error) bool {
	return target == ErrArchiveRelocated || target == ErrArchive
}

func (e *ArchiveRelocatedError) As(target any) bool {
	if ae, ok := target.(**ArchiveError); ok {
		*ae = &ArchiveError{Message: e.Error(), Cause: e.Cause}
		return true
	}
	return false
}
