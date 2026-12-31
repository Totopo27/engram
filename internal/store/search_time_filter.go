package store

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrInvalidTimeRange reports a malformed or inverted since/until search bound.
var ErrInvalidTimeRange = errors.New("invalid time range")

type searchTimeBounds struct {
	hasSince       bool
	since          time.Time
	hasUntil       bool
	until          time.Time
	untilExclusive bool
}

func parseSearchBound(name, raw string) (parsed time.Time, ok, dateOnly bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false, false, nil
	}
	if t, parseErr := time.Parse("2006-01-02", trimmed); parseErr == nil {
		return t.UTC(), true, true, nil
	}
	for _, layout := range []string{time.RFC3339, time.RFC3339Nano, "2006-01-02 15:04:05"} {
		if t, parseErr := time.Parse(layout, trimmed); parseErr == nil {
			return t.UTC(), true, false, nil
		}
	}
	return time.Time{}, false, false, fmt.Errorf("%w: invalid %s timestamp %q: expected ISO 8601 (YYYY-MM-DD or RFC3339)", ErrInvalidTimeRange, name, raw)
}

func parseSearchTimeBounds(sinceRaw, untilRaw string) (searchTimeBounds, error) {
	var b searchTimeBounds
	var err error
	if b.since, b.hasSince, _, err = parseSearchBound("since", sinceRaw); err != nil {
		return searchTimeBounds{}, err
	}
	var untilDateOnly bool
	if b.until, b.hasUntil, untilDateOnly, err = parseSearchBound("until", untilRaw); err != nil {
		return searchTimeBounds{}, err
	}
	if b.hasUntil && untilDateOnly {
		b.until = b.until.AddDate(0, 0, 1)
		b.untilExclusive = true
	}
	if b.hasSince && b.hasUntil {
		if (b.untilExclusive && !b.since.Before(b.until)) || (!b.untilExclusive && b.since.After(b.until)) {
			return searchTimeBounds{}, fmt.Errorf("%w: since must not be after until", ErrInvalidTimeRange)
		}
	}
	return b, nil
}

func appendSearchTimeFilterSQL(sqlQ string, args []any, col string, bounds searchTimeBounds) (string, []any) {
	if bounds.hasSince {
		sqlQ += " AND julianday(" + col + ") >= julianday(?)"
		args = append(args, bounds.since.UTC().Format(time.RFC3339Nano))
	}
	if bounds.hasUntil {
		op := "<="
		if bounds.untilExclusive {
			op = "<"
		}
		sqlQ += " AND julianday(" + col + ") " + op + " julianday(?)"
		args = append(args, bounds.until.UTC().Format(time.RFC3339Nano))
	}
	return sqlQ, args
}
