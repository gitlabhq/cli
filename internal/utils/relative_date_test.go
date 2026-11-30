//go:build !integration

package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRelativeDate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    RelativeDate
		wantOk  bool
		wantErr string
	}{
		{name: "days in the past", input: "-7d", want: RelativeDate{Amount: -7, Unit: "d"}, wantOk: true},
		{name: "weeks in the future", input: "2w", want: RelativeDate{Amount: 2, Unit: "w"}, wantOk: true},
		{name: "explicit plus sign", input: "+3m", want: RelativeDate{Amount: 3, Unit: "m"}, wantOk: true},
		{name: "years", input: "-1y", want: RelativeDate{Amount: -1, Unit: "y"}, wantOk: true},
		{name: "today", input: "0d", want: RelativeDate{Amount: 0, Unit: "d"}, wantOk: true},
		{name: "lowest amount", input: "-9999d", want: RelativeDate{Amount: -9999, Unit: "d"}, wantOk: true},
		{name: "highest amount", input: "9999d", want: RelativeDate{Amount: 9999, Unit: "d"}, wantOk: true},
		{name: "amount below the range", input: "-10000d", wantOk: true, wantErr: "between -9999 and 9999"},
		{name: "amount above the range", input: "10000d", wantOk: true, wantErr: "between -9999 and 9999"},
		{name: "amount too big to parse", input: "99999999999999999999d", wantOk: true, wantErr: "between -9999 and 9999"},
		{name: "unknown unit", input: "-7h"},
		{name: "missing unit", input: "-7"},
		{name: "uppercase unit", input: "7D"},
		{name: "date", input: "2026-10-01"},
		{name: "empty", input: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, ok, err := ParseRelativeDate(tt.input)

			assert.Equal(t, tt.wantOk, ok)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
