//go:build !integration

package text

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestShellQuote(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"production", "production"},
		{"gitlab.example.com", "gitlab.example.com"},
		{"gitlab.example.com/prefix", "gitlab.example.com/prefix"},
		{"my state", "'my state'"},
		{"a;rm -rf ~", `'a;rm -rf ~'`},
		{"a$b;c", `'a$b;c'`},
		{"it's", `'it'\''s'`},
		{"", "''"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, ShellQuote(tt.in), tt.in)
	}
}
