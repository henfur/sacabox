// Package mover is sacabox-files-mover: the only part of the file store with Incus access. It
// takes typed requests from sacabox-files alone (SO_PEERCRED) and runs fixed commands as uid
// 1000 in the inbox and outbox of declared, files-enabled, managed, running machines.
//
// It never parses guest tar data: collected streams are relayed unparsed to sacabox-files. The
// only guest output it reads is exit statuses, the bounded line output of its own scripts and
// stderr, which it only sanitizes and truncates.
package mover

import (
	"fmt"
	"net/http"
)

// Error is a refusal or failure with the error code of the control API (architecture 4.2).
type Error struct {
	Code string `json:"error"`
	Msg  string `json:"message"`
}

func (e *Error) Error() string { return e.Msg }

func errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

func status(code string) int {
	switch code {
	case "invalid_key", "invalid_name":
		return http.StatusBadRequest
	case "forbidden", "readonly":
		return http.StatusForbidden
	case "not_found", "not_enabled":
		return http.StatusNotFound
	case "guest_error":
		return http.StatusBadGateway
	case "conflict", "busy", "not_running", "not_prepared":
		return http.StatusConflict
	case "too_many_entries", "too_large":
		return http.StatusRequestEntityTooLarge
	case "unavailable":
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

type StatusResult struct {
	Running bool `json:"running"`
}

// PushResult lists inbox paths relative to the inbox.
type PushResult struct {
	Written []string  `json:"written"`
	Failed  []Failure `json:"failed"`
}

type Failure struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// ReportTrailer carries the outcome of a collect after its body.
const ReportTrailer = "Sacabox-Report"

// Report is the collect trailer: the guest tar's exit status (nil when it was killed) and how
// the stream ended: eof, deadline or cancelled.
type Report struct {
	TarStatus *int   `json:"tarStatus"`
	Ended     string `json:"ended"`
}

// ClearFile is a collected outbox file, with size and mtime from its tar header.
type ClearFile struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
}

type ClearResult struct {
	Removed []string `json:"removed"`
	Changed []string `json:"changed"`
}
