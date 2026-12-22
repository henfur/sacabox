package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"sacabox/internal/files/garage"
	"sacabox/internal/files/keys"
)

// Error is an API error: a stable code plus a short message for the user.
type Error struct {
	Code string `json:"error"`
	Msg  string `json:"message"`
}

func (e *Error) Error() string { return e.Msg }

func errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// Status maps an error code to its HTTP status (architecture section 4.2).
func Status(code string) int {
	switch code {
	case "invalid_key", "invalid_name":
		return http.StatusBadRequest
	case "forbidden", "readonly":
		return http.StatusForbidden
	case "not_found", "not_enabled":
		return http.StatusNotFound
	case "guest_error":
		return http.StatusBadGateway
	case "exists", "conflict", "orphaned", "busy", "not_running", "not_prepared":
		return http.StatusConflict
	case "quota_exceeded", "too_many_entries", "too_large":
		return http.StatusRequestEntityTooLarge
	case "unavailable":
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

var errUnavailable = &Error{Code: "unavailable", Msg: "file store unavailable (systemctl status sacabox-garage)"}

// storeErr turns a Garage error into an API error; the full error goes to the journal only.
func (s *Service) storeErr(name string, err error) *Error {
	var e *Error
	var u *garage.Unavailable
	var s3e *garage.S3Error
	switch {
	case errors.As(err, &e):
		return e
	case errors.Is(err, garage.ErrNotFound):
		return errorf("not_found", "not found")
	case errors.Is(err, garage.ErrKeyTooLong):
		s.log.Error("garage refused a key as too long", "machine", name, "err", err)
		return errorf("invalid_key", "key too long for the file store (at most %d bytes)", keys.MaxKeyBytes)
	case errors.Is(err, garage.ErrTooLarge):
		return errorf("too_large", "object larger than the maximum of %s", Human(garage.MaxObjectSize))
	case garage.IsQuota(err):
		s.log.Warn("garage backstop quota refused a write", "machine", name, "err", err)
		return errorf("quota_exceeded", "quota exceeded for %s (store limit)", name)
	case errors.As(err, &u):
		s.log.Warn("garage unavailable", "machine", name, "err", err)
		return errUnavailable
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return errorf("internal", "operation cancelled")
	case errors.As(err, &s3e):
		s.log.Error("garage error", "machine", name, "err", err)
		return errorf("internal", "file store error: %s", s3e.Code)
	}
	s.log.Error("internal error", "machine", name, "err", err)
	return errorf("internal", "internal error")
}

// Human formats a byte count as "10.0 GiB".
func Human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 3; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}
