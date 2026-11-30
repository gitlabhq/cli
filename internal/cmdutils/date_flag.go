package cmdutils

import (
	"errors"
	"strings"
	"time"

	"gitlab.com/gitlab-org/cli/internal/utils"
)

const (
	// DateFlagUsage is the help sentence for a flag bound with NewDateValue.
	DateFlagUsage = "Use YYYY-MM-DD, an RFC 3339 timestamp (2026-10-01T08:00:00Z), or a relative date such as -7d, 2w, -1m, or 1y."
	// DateFlagHelp is the Long section for a command with flags bound with NewDateValue.
	DateFlagHelp = `Date filters accept:

- An absolute date (YYYY-MM-DD). It means the start of that day in the local time zone, so a before filter does not include that day.
- An RFC 3339 timestamp, such as 2026-10-01T08:00:00Z.
- A relative date: a number followed by d (days), w (weeks), m (months), or y (years). Negative numbers are in the past, positive numbers are in the future, and 0d is today. It means the start of that day in the local time zone.

For the same result on every machine, such as in scripts and CI, use an RFC 3339 timestamp. On Linux and macOS, you can also set TZ=UTC.`
)

var errInvalidDate = errors.New("must be a date (YYYY-MM-DD), an RFC 3339 timestamp, or a relative date such as -7d, 2w, -1m, or 1y")

type dateValue struct {
	valueRef   *time.Time
	allowEmpty bool
}

// NewDateValue returns a flag value that accepts what DateFlagUsage describes
// and stores the absolute time it resolves to in v.
func NewDateValue(v *time.Time) *dateValue {
	return &dateValue{valueRef: v}
}

// AllowEmpty makes an empty value mean no filter, instead of an error.
func (d *dateValue) AllowEmpty() *dateValue {
	d.allowEmpty = true
	return d
}

func (d *dateValue) Type() string {
	return "date"
}

func (d *dateValue) String() string {
	if d.valueRef.IsZero() {
		return ""
	}
	return d.valueRef.Format(time.RFC3339Nano)
}

func (d *dateValue) Set(v string) error {
	if v == "" && d.allowEmpty {
		*d.valueRef = time.Time{}
		return nil
	}

	t, err := parseDate(strings.TrimSpace(v), time.Now())
	if err != nil {
		return err
	}
	*d.valueRef = t
	return nil
}

func parseDate(s string, now time.Time) (time.Time, error) {
	relative, ok, err := utils.ParseRelativeDate(s)
	if err != nil {
		return time.Time{}, err
	}
	if ok {
		t := resolveRelativeDate(now, relative)
		// An RFC 3339 timestamp only has room for the years 0000 to 9999.
		if t.Year() < 0 || t.Year() > 9999 {
			return time.Time{}, errors.New("relative date must resolve to a year between 0000 and 9999")
		}
		return t, nil
	}

	if t, err := time.ParseInLocation(time.DateOnly, s, now.Location()); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}

	return time.Time{}, errInvalidDate
}

// resolveRelativeDate works on the calendar date. Starting from midnight today
// would shift the result by an hour or a day in a zone where the clock changes
// at midnight, because that midnight does not exist on the day of the change.
func resolveRelativeDate(now time.Time, relative utils.RelativeDate) time.Time {
	year, month, day := now.Date()
	switch relative.Unit {
	case "w":
		day += 7 * relative.Amount
	case "m":
		year, month, day = addMonths(year, month, day, relative.Amount)
	case "y":
		year, month, day = addMonths(year, month, day, 12*relative.Amount)
	default:
		day += relative.Amount
	}
	return time.Date(year, month, day, 0, 0, 0, 0, now.Location())
}

// addMonths stays in the target month: one month before March 31 is
// February 28, where time.AddDate would roll over to March 3.
func addMonths(year int, month time.Month, day, months int) (int, time.Month, int) {
	target := time.Date(year, month+time.Month(months), 1, 0, 0, 0, 0, time.UTC)
	lastDay := target.AddDate(0, 1, -1).Day()
	return target.Year(), target.Month(), min(day, lastDay)
}
