package utils

import (
	"fmt"
	"regexp"
	"strconv"
)

const maxRelativeDateAmount = 9999

var relativeDateRe = regexp.MustCompile(`^([+-]?\d+)([dwmy])$`)

// RelativeDate is an offset from today. Negative amounts are in the past, and
// the unit is d, w, m, or y.
type RelativeDate struct {
	Amount int
	Unit   string
}

// ParseRelativeDate parses a relative date such as -7d, 2w, -1m, or 1y.
// The returned bool is false if s is not in that form.
func ParseRelativeDate(s string) (RelativeDate, bool, error) {
	m := relativeDateRe.FindStringSubmatch(s)
	if m == nil {
		return RelativeDate{}, false, nil
	}
	amount, err := strconv.Atoi(m[1])
	if err != nil || amount < -maxRelativeDateAmount || amount > maxRelativeDateAmount {
		return RelativeDate{}, true, fmt.Errorf("relative date amount must be between -%[1]d and %[1]d", maxRelativeDateAmount)
	}
	return RelativeDate{Amount: amount, Unit: m[2]}, true, nil
}
