package iostreams

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/itchyny/gojq"
)

// JQFilter is the value backing the --jq flag. It implements pflag.Value
// so cobra parses and validates the jq expression as part of flag handling
// (Set runs once, at parse time). IOStreams holds a pointer to one of these
// and PrintJSON delegates filtering to Apply when the filter is active.
type JQFilter struct {
	expr  string
	query *gojq.Query
}

// Set parses and stores the jq expression. It satisfies pflag.Value.
func (j *JQFilter) Set(s string) error {
	if s == "" {
		j.expr = ""
		j.query = nil
		return nil
	}
	q, err := gojq.Parse(s)
	if err != nil {
		return fmt.Errorf("invalid --jq expression: %w", err)
	}
	j.expr = s
	j.query = q
	return nil
}

// String returns the stored expression. It satisfies pflag.Value.
func (j *JQFilter) String() string { return j.expr }

// Type is the cobra-displayed value type. It satisfies pflag.Value.
func (j *JQFilter) Type() string { return "string" }

// IsActive reports whether an expression has been supplied.
func (j *JQFilter) IsActive() bool { return j.query != nil }

// Apply marshals v to JSON and filters it with FilterJSON.
func (j *JQFilter) Apply(w io.Writer, v any) error {
	data, err := json.Marshal(v) //nolint:forbidigo // internal to JQFilter; preparing input for gojq
	if err != nil {
		return err
	}
	return j.FilterJSON(w, data)
}

// FilterJSON runs the compiled jq query over a single JSON document and
// writes results to w. Strings produced by the filter are written raw
// (matching jq -r); other values are emitted as compact JSON, one result per
// line. Numbers are decoded as json.Number so integers larger than 2^53 keep
// their exact value.
func (j *JQFilter) FilterJSON(w io.Writer, data []byte) error {
	if j.query == nil {
		return errors.New("FilterJSON called on inactive JQFilter")
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var input any
	if err := dec.Decode(&input); err != nil {
		return fmt.Errorf("--jq input is not valid JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("more than one JSON value")
		}
		return fmt.Errorf("--jq input has unexpected data after the JSON value: %w", err)
	}

	enc := json.NewEncoder(w) //nolint:forbidigo // internal to JQFilter; encoding gojq results
	// Keep <, > and & as they are, like jq -c; this output is not embedded in HTML.
	enc.SetEscapeHTML(false)

	iter := j.query.Run(input)
	for {
		result, ok := iter.Next()
		if !ok {
			break
		}
		if errResult, isErr := result.(error); isErr {
			return fmt.Errorf("--jq error: %w", errResult)
		}
		// jq -r style: bare strings without surrounding quotes.
		if str, isStr := result.(string); isStr {
			if _, err := fmt.Fprintln(w, str); err != nil {
				return err
			}
			continue
		}
		if err := enc.Encode(result); err != nil {
			return err
		}
	}
	return nil
}
