package store

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrInvalidTTL indicates a malformed, zero, or negative TTL string.
	ErrInvalidTTL = errors.New("invalid ttl")
	// ErrInvalidExpiresAt indicates a malformed expires_at timestamp.
	ErrInvalidExpiresAt = errors.New("invalid expires_at")
	// ErrTTLExpiresAtConflict indicates both ttl and expires_at were supplied.
	ErrTTLExpiresAtConflict = errors.New("ttl and expires_at cannot be specified together")
)

// ParseTTLDuration parses positive Go durations ("24h", "30m", "1h30m") and
// integer day shorthands ("1d", "7d", "30d"). Zero, negative, empty, and
// malformed values are rejected.
func ParseTTLDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("%w: must be a positive duration (e.g. \"24h\", \"7d\", \"30d\")", ErrInvalidTTL)
	}
	var d time.Duration
	if strings.HasSuffix(s, "d") || strings.HasSuffix(s, "D") {
		num := s[:len(s)-1]
		days, err := strconv.ParseInt(num, 10, 64)
		if err != nil || days <= 0 {
			return 0, fmt.Errorf("%w %q: expected positive duration (e.g. \"24h\", \"7d\", \"30d\")", ErrInvalidTTL, raw)
		}
		const maxDays = int64((1<<63 - 1) / int64(24*time.Hour))
		if days > maxDays {
			return 0, fmt.Errorf("%w %q: duration overflows", ErrInvalidTTL, raw)
		}
		d = time.Duration(days) * 24 * time.Hour
	} else {
		var err error
		d, err = time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("%w %q: %v", ErrInvalidTTL, raw, err)
		}
	}
	if d < time.Second {
		return 0, fmt.Errorf("%w %q: must be at least 1s", ErrInvalidTTL, raw)
	}
	return d, nil
}

func parseCanonicalExpiresAt(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	return "", fmt.Errorf("%w %q: must be RFC3339 timestamp", ErrInvalidExpiresAt, raw)
}

// ResolveExpiresAt validates optional ttl/expires_at inputs for creation and
// returns a canonical UTC RFC3339 pointer (or nil when neither is provided).
func ResolveExpiresAt(ttl, expiresAt string, now time.Time) (*string, error) {
	t := strings.TrimSpace(ttl)
	e := strings.TrimSpace(expiresAt)
	if t != "" && e != "" {
		return nil, ErrTTLExpiresAtConflict
	}
	if t == "" && e == "" {
		return nil, nil
	}
	if t != "" {
		d, err := ParseTTLDuration(t)
		if err != nil {
			return nil, err
		}
		val := now.UTC().Add(d).Format(time.RFC3339)
		return &val, nil
	}
	val, err := parseCanonicalExpiresAt(e)
	if err != nil {
		return nil, err
	}
	return &val, nil
}

// ResolveUpdateExpiresAt validates optional ttl/expires_at update pointers.
// Passing expires_at="" clears expiry to NULL; passing ttl requires a positive
// duration. Both pointers non-empty returns ErrTTLExpiresAtConflict.
func ResolveUpdateExpiresAt(ttl, expiresAt *string, now time.Time) (set bool, value *string, err error) {
	if ttl == nil && expiresAt == nil {
		return false, nil, nil
	}
	ttlTrim := ""
	if ttl != nil {
		ttlTrim = strings.TrimSpace(*ttl)
	}
	expTrim := ""
	if expiresAt != nil {
		expTrim = strings.TrimSpace(*expiresAt)
	}
	if ttlTrim != "" && expTrim != "" {
		return false, nil, ErrTTLExpiresAtConflict
	}
	if ttl != nil && (ttlTrim != "" || expiresAt == nil) {
		d, err := ParseTTLDuration(ttlTrim)
		if err != nil {
			return false, nil, err
		}
		val := now.UTC().Add(d).Format(time.RFC3339)
		return true, &val, nil
	}
	if expiresAt != nil {
		if expTrim == "" {
			return true, nil, nil
		}
		val, err := parseCanonicalExpiresAt(expTrim)
		if err != nil {
			return false, nil, err
		}
		return true, &val, nil
	}
	return false, nil, nil
}
