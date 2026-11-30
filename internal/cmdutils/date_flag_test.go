//go:build !integration

package cmdutils

import (
	"testing"
	"time"
	_ "time/tzdata" // America/Havana and Africa/Cairo must load on a system without tzdata.

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseDate(t *testing.T) {
	t.Parallel()

	zone := time.FixedZone("test", 2*60*60)
	now := time.Date(2026, 3, 31, 15, 30, 0, 0, zone)

	tests := []struct {
		name  string
		input string
		want  time.Time
	}{
		{name: "date without a time", input: "2026-10-01", want: time.Date(2026, 10, 1, 0, 0, 0, 0, zone)},
		{name: "RFC 3339 in UTC", input: "2026-10-01T08:00:00Z", want: time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)},
		{name: "RFC 3339 with an offset", input: "2026-10-01T08:00:00+05:00", want: time.Date(2026, 10, 1, 3, 0, 0, 0, time.UTC)},
		{name: "days in the past", input: "-7d", want: time.Date(2026, 3, 24, 0, 0, 0, 0, zone)},
		{name: "days in the future without a sign", input: "7d", want: time.Date(2026, 4, 7, 0, 0, 0, 0, zone)},
		{name: "explicit plus sign", input: "+7d", want: time.Date(2026, 4, 7, 0, 0, 0, 0, zone)},
		{name: "today", input: "0d", want: time.Date(2026, 3, 31, 0, 0, 0, 0, zone)},
		{name: "weeks in the future", input: "2w", want: time.Date(2026, 4, 14, 0, 0, 0, 0, zone)},
		{name: "month end stays in the target month", input: "-1m", want: time.Date(2026, 2, 28, 0, 0, 0, 0, zone)},
		{name: "months across a year", input: "-4m", want: time.Date(2025, 11, 30, 0, 0, 0, 0, zone)},
		{name: "years", input: "1y", want: time.Date(2027, 3, 31, 0, 0, 0, 0, zone)},
		{name: "far year inside the range", input: "7000y", want: time.Date(9026, 3, 31, 0, 0, 0, 0, zone)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseDate(tt.input, now)

			require.NoError(t, err)
			assert.True(t, tt.want.Equal(got), "want %s, got %s", tt.want, got)
		})
	}
}

func TestParseDate_leapDayMinusOneYear(t *testing.T) {
	t.Parallel()

	zone := time.FixedZone("test", 0)
	now := time.Date(2028, 2, 29, 12, 0, 0, 0, zone)

	got, err := parseDate("-1y", now)

	require.NoError(t, err)
	assert.True(t, time.Date(2027, 2, 28, 0, 0, 0, 0, zone).Equal(got), "got %s", got)
}

func TestParseDate_clockChangeAtMidnight(t *testing.T) {
	t.Parallel()

	havana, err := time.LoadLocation("America/Havana")
	require.NoError(t, err)
	cairo, err := time.LoadLocation("Africa/Cairo")
	require.NoError(t, err)

	tests := []struct {
		name  string
		now   time.Time
		input string
		want  time.Time
	}{
		{name: "Havana days", now: time.Date(2026, 3, 8, 12, 0, 0, 0, havana), input: "-7d", want: time.Date(2026, 3, 1, 0, 0, 0, 0, havana)},
		{name: "Havana weeks", now: time.Date(2026, 3, 8, 12, 0, 0, 0, havana), input: "1w", want: time.Date(2026, 3, 15, 0, 0, 0, 0, havana)},
		{name: "Havana months", now: time.Date(2026, 3, 8, 12, 0, 0, 0, havana), input: "-1m", want: time.Date(2026, 2, 8, 0, 0, 0, 0, havana)},
		{name: "Havana years", now: time.Date(2026, 3, 8, 12, 0, 0, 0, havana), input: "1y", want: time.Date(2027, 3, 8, 0, 0, 0, 0, havana)},
		{name: "Cairo days", now: time.Date(2026, 4, 24, 12, 0, 0, 0, cairo), input: "-7d", want: time.Date(2026, 4, 17, 0, 0, 0, 0, cairo)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseDate(tt.input, tt.now)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, 0, got.Hour())
		})
	}
}

func TestParseDate_invalid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		wantErr string
	}{
		{name: "empty", input: "", wantErr: "must be a date (YYYY-MM-DD)"},
		{name: "word", input: "yesterday", wantErr: "must be a date (YYYY-MM-DD)"},
		{name: "unknown unit", input: "-7h", wantErr: "must be a date (YYYY-MM-DD)"},
		{name: "missing unit", input: "-7", wantErr: "must be a date (YYYY-MM-DD)"},
		{name: "uppercase unit", input: "7D", wantErr: "must be a date (YYYY-MM-DD)"},
		{name: "invalid month", input: "2026-13-01", wantErr: "must be a date (YYYY-MM-DD)"},
		{name: "amount above the range", input: "10000d", wantErr: "between -9999 and 9999"},
		{name: "amount below the range", input: "-10000d", wantErr: "between -9999 and 9999"},
		{name: "year after 9999", input: "9999y", wantErr: "relative date must resolve to a year between 0000 and 9999"},
		{name: "year before 0", input: "-9999y", wantErr: "relative date must resolve to a year between 0000 and 9999"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := parseDate(tt.input, time.Now())

			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestDateValue_parsesBothFlagForms(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
	}{
		{name: "with an equals sign", args: []string{"--since=2026-10-01T08:00:00Z"}},
		{name: "with a space", args: []string{"--since", "2026-10-01T08:00:00Z"}},
		{name: "with surrounding spaces", args: []string{"--since", " 2026-10-01T08:00:00Z "}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got time.Time
			fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
			fs.Var(NewDateValue(&got), "since", "")

			require.NoError(t, fs.Parse(tt.args))

			assert.Equal(t, time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC), got)
			assert.Equal(t, "2026-10-01T08:00:00Z", fs.Lookup("since").Value.String())
		})
	}
}

func TestDateValue_leadingMinusIsAValueInBothFlagForms(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
	}{
		{name: "with an equals sign", args: []string{"--since=-7d"}},
		{name: "with a space", args: []string{"--since", "-7d"}},
		{name: "shorthand with a space", args: []string{"-s", "-7d"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got time.Time
			fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
			fs.VarP(NewDateValue(&got), "since", "s", "")

			require.NoError(t, fs.Parse(tt.args))

			assert.False(t, got.IsZero())
			assert.Empty(t, fs.Args())
		})
	}
}

func TestDateValue_emptyIsAnError(t *testing.T) {
	t.Parallel()

	want := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	got := want

	require.ErrorContains(t, NewDateValue(&got).Set(""), "must be a date (YYYY-MM-DD)")

	assert.Equal(t, want, got)
}

func TestDateValue_type(t *testing.T) {
	t.Parallel()

	var got time.Time

	assert.Equal(t, "date", NewDateValue(&got).Type())
}

func TestDateValue_allowEmpty(t *testing.T) {
	t.Parallel()

	got := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	value := NewDateValue(&got).AllowEmpty()

	require.NoError(t, value.Set(""))

	assert.True(t, got.IsZero())
	assert.Empty(t, value.String())
}

func TestDateValue_allowEmptyStillRejectsWhitespace(t *testing.T) {
	t.Parallel()

	var got time.Time

	require.ErrorContains(t, NewDateValue(&got).AllowEmpty().Set("  "), "must be a date (YYYY-MM-DD)")
}

func TestDateValue_invalidValueKeepsTheOldValue(t *testing.T) {
	t.Parallel()

	want := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	got := want

	require.Error(t, NewDateValue(&got).Set("yesterday"))

	assert.Equal(t, want, got)
}
