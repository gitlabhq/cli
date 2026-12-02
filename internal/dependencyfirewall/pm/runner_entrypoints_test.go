//go:build !integration

package pm

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRunnerEntrypointsKeepTheirToolsName(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		manager      PackageManager
		name, binary string
	}{
		{Npx(), "npm", "npx"},
		{Pnpx(), "pnpm", "pnpx"},
		{Yarnpkg(), "yarn", "yarnpkg"},
		{Uvx(), "uv", "uvx"},
	} {
		assert.Equal(t, tt.name, tt.manager.Name(), tt.binary)
		assert.Equal(t, tt.binary, tt.manager.Binary())
	}
}

func TestNpxReadsNpmsConfigFiles(t *testing.T) {
	t.Parallel()
	runConfigCases(t, Npx(), []configCase{{
		name:   "the user .npmrc sets https-proxy",
		files:  map[string]string{"home/.npmrc": "https-proxy=http://user:1\n"},
		want:   upstreamProxy{Source: "$ROOT/home/.npmrc (https-proxy)", URL: "http://user:1"},
		wantOK: true,
	}})
}
