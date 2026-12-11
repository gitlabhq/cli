package iostreams

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJQFilter_SetParsesValidExpression(t *testing.T) {
	j := &JQFilter{}
	require.NoError(t, j.Set(".foo"))
	assert.True(t, j.IsActive())
	assert.Equal(t, ".foo", j.String())
}

func TestJQFilter_SetRejectsInvalidExpression(t *testing.T) {
	j := &JQFilter{}
	err := j.Set(".[")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --jq expression")
	assert.False(t, j.IsActive(), "filter should not be active when Set failed")
}

func TestJQFilter_SetEmptyClearsFilter(t *testing.T) {
	j := &JQFilter{}
	require.NoError(t, j.Set(".foo"))
	require.NoError(t, j.Set(""))
	assert.False(t, j.IsActive())
	assert.Empty(t, j.String())
}

func TestJQFilter_IsActiveZeroValue(t *testing.T) {
	// A freshly constructed JQFilter (e.g. attached to a default IOStreams)
	// is inactive until Set is called.
	j := &JQFilter{}
	assert.False(t, j.IsActive())
}

func TestJQFilter_TypeAndStringSatisfyPflagValue(t *testing.T) {
	// Sanity check that the value satisfies the pflag.Value contract.
	j := &JQFilter{}
	assert.Equal(t, "string", j.Type())
	assert.Empty(t, j.String())
}

func TestJQFilter_ApplyPreservesLargeInteger(t *testing.T) {
	t.Parallel()
	j := &JQFilter{}
	require.NoError(t, j.Set("."))
	var out bytes.Buffer

	require.NoError(t, j.Apply(&out, uint64(18446744073709551615)))

	assert.Equal(t, "18446744073709551615\n", out.String())
}

func TestJQFilter_FilterJSONPreservesLargeInteger(t *testing.T) {
	t.Parallel()
	j := &JQFilter{}
	require.NoError(t, j.Set(".id"))
	var out bytes.Buffer

	require.NoError(t, j.FilterJSON(&out, []byte(`{"id":18446744073709551615}`)))

	assert.Equal(t, "18446744073709551615\n", out.String())
}

func TestJQFilter_FilterJSONKeepsNumberLiteral(t *testing.T) {
	t.Parallel()
	j := &JQFilter{}
	require.NoError(t, j.Set("."))
	var out bytes.Buffer

	require.NoError(t, j.FilterJSON(&out, []byte("1.10")))

	assert.Equal(t, "1.10\n", out.String())
}

func TestJQFilter_FilterJSONArithmeticOnLargeInteger(t *testing.T) {
	t.Parallel()
	j := &JQFilter{}
	require.NoError(t, j.Set(". + 1"))
	var out bytes.Buffer

	require.NoError(t, j.FilterJSON(&out, []byte("18446744073709551615")))

	assert.Equal(t, "18446744073709551616\n", out.String())
}

func TestJQFilter_FilterJSONKeepsHTMLCharacters(t *testing.T) {
	t.Parallel()
	j := &JQFilter{}
	require.NoError(t, j.Set("{s}"))
	var out bytes.Buffer

	require.NoError(t, j.FilterJSON(&out, []byte(`{"s":"<a&b>"}`)))

	// JSONEq treats \u003c and < as equal, so also check the raw characters.
	assert.JSONEq(t, `{"s":"<a&b>"}`, out.String())
	assert.Contains(t, out.String(), "<a&b>")
}

func TestJQFilter_ApplyKeepsHTMLCharacters(t *testing.T) {
	t.Parallel()
	j := &JQFilter{}
	require.NoError(t, j.Set("."))
	var out bytes.Buffer

	require.NoError(t, j.Apply(&out, map[string]string{"s": "<a&b>"}))

	assert.JSONEq(t, `{"s":"<a&b>"}`, out.String())
	assert.Contains(t, out.String(), "<a&b>")
}

func TestJQFilter_FilterJSONRejectsInvalidJSON(t *testing.T) {
	t.Parallel()
	j := &JQFilter{}
	require.NoError(t, j.Set("."))
	var out bytes.Buffer

	err := j.FilterJSON(&out, []byte(`{"id":`))

	require.ErrorContains(t, err, "--jq input is not valid JSON")
	assert.Empty(t, out.String())
}

func TestJQFilter_FilterJSONAcceptsTrailingWhitespace(t *testing.T) {
	t.Parallel()
	j := &JQFilter{}
	require.NoError(t, j.Set(".id"))
	var out bytes.Buffer

	require.NoError(t, j.FilterJSON(&out, []byte("{\"id\":1}\r\n \t\n")))

	assert.Equal(t, "1\n", out.String())
}

func TestJQFilter_FilterJSONRejectsSecondValue(t *testing.T) {
	t.Parallel()
	j := &JQFilter{}
	require.NoError(t, j.Set("."))
	var out bytes.Buffer

	err := j.FilterJSON(&out, []byte(`{"id":1} {"id":2}`))

	require.ErrorContains(t, err, "--jq input has unexpected data after the JSON value")
	require.ErrorContains(t, err, "more than one JSON value")
	assert.Empty(t, out.String())
}

func TestJQFilter_FilterJSONRejectsTrailingGarbage(t *testing.T) {
	t.Parallel()
	j := &JQFilter{}
	require.NoError(t, j.Set("."))
	var out bytes.Buffer

	err := j.FilterJSON(&out, []byte(`{"id":1}}`))

	require.ErrorContains(t, err, "--jq input has unexpected data after the JSON value")
	require.ErrorContains(t, err, "invalid character '}'")
	assert.Empty(t, out.String())
}

func TestJQFilter_FilterJSONRejectsInactiveFilter(t *testing.T) {
	t.Parallel()
	j := &JQFilter{}
	var out bytes.Buffer

	err := j.FilterJSON(&out, []byte("{}"))

	require.ErrorContains(t, err, "inactive JQFilter")
	assert.Empty(t, out.String())
}
