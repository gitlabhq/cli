//go:build !integration

package ciutils

import (
	"testing"

	"github.com/stretchr/testify/assert"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

func TestIsBlockingManualJob(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		job  *gitlab.Job
		want bool
	}{
		{"manual, allow_failure false", &gitlab.Job{Status: "manual", AllowFailure: false}, true},
		{"manual, allow_failure true", &gitlab.Job{Status: "manual", AllowFailure: true}, false},
		{"success, allow_failure false", &gitlab.Job{Status: "success", AllowFailure: false}, false},
		{"failed, allow_failure false", &gitlab.Job{Status: "failed", AllowFailure: false}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, IsBlockingManualJob(tt.job))
		})
	}
}
