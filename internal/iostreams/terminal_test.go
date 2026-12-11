//go:build !integration

package iostreams

import (
	"bytes"
	"log"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTerminalWidth(t *testing.T) {
	tests := []struct {
		name    string
		columns string
		want    int
	}{
		{
			name:    "valid COLUMNS overrides fallback",
			columns: "200",
			want:    200,
		},
		{
			name:    "valid COLUMNS with surrounding whitespace",
			columns: " 150 ",
			want:    150,
		},
		{
			name:    "zero COLUMNS is ignored",
			columns: "0",
			want:    80,
		},
		{
			name:    "negative COLUMNS is ignored",
			columns: "-10",
			want:    80,
		},
		{
			name:    "non-numeric COLUMNS is ignored",
			columns: "abc",
			want:    80,
		},
		{
			name:    "overflow COLUMNS is ignored",
			columns: "99999999999999999999",
			want:    80,
		},
		{
			name:    "empty COLUMNS uses fallback",
			columns: "",
			want:    80,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("COLUMNS", tt.columns)

			var buf bytes.Buffer
			assert.Equal(t, tt.want, TerminalWidth(&buf))
		})
	}
}

func TestTerminalWidth_ColumnsOverridesDetectedTerminalSize(t *testing.T) {
	origTerminalSize := TerminalSize
	t.Cleanup(func() {
		TerminalSize = origTerminalSize
	})
	TerminalSize = func(any) (int, int, error) {
		return 120, 40, nil
	}

	t.Run("COLUMNS takes precedence over TerminalSize", func(t *testing.T) {
		t.Setenv("COLUMNS", "200")
		var buf bytes.Buffer
		assert.Equal(t, 200, TerminalWidth(&buf))
	})

	t.Run("invalid COLUMNS falls back to TerminalSize", func(t *testing.T) {
		t.Setenv("COLUMNS", "invalid")
		var buf bytes.Buffer
		assert.Equal(t, 120, TerminalWidth(&buf))
	})

	t.Run("unset COLUMNS uses TerminalSize", func(t *testing.T) {
		t.Setenv("COLUMNS", "")
		var buf bytes.Buffer
		assert.Equal(t, 120, TerminalWidth(&buf))
	})
}

func TestTerminalWidth_LogsInvalidColumnsWhenDebugEnabled(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() {
		log.SetOutput(origOut)
	})

	t.Setenv("GLAB_DEBUG", "1")
	t.Setenv("COLUMNS", "200x")

	var buf bytes.Buffer
	assert.Equal(t, 80, TerminalWidth(&buf))
	assert.Contains(t, logBuf.String(), `ignoring invalid COLUMNS value "200x"`)
}
