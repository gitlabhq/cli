package query

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	analyticsapi "gitlab.com/gitlab-org/cli/internal/commands/analytics/api"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/git"
	"gitlab.com/gitlab-org/cli/internal/glrepo"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/tableprinter"
	"gitlab.com/gitlab-org/cli/internal/text"
	"gitlab.com/gitlab-org/cli/internal/utils"
)

type options struct {
	io           *iostreams.IOStreams
	baseRepo     func() (glrepo.Interface, error)
	gitlabClient func() (*gitlab.Client, error)

	outputFormat string
	mode         string
	fields       string
	dimensions   string
	metrics      string
	sort         string
	limit        int

	glqlYAML string
	unscoped bool
	// blockScoped is set when the block names its own project or group, which
	// --repo and --group don't override.
	blockScoped bool
}

func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		io:           f.IO(),
		baseRepo:     f.BaseRepo,
		gitlabClient: f.GitLabClient,
	}

	cmd := &cobra.Command{
		Use:   "query <glql | -> [flags]",
		Short: "Run a GLQL query and print the results. (EXPERIMENTAL)",
		Long: heredoc.Docf(`
			Runs a GitLab Query Language (GLQL) query, which GitLab compiles and runs on the server. Requires GitLab 18.7 or later, and GitLab 19.1 or later for analytics mode.

			Pass the query as the argument, or %[1]s-%[1]s to read it from standard input. The query can be:

			- A bare query, such as %[1]stype = Issue AND state = opened%[1]s.
			- A GLQL block in YAML, with a %[1]squery%[1]s key and options such as %[1]sfields%[1]s, %[1]slimit%[1]s, %[1]smode%[1]s, %[1]sdimensions%[1]s and %[1]smetrics%[1]s.
			- A GLQL block with its options in %[1]s---%[1]s front matter above the query, as in GitLab Markdown.

			The flags %[1]s--mode%[1]s, %[1]s--fields%[1]s, %[1]s--dimensions%[1]s, %[1]s--metrics%[1]s, %[1]s--sort%[1]s and %[1]s--limit%[1]s set the GLQL option of the same name. They fill in a bare query, and override the same option in a block, so a saved block can be adjusted from the command line. A flag takes precedence over the block, and the block over the API's defaults. %[1]s--dimensions%[1]s or %[1]s--metrics%[1]s without a mode in the flags or the block selects analytics mode.

			The query runs in the group from %[1]s--group%[1]s, the project from %[1]s--repo%[1]s, or the current project, unless the block sets %[1]sproject%[1]s or %[1]sgroup%[1]s. A project or group named in the query itself takes precedence.

			Prints the first page of results, up to 100 rows. %[1]s--output json%[1]s prints the API response unchanged. In a terminal, rates, durations and nested values are formatted for reading; piped output keeps the raw values.

			For the query syntax, see https://docs.gitlab.com/user/glql/.
		`, "`") + text.ExperimentalString,
		Example: heredoc.Doc(`
			# List open issues assigned to you in the current project
			$ glab analytics query 'type = Issue AND state = opened AND assignee = currentUser()'

			# List merge requests merged this week in another project, as JSON
			$ glab analytics query 'type = MergeRequest AND merged >= -7d' -R gitlab-org/cli --output json

			# Count pipelines and their success rate per branch over the last 30 days
			$ glab analytics query 'type = Pipeline AND finished >= -30d' --dimensions ref --metrics 'totalCount, successRate'

			# Run a GLQL block from a file
			$ glab analytics query - < merged.glql

			# Run a saved block, overriding its fields and limit
			$ glab analytics query - --fields title,author --limit 10 < open-issues.glql
		`),
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		Annotations: map[string]string{
			mcpannotations.Safe: "true",
			"help:environment": heredoc.Docf(`
				GITLAB_GROUP: when set, and neither %[1]s--group%[1]s nor %[1]s--repo%[1]s is given, the query runs in this group instead of the current project.
			`, "`"),
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			// validate checks flags only, so it runs before complete reads stdin
			// or resolves the repository.
			if err := opts.validate(cmd); err != nil {
				return err
			}
			if err := opts.complete(cmd, args); err != nil {
				return err
			}
			return opts.run(cmd.Context())
		},
	}

	cmdutils.EnableRepoOverride(cmd, f)
	cmdutils.EnableJSONOutput(cmd, opts.io, &opts.outputFormat)

	fl := cmd.Flags()
	fl.StringP("group", "g", "", "Run the query in this group.")
	fl.Var(cmdutils.NewEnumValue([]string{"standard", "analytics"}, "", &opts.mode), "mode", "Query mode: standard, or analytics for dimensions and metrics.")
	fl.StringVar(&opts.fields, "fields", "", "Comma-separated fields to return in standard mode, such as title,author,labels.")
	fl.StringVar(&opts.dimensions, "dimensions", "", "Comma-separated dimensions to group by in analytics mode, such as ref or merged(weekly).")
	fl.StringVar(&opts.metrics, "metrics", "", "Comma-separated metrics to compute in analytics mode, such as totalCount or successRate.")
	fl.StringVar(&opts.sort, "sort", "", "Sort by <field> and an optional asc or desc, such as \"created desc\".")
	fl.IntVar(&opts.limit, "limit", 0, "Number of rows to return, from 1 to 100.")
	cmd.MarkFlagsMutuallyExclusive("group", "repo")

	return cmd
}

func (o *options) complete(cmd *cobra.Command, args []string) error {
	text := args[0]
	if text == "-" {
		b, err := io.ReadAll(o.io.In)
		if err != nil {
			return err
		}
		text = string(b)
	}
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if text == "" {
		return cmdutils.FlagError{Err: errors.New("a GLQL query is required: pass it as an argument, or on standard input with -")}
	}

	block, err := parseBlock(text)
	if err != nil {
		return err
	}
	fl := cmd.Flags()
	for _, opt := range []struct {
		name  string
		value any
	}{
		{"mode", o.mode},
		{"fields", o.fields},
		{"dimensions", o.dimensions},
		{"metrics", o.metrics},
		{"sort", o.sort},
		{"limit", o.limit},
	} {
		if fl.Changed(opt.name) {
			block[opt.name] = opt.value
		}
	}
	if block["mode"] == nil && (fl.Changed("dimensions") || fl.Changed("metrics")) {
		block["mode"] = "analytics"
	}
	o.blockScoped = block["project"] != nil || block["group"] != nil
	if !o.blockScoped {
		key, scope, err := o.scope(cmd)
		if err != nil {
			return err
		}
		if scope != "" {
			block[key] = scope
		}
		o.unscoped = scope == ""
	}

	out, err := yaml.Marshal(block)
	if err != nil {
		return err
	}
	o.glqlYAML = string(out)
	return nil
}

func (o *options) validate(cmd *cobra.Command) error {
	if cmd.Flags().Changed("limit") && (o.limit < 1 || o.limit > 100) {
		return cmdutils.FlagError{Err: fmt.Errorf("invalid --limit %d: use a number from 1 to 100", o.limit)}
	}
	return nil
}

// parseBlock reads a bare query, a YAML block with a query key, or options in
// --- front matter above the query, as a map of GLQL options.
func parseBlock(text string) (map[string]any, error) {
	if rest, ok := strings.CutPrefix(text, "---\n"); ok {
		// The added newlines let the closing --- match when the front matter is
		// empty, or when nothing follows it.
		if options, query, found := strings.Cut("\n"+rest+"\n", "\n---\n"); found {
			block := map[string]any{}
			if err := yaml.Unmarshal([]byte(options), &block); err != nil {
				return nil, cmdutils.FlagError{Err: fmt.Errorf("invalid GLQL front matter: %w", err)}
			}
			if block == nil {
				block = map[string]any{}
			}
			if query = strings.TrimSpace(query); query != "" {
				block["query"] = query
			}
			if block["query"] == nil {
				return nil, cmdutils.FlagError{Err: errors.New("the GLQL block has no query: put it below the front matter")}
			}
			return block, nil
		}
		text = rest
	}

	var block map[string]any
	if yaml.Unmarshal([]byte(text), &block) == nil && block["query"] != nil {
		return block, nil
	}
	return map[string]any{"query": text}, nil
}

// scope is the group from --group, or the project from --repo or the current
// directory. Outside a repository, or in one with no remotes, there is none.
func (o *options) scope(cmd *cobra.Command) (string, string, error) {
	group, err := cmdutils.GroupOverride(cmd)
	if err != nil {
		return "", "", err
	}
	if group != "" {
		return "group", group, nil
	}
	repo, err := o.baseRepo()
	switch {
	case err == nil:
		return "project", repo.FullName(), nil
	case !cmd.Flags().Changed("repo") && (errors.Is(err, git.ErrNotAGitRepository) || errors.Is(err, cmdutils.ErrNoGitRemotes)):
		dbg.Debugf("running the GLQL query without a scope: %v", err)
		return "", "", nil
	default:
		return "", "", err
	}
}

func (o *options) run(ctx context.Context) error {
	client, err := o.gitlabClient()
	if err != nil {
		return err
	}

	result, err := analyticsapi.Run(ctx, client, o.glqlYAML)
	if err != nil {
		// The API names no error code, so match its message for a query that needs a scope.
		if msg := err.Error(); errors.Is(err, analyticsapi.ErrQueryFailed) {
			switch {
			case o.unscoped && strings.Contains(msg, "`project or group` is required"):
				return fmt.Errorf("%w. No project or group was found: use --repo or --group to choose one", err)
			case o.unscoped && strings.Contains(msg, "`project` is required"):
				return fmt.Errorf("%w. No project was found: use --repo to choose one", err)
			// glab sends the current project when there is one, which a
			// group-only source rejects too.
			case o.blockScoped && strings.Contains(msg, "`namespace` is required"):
				return fmt.Errorf("%w. This query needs a group: set group in the GLQL block", err)
			case strings.Contains(msg, "`namespace` is required"):
				return fmt.Errorf("%w. This query needs a group: use --group to choose one", err)
			}
		}
		return err
	}

	if o.outputFormat == "json" {
		return o.io.PrintJSON(result.Raw)
	}

	o.io.LogInfo(renderTable(result, o.io.IsOutputTTY()))
	if int(result.Count) > len(result.Nodes) && o.io.IsOutputTTY() {
		o.io.LogErrorf("Showing %d of %d rows.\n", len(result.Nodes), result.Count)
	}
	return nil
}

func renderTable(result *analyticsapi.Response, isTTY bool) string {
	if len(result.Nodes) == 0 {
		return "No results."
	}

	table := tableprinter.NewTablePrinter()
	header := make([]any, len(result.Fields))
	for i, f := range result.Fields {
		header[i] = f.Label
	}
	table.AddRow(header...)

	for _, node := range result.Nodes {
		row := make([]any, len(result.Fields))
		for i, f := range result.Fields {
			row[i] = formatValue(f, node[f.Key], isTTY)
		}
		table.AddRow(row...)
	}
	return strings.TrimSuffix(table.String(), "\n")
}

// formatValue renders one table cell. In a terminal, rates, durations and
// nested objects read better formatted; piped output keeps the raw values.
func formatValue(f analyticsapi.Field, v any, isTTY bool) string {
	name := cmp.Or(f.Field, f.Key)
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case float64:
		switch {
		case isTTY && strings.HasSuffix(name, "Rate"):
			return strconv.FormatFloat(v*100, 'f', 1, 64) + "%"
		case isTTY && isDuration(name) && v < maxDurationSeconds:
			return formatDuration(time.Duration(v * float64(time.Second)))
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case map[string]any:
		if isTTY {
			if s, ok := summarize(f, v); ok {
				return s
			}
		}
	}
	b, err := json.Marshal(v) //nolint:forbidigo // renders one table cell, not stdout
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// maxDurationSeconds is the largest number of seconds a time.Duration holds.
// Larger sums print as raw seconds.
const maxDurationSeconds = float64(math.MaxInt64 / int64(time.Second))

func isDuration(name string) bool {
	return strings.HasPrefix(name, "duration") || strings.HasSuffix(name, "Duration") || strings.HasPrefix(name, "timeToMerge")
}

// formatDuration keeps the two largest units, so a time to merge of days
// reads as "3d 4h" rather than thousands of minutes.
func formatDuration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd %dh", d/(24*time.Hour), d%(24*time.Hour)/time.Hour)
	case d >= time.Hour:
		return fmt.Sprintf("%dh %02dm", d/time.Hour, d%time.Hour/time.Minute)
	default:
		return utils.FmtDuration(d)
	}
}

// summarize picks the label people recognize from a nested object: a user's
// username, a label or work item's title, or the items of a connection.
func summarize(f analyticsapi.Field, v map[string]any) (string, bool) {
	if username, ok := v["username"].(string); ok {
		return "@" + username, true
	}
	for _, key := range []string{"reference", "title", "name"} {
		if s, ok := v[key].(string); ok {
			return s, true
		}
	}
	if nodes, ok := v["nodes"].([]any); ok {
		items := make([]string, 0, len(nodes))
		for _, node := range nodes {
			items = append(items, formatValue(f, node, true))
		}
		return strings.Join(items, ", "), true
	}
	return "", false
}
