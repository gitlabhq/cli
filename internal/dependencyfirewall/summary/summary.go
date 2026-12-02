package summary

import (
	"strings"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/verdict"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/text"
)

const title = "GitLab Dependency Firewall"

// CI can't know the viewer's width, so each reason goes on its own line for the
// job log to wrap. Rules stop at maxRuleWidth, which keeps them on one line in a
// job log viewed at 1920px (about 150 columns) with room to spare.
const (
	maxRuleWidth = 111
	reasonIndent = "     "
)

// Status icons. Kept as constants so the rendered glyphs and the test
// assertions reference the same source.
const (
	blockedIcon = "✖"
	warningIcon = "▲"
	allowedIcon = "✔"
	emptyReason = "—"
)

// Render writes a summary of Dependency Firewall verdicts, tinted by the worst
// verdict in the run. Blocked runs go to stderr, warning/allow-only runs go to
// stdout. A blank line is emitted both before and after the summary so it
// stands apart from surrounding wrapper or CI output.
func Render(io *iostreams.IOStreams, entries []verdict.Entry) {
	if len(entries) == 0 {
		io.LogInfo("no Dependency Firewall activity recorded")
		return
	}

	var blocked, warned int
	for _, e := range entries {
		switch e.Verdict {
		case verdict.Blocked:
			blocked++
		case verdict.Warning:
			warned++
		}
	}

	body := renderBody(newPalette(io), entries, blocked, warned)
	if blocked > 0 {
		io.LogError(body)
	} else {
		io.LogInfo(body)
	}
}

// renderBody builds the summary. The palette is injected so tests can
// exercise the colored and plain layouts deterministically, without depending
// on ambient color/TTY/CI environment.
func renderBody(p palette, entries []verdict.Entry, blocked, warned int) string {
	worst := worstVerdict(blocked, warned)
	accent := p.accent(worst)

	// Sanitize every cell before it touches the layout or the terminal.
	// Package and version are derived from network/PURL input and the reason
	// is a server response, so all three are untrusted: stripping escapes and
	// collapsing whitespace stops a crafted value from breaking the layout or
	// emitting control characters.
	type cells struct {
		verdict       verdict.Verdict
		pkg, ver, rsn string
	}
	rows := make([]cells, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, cells{
			verdict: e.Verdict,
			pkg:     sanitizeCell(e.Package),
			ver:     sanitizeCell(e.Version),
			rsn:     reasonOrDash(e.Reason),
		})
	}

	var bodyLines []string
	for _, r := range rows {
		bodyLines = append(bodyLines,
			strings.TrimRight("• "+p.icon(r.verdict)+"  "+r.pkg+" "+r.ver, " "),
			reasonIndent+p.c.Gray(r.rsn))
	}

	edge := accent("│") + " "
	titleLine := edge + accent(iconFor(worst)) + "  " + p.c.Bold(title)
	summaryLine := edge + p.summary(len(entries), blocked, warned)

	ruleWidth := max(text.StringWidth(titleLine), text.StringWidth(summaryLine))
	for _, l := range bodyLines {
		ruleWidth = max(ruleWidth, text.StringWidth(l))
	}
	ruleWidth = min(ruleWidth, maxRuleWidth)

	var b strings.Builder
	rule := func(ch string) {
		b.WriteString(accent(strings.Repeat(ch, ruleWidth)) + "\n")
	}
	b.WriteByte('\n')
	rule("━")
	b.WriteString(titleLine + "\n")
	b.WriteString(summaryLine + "\n")
	rule("─")
	for _, l := range bodyLines {
		b.WriteString(l + "\n")
	}
	rule("─")
	return b.String()
}

// iconFor returns the plain status glyph for a verdict. It is the single source
// of the verdict→glyph mapping; palette.icon colors this result.
func iconFor(v verdict.Verdict) string {
	switch v {
	case verdict.Blocked:
		return blockedIcon
	case verdict.Warning:
		return warningIcon
	default:
		return allowedIcon
	}
}

// worstVerdict returns the most severe verdict present, so the title icon and
// the edge accent both key off the same severity.
func worstVerdict(blocked, warned int) verdict.Verdict {
	switch {
	case blocked > 0:
		return verdict.Blocked
	case warned > 0:
		return verdict.Warning
	default:
		return verdict.Allowed
	}
}

// sanitizeCell makes an untrusted cell value safe to render in the summary so a
// crafted value can't break the layout or write control characters to the terminal.
func sanitizeCell(s string) string {
	return text.SanitizeInline(s)
}

// reasonOrDash sanitizes a reason and falls back to a dash when it is empty.
// Blocked and warned entries always carry a reason from the policy response,
// so the dash is only ever seen for allowed/no-violation entries.
func reasonOrDash(reason string) string {
	if cleaned := sanitizeCell(reason); cleaned != "" {
		return cleaned
	}
	return emptyReason
}
