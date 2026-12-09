package cmdutils

import (
	"context"
	"fmt"
	"io"
	"strings"

	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
)

// NoteBodyFromStdinOrEditor reads a note body from standard input when it is
// not a terminal, and from the configured editor otherwise. Input read from
// standard input is trimmed of surrounding whitespace.
//
// title and help are the heading and help line of the editor prompt. A
// non-empty initial opens the external editor directly with that text.
func NoteBodyFromStdinOrEditor(ctx context.Context, ios *iostreams.IOStreams, cfg func() config.Config, title, help, initial string) (string, error) {
	if !ios.IsInTTY {
		data, err := io.ReadAll(ios.In)
		if err != nil {
			return "", fmt.Errorf("failed to read from stdin: %w", err)
		}
		return strings.TrimSpace(string(data)), nil
	}

	editor, err := GetEditor(cfg)
	if err != nil {
		return "", err
	}

	var body string
	if initial != "" {
		// The huh text field replaces tabs and carriage returns in a prefilled body.
		err = ios.DirectEditor(ctx, &body, initial, editor)
	} else {
		err = ios.Editor(ctx, &body, title, help, "", editor)
	}
	if err != nil {
		return "", err
	}
	return body, nil
}
