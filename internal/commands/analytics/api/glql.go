// Package api calls the GitLab Query Language (GLQL) API.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// ErrUnavailable is returned when the instance has no GLQL API.
var ErrUnavailable = errors.New("the GLQL API is not available on this GitLab instance. It needs GitLab 18.7 or later")

// ErrQueryFailed wraps the error text the GLQL API returns for a query it
// could not run.
var ErrQueryFailed = errors.New("GLQL query failed")

// Field describes one column of a result.
type Field struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	// Field is the underlying name of an aliased field, such as
	// durationQuantile for a metric with the key p50.
	Field string `json:"field"`
}

// Response is one page of results. Raw is the API's response as sent, for
// --output json.
type Response struct {
	Raw    json.RawMessage
	Count  int64
	Fields []Field
	Nodes  []map[string]any
}

type response struct {
	Data struct {
		Count int64            `json:"count"`
		Nodes []map[string]any `json:"nodes"`
	} `json:"data"`
	Fields []Field `json:"fields"`
	Error  string  `json:"error"`
}

// Run sends a GLQL block to POST /glql, which compiles and runs it on the
// server, and returns the first page of results.
func Run(ctx context.Context, client *gitlab.Client, glqlYAML string) (*Response, error) {
	// A query that times out may only time out once per 15 minutes, for
	// everyone, so no request is retried: a retry only spends that allowance.
	req, err := client.NewRequest(http.MethodPost, "glql", map[string]string{"glql_yaml": glqlYAML}, []gitlab.RequestOptionFunc{
		gitlab.WithContext(ctx),
		gitlab.WithRequestRetry(noRetry),
	})
	if err != nil {
		return nil, err
	}

	var raw json.RawMessage
	if _, err := client.Do(req, &raw); err != nil {
		return nil, apiError(err)
	}
	var resp response
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("reading the GLQL response: %w", err)
	}
	if resp.Error != "" {
		return nil, queryFailed(resp.Error)
	}
	return &Response{Raw: raw, Count: resp.Data.Count, Fields: resp.Fields, Nodes: resp.Data.Nodes}, nil
}

func noRetry(ctx context.Context, _ *http.Response, _ error) (bool, error) {
	return false, ctx.Err()
}

// apiError returns the GLQL API's own error text, which client-go would
// otherwise wrap as "{error: ...}".
func apiError(err error) error {
	if errors.Is(err, gitlab.ErrNotFound) {
		return ErrUnavailable
	}
	var errResp *gitlab.ErrorResponse
	if !errors.As(err, &errResp) {
		return fmt.Errorf("GLQL query failed: %w", err)
	}
	var body struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(errResp.Body, &body) == nil && body.Error != "" {
		return queryFailed(body.Error)
	}
	return fmt.Errorf("GLQL query failed: %w", err)
}

// queryFailed drops the message's closing period, which glab's error output adds.
func queryFailed(message string) error {
	return fmt.Errorf("%w: %s", ErrQueryFailed, strings.TrimSuffix(message, "."))
}
