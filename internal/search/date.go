// Package search implements combined FTS5 full-text and SQL-filter queries,
// snippet generation, workspace aggregation, and insights analytics over the
// sessiondex SQLite index.
package search

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	relDateRe  = regexp.MustCompile(`^-(\d+)([mhdw])$`)
	ymdDateRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	isoFormats = []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999-07:00",
		"2006-01-02T15:04:05-07:00",
		"2006-01-02T15:04:05.999999999-0700",
		"2006-01-02T15:04:05-0700",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05.999999999-0700",
		"2006-01-02 15:04:05-0700",
		"2006-01-02T15:04-07:00",
		"2006-01-02T15:04-0700",
		"2006-01-02 15:04-07:00",
		"2006-01-02 15:04-0700",
	}
	naiveISOFormats = []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04",
		"2006-01-02 15:04",
	}
)

// ParseDate resolves a date filter expression to UTC epoch milliseconds.
// Supported forms: "today", "yesterday", "-Nm", "-Nh", "-Nd", "-Nw",
// "YYYY-MM-DD", and ISO-8601 datetimes. Naive dates/datetimes are interpreted
// in the local timezone. When end is true, day-granular inputs ("today",
// "yesterday", "YYYY-MM-DD") resolve to 23:59:59.999 of that local day.
func ParseDate(value string, end bool) (*int64, error) {
	return parseDateAt(value, end, time.Now().In(time.Local))
}

// ParseDateBound is an alias for ParseDate.
func ParseDateBound(value string, end bool) (*int64, error) {
	return ParseDate(value, end)
}

// ParseSinceUntil parses optional lower (since, end=false) and upper (until, end=true)
// date bounds into epoch millisecond pointers.
func ParseSinceUntil(since, until string) (tsFrom, tsTo *int64, err error) {
	tsFrom, err = ParseDate(since, false)
	if err != nil {
		return nil, nil, err
	}
	tsTo, err = ParseDate(until, true)
	if err != nil {
		return nil, nil, err
	}
	return tsFrom, tsTo, nil
}

func parseDateAt(value string, end bool, now time.Time) (*int64, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil, nil
	}
	low := strings.ToLower(trimmed)
	loc := now.Location()
	var day time.Time
	hasDay := false

	switch {
	case low == "today":
		day = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
		hasDay = true
	case low == "yesterday":
		y := now.AddDate(0, 0, -1)
		day = time.Date(y.Year(), y.Month(), y.Day(), 0, 0, 0, 0, loc)
		hasDay = true
	case relDateRe.MatchString(low):
		m := relDateRe.FindStringSubmatch(low)
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return nil, fmt.Errorf("invalid date filter: %q", value)
		}
		var delta time.Duration
		switch m[2] {
		case "m":
			delta = time.Duration(n) * time.Minute
		case "h":
			delta = time.Duration(n) * time.Hour
		case "d":
			delta = time.Duration(n) * 24 * time.Hour
		case "w":
			delta = time.Duration(n) * 7 * 24 * time.Hour
		}
		ms := now.Add(-delta).UnixMilli()
		return &ms, nil
	case ymdDateRe.MatchString(low):
		parsed, err := time.ParseInLocation("2006-01-02", low, loc)
		if err != nil {
			return nil, fmt.Errorf("invalid date filter: %q", value)
		}
		day = parsed
		hasDay = true
	default:
		s := trimmed
		if len(s) > 10 && s[10] == 't' {
			s = s[:10] + "T" + s[11:]
		}
		if strings.HasSuffix(s, "Z") || strings.HasSuffix(s, "z") {
			s = s[:len(s)-1] + "+00:00"
		}
		for _, layout := range isoFormats {
			if dt, err := time.Parse(layout, s); err == nil {
				ms := dt.UnixMilli()
				return &ms, nil
			}
		}
		for _, layout := range naiveISOFormats {
			if dt, err := time.ParseInLocation(layout, s, loc); err == nil {
				ms := dt.UnixMilli()
				return &ms, nil
			}
		}
		return nil, fmt.Errorf("invalid date filter: %q", value)
	}

	if hasDay && end {
		day = day.Add(24*time.Hour - time.Millisecond)
	}
	ms := day.UnixMilli()
	return &ms, nil
}

// FormatISO formats an epoch millisecond timestamp as local RFC3339 (second
// precision), returning nil when ms <= 0.
func FormatISO(ms int64) *string {
	if ms <= 0 {
		return nil
	}
	s := time.UnixMilli(ms).In(time.Local).Format(time.RFC3339)
	return &s
}
