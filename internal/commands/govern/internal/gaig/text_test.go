//go:build !integration

package gaig

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestJoinAnd(t *testing.T) {
	t.Parallel()
	tests := []struct {
		items []string
		want  string
	}{
		{items: nil, want: ""},
		{items: []string{"Claude Code"}, want: "Claude Code"},
		{items: []string{"Claude Code", "Codex"}, want: "Claude Code and Codex"},
		{items: []string{"Claude Code", "Codex", "Cursor"}, want: "Claude Code, Codex, and Cursor"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, JoinAnd(tt.items))
		})
	}
}
